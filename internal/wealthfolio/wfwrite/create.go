package wfwrite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/shopspring/decimal"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

const (
	// CreateFromBank: a bank transaction becomes an activity.
	CreateFromBank Intent = "create_from_bank"
	// CreateOpening: the opening balance of an account.
	CreateOpening Intent = "create_opening"
)

// Create creates an activity. The create is journaled with an operation id
// written into the activity, re-read and checked against the request; only
// then is it the activity's baseline. If the idempotency key already exists,
// it returns a *wf.DuplicateError (matching wf.ErrDuplicate) carrying the
// existing activity id. A create whose response is lost stays open in the
// journal; Adopt proves it ours when the key is found.
//
// Wealthfolio 3.13.0 reports a duplicate key as HTTP 400 "internal_error"
// (409 DUPLICATE_ACTIVITY only from the next release, upstream commit c739cfc),
// and neither response carries the id. So any 4xx on a keyed create is
// resolved through check-duplicates.
func (w *Writer) Create(ctx context.Context, in Intent, a wf.NewActivity) (*wf.Activity, error) {
	op := newOpID()
	md, err := withOp(a.Metadata, op)
	if err != nil {
		return nil, err
	}
	a.Metadata = md
	entry, err := w.journal(ctx, op, string(in), nil, false, nil, []string{"create"}, nil, nil, a)
	if err != nil {
		return nil, err
	}
	var out wf.Activity
	if err := w.conn.Mutate(ctx, http.MethodPost, "/activities", a, &out); err != nil {
		var apiErr *wf.APIError
		if !errors.As(err, &apiErr) {
			w.log().Warn("create unanswered", "intent", in, "error", err)
			return nil, err
		}
		w.finish(ctx, entry, "failed", map[string]string{"error": err.Error()}, nil)
		if a.IdempotencyKey == "" || apiErr.Status < 400 || apiErr.Status > 499 {
			return nil, err
		}
		dups, cerr := w.wf.CheckDuplicates(ctx, []string{a.IdempotencyKey})
		if cerr != nil {
			return nil, errors.Join(err, cerr)
		}
		if id, ok := dups[a.IdempotencyKey]; ok {
			return nil, &wf.DuplicateError{Key: a.IdempotencyKey, ActivityID: id}
		}
		return nil, err
	}
	raw, act, err := w.wf.GetActivityRaw(ctx, out.ID)
	if err != nil {
		// Created but not re-read: the entry stays open, and the next read
		// of the activity proves it by its operation id.
		w.log().Warn("created activity not re-read", "activity", out.ID, "error", err)
		return &out, nil
	}
	if bad := w.createViolations(a, act); len(bad) > 0 {
		w.finish(ctx, entry, "post_violation", out, map[string]any{"row": raw, "violations": bad})
		w.log().Error("a created activity differs from the request", "activity", out.ID, "fields", bad)
		return &out, w.markTouched(ctx, out.ID, fmt.Sprintf("created differently: %v", bad))
	}
	w.finish(ctx, entry, "ok", out, map[string]any{out.ID: raw})
	return &out, w.baseline(ctx, out.ID, act.UpdatedAt, act.Status, owned(raw))
}

// withOp adds the operation id to the sidecar's metadata object.
func withOp(metadata, op string) (string, error) {
	md := map[string]any{}
	if metadata != "" {
		if err := json.Unmarshal([]byte(metadata), &md); err != nil {
			return "", fmt.Errorf("metadata: %w", err)
		}
	}
	eb, _ := md["enableBanking"].(map[string]any)
	if eb == nil {
		eb = map[string]any{}
	}
	eb["op"] = op
	md["enableBanking"] = eb
	b, err := json.Marshal(md)
	return string(b), err
}

// createViolations lists where a created activity differs from its request.
func (w *Writer) createViolations(a wf.NewActivity, act *wf.ActivityDetails) []string {
	var bad []string
	check := func(name string, ok bool) {
		if !ok {
			bad = append(bad, name)
		}
	}
	status := a.Status
	if status == "" {
		status = wf.StatusPosted
	}
	amount, err := decimal.NewFromString(a.Amount)
	check("account", act.AccountID == a.AccountID)
	check("type", act.ActivityType == a.ActivityType)
	check("currency", act.Currency == a.Currency)
	check("status", act.Status == status)
	check("amount", err == nil && sameDecimal(act.Amount, amount))
	check("date", wf.LocalDay(act.Date, w.loc(nil)) == a.ActivityDate)
	check("notes", samePtr(act.Comment, a.Notes))
	check("idempotencyKey", a.IdempotencyKey == "" || (act.IdempotencyKey != nil && *act.IdempotencyKey == a.IdempotencyKey))
	return bad
}

// proveCreate settles an open create entry whose operation id the activity
// carries: if the activity still shows the request, the create is ours and
// the activity gets its baseline; otherwise it is the user's for good.
func (w *Writer) proveCreate(ctx context.Context, v *view) (bool, error) {
	op := opOf(v.raw)
	if op == "" {
		return false, nil
	}
	entry, err := w.q().GetJournalByOp(ctx, op)
	if isNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if entry.Outcome != "in_flight" || (entry.Intent != string(CreateFromBank) && entry.Intent != string(CreateOpening)) {
		return false, nil
	}
	var a wf.NewActivity
	if err := json.Unmarshal([]byte(entry.RequestJson), &a); err != nil {
		return false, err
	}
	after := map[string]any{v.id: v.raw}
	if bad := w.createViolations(a, v.act); len(bad) > 0 || v.act.IsUserModified {
		w.finish(ctx, entry.ID, "failed", map[string]any{"resolved": "changed since", "fields": bad}, after)
		return false, w.markTouched(ctx, v.id, "unconfirmed create "+op)
	}
	w.finish(ctx, entry.ID, "ok", map[string]string{"resolved": "operation id found"}, after)
	return true, w.baseline(ctx, v.id, v.act.UpdatedAt, v.act.Status, owned(v.raw))
}

// Adopt records an activity found holding the sidecar's key: its history was
// forgotten, the sidecar's database lost, or a create's response lost. What
// the sidecar already knows about it wins. Otherwise it is untouched only
// with proof: the sidecar's own create (its operation id, and the content it
// asked for), or Wealthfolio's isUserModified false with nothing the user
// chose outside the row (where Spending cannot show those, they are left to
// the writes' split reviews, as for any update). Without proof it is the
// user's for good.
func (w *Writer) Adopt(ctx context.Context, id string) (Result, error) {
	raw, act, err := w.wf.GetActivityRaw(ctx, id)
	if errors.Is(err, wf.ErrNotFound) {
		return Result{Outcome: Gone}, nil
	}
	if err != nil {
		return Result{}, err
	}
	extras, err := w.wf.ActivityExtras(ctx, map[string]string{id: act.AccountID})
	if err != nil {
		return Result{}, err
	}
	v := &view{id: id, raw: raw, act: act, extras: extras[id]}
	if err := w.loadState(ctx, v); err != nil {
		return Result{}, err
	}
	if v.state == nil || (v.state.BaselineUpdatedAt == nil && v.state.TouchedAt == nil) {
		proven, err := w.proveCreate(ctx, v)
		if err != nil {
			return Result{}, err
		}
		if !proven && !act.IsUserModified && !(v.extras.Known && v.extras.UserData()) {
			if err := w.setBaseline(ctx, id, act.UpdatedAt, act.Status, owned(raw), false); err != nil {
				return Result{}, err
			}
		}
		if err := w.loadState(ctx, v); err != nil {
			return Result{}, err
		}
	}
	if err := w.resolveOpen(ctx, v); err != nil {
		return Result{}, err
	}
	if err := w.judge(ctx, v); err != nil {
		return Result{}, err
	}
	return Result{Outcome: Unchanged, Touched: v.touched, Reasons: v.reasons, Activity: act}, nil
}
