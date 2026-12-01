package wfwrite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// Outcome is what became of a write.
type Outcome string

const (
	// Written: the write was applied and checked.
	Written Outcome = "written"
	// Unchanged: there was nothing to change, or nothing the intent may
	// change on this activity.
	Unchanged Outcome = "unchanged"
	// Gone: the activity no longer exists (or its account is archived).
	Gone Outcome = "gone"
	// Refused: a check refused the write; nothing was sent.
	Refused Outcome = "refused"
	// Conflict: the activity changed between the review and the write, so
	// Wealthfolio refused it; the next run decides again.
	Conflict Outcome = "conflict"
	// Failed: Wealthfolio refused the write or did not answer.
	Failed Outcome = "failed"
	// Blocked: an earlier write to the activity is still unresolved.
	Blocked Outcome = "blocked"
)

// Result is what a write did.
type Result struct {
	Outcome Outcome
	// Touched is whether the user touched the activity (or the other side of
	// its linked transfer); Reasons say why.
	Touched bool
	Reasons []string
	// Dropped are changes the target asked for that were not made because
	// the activity, or the field, is the user's.
	Dropped []Field
	// StatusKept is set when rule S kept a status the target would change.
	StatusKept bool
	// Activity is the activity after the write (before it when nothing was
	// sent; nil when gone).
	Activity *wf.ActivityDetails
	// Err is Wealthfolio's error for Failed, Conflict and Refused.
	Err error
}

// Options adjusts one update.
type Options struct {
	// RemoveSplits allows a write that deletes the activity's splits, after
	// the user confirmed it.
	RemoveSplits bool
}

// SplitsError is the refusal of a write that would delete an activity's
// category splits without the user's confirmation.
type SplitsError struct{ N int }

func (e *SplitsError) Error() string {
	return fmt.Sprintf("the change would delete the %d category splits you set in Wealthfolio", e.N)
}

// errReview is Wealthfolio's refusal of a write whose split review is stale.
const errReview = "review this edit again"

// Update moves an activity towards the target, within what the intent may
// change (DESIGN.md §8.3). It returns an error only when the sidecar's own
// state or a read fails; what Wealthfolio did is in the Result.
func (w *Writer) Update(ctx context.Context, in Intent, id string, t Target, opt Options) (Result, error) {
	v, err := w.read(ctx, id)
	if errors.Is(err, wf.ErrNotFound) {
		return Result{Outcome: Gone}, nil
	}
	if err != nil {
		return Result{}, err
	}
	if blocked, err := w.blocked(ctx, id); err != nil || blocked {
		return Result{Outcome: Blocked, Activity: v.act}, err
	}
	loc := w.loc(t.Location)
	op := newOpID()
	rows := []*view{v}
	touched, reasons := v.touched, v.reasons

	var u update
	var perm fields
	var effects []wf.SplitEffect
	statusKept := false
	for {
		perm = permitted(in, touched, v.linked(), opt.RemoveSplits)
		statusKept = false
		if t.Status != "" && t.Status != v.act.Status && touched && in.fromBank() && perm[Status] &&
			!statusAllowed(v.state, v.act.Status, t.Status) {
			delete(perm, Status)
			statusKept = true
		}
		u = buildUpdate(v, t, perm, op, loc)
		res := Result{Touched: touched, Reasons: reasons, Dropped: u.dropped.fields(), StatusKept: statusKept, Activity: v.act}
		if u.empty() {
			res.Outcome = Unchanged
			return res, nil
		}
		if effects, err = w.wf.SplitEffects(ctx, u.body); err != nil {
			res.Outcome, res.Err = Failed, err
			return res, nil
		}
		// The review of one side of a linked transfer lists the other side,
		// which the write reaches too: the pair is one unit.
		grew := false
		for _, e := range effects {
			cid, _ := e["activityId"].(string)
			if cid == "" || cid == id || hasRow(rows, cid) {
				continue
			}
			cv, err := w.read(ctx, cid)
			if err != nil {
				return Result{}, fmt.Errorf("other side %s: %w", cid, err)
			}
			if blocked, err := w.blocked(ctx, cid); err != nil || blocked {
				return Result{Outcome: Blocked, Activity: v.act}, err
			}
			rows = append(rows, cv)
			if cv.touched && !touched {
				touched, grew = true, true
				reasons = append(reasons, "other side: "+strings.Join(cv.reasons, "; "))
			}
		}
		if !grew {
			break
		}
	}
	res := Result{Touched: touched, Reasons: reasons, Dropped: u.dropped.fields(), StatusKept: statusKept, Activity: v.act}
	if n := wf.RemovedSplits(effects); n > 0 && !perm[Splits] {
		res.Outcome, res.Err = Refused, &SplitsError{N: n}
		return res, nil
	}
	u.body["splitReview"] = effects
	if err := checkUpdate(u.body, v, perm, loc); err != nil {
		res.Outcome, res.Err = Refused, err
		w.log().Warn("write refused", "activity", id, "intent", in, "reason", err)
		return res, nil
	}
	after, out, err := w.commit(ctx, in, op, http.MethodPut, "/activities", u.body, rows, touched, reasons, perm)
	res.Outcome, res.Err = out, err
	if a := after[id]; a != nil {
		res.Activity = a.act
	}
	if out == Written && after[id] != nil && after[id].touched && !touched {
		res.Touched, res.Reasons = true, append(res.Reasons, after[id].reasons...)
	}
	return res, nil
}

func hasRow(rows []*view, id string) bool {
	for _, r := range rows {
		if r.id == id {
			return true
		}
	}
	return false
}

// blocked reports whether an earlier write to the activity is still open:
// read resolves what can be resolved, so an entry left open here could not
// be, and the activity gets no other write until it is.
func (w *Writer) blocked(ctx context.Context, id string) (bool, error) {
	_, err := w.q().UnresolvedJournalForActivity(ctx, &id)
	if err == nil {
		return true, nil
	}
	if isNoRows(err) {
		return false, nil
	}
	return false, err
}

// commit journals a checked write, sends it, re-reads every activity it
// affects, checks what changed and records the proven state (I3, I7).
func (w *Writer) commit(ctx context.Context, in Intent, op, method, path string, body map[string]any, rows []*view,
	touched bool, reasons []string, perm fields) (map[string]*view, Outcome, error) {
	ids := make([]string, len(rows))
	before := map[string]map[string]any{}
	extras := map[string]wf.Extras{}
	for i, r := range rows {
		ids[i] = r.id
		before[r.id], extras[r.id] = r.raw, r.extras
	}
	entry, err := w.journal(ctx, op, string(in), ids, touched, reasons, perm.list(), before, extras, body)
	if err != nil {
		return nil, Failed, err
	}
	var resp map[string]any
	if err := w.conn.Mutate(ctx, method, path, body, &resp); err != nil {
		var apiErr *wf.APIError
		switch {
		case errors.As(err, &apiErr) && strings.Contains(apiErr.Message, errReview):
			w.finish(ctx, entry, "cas_conflict", map[string]string{"error": err.Error()}, nil)
			return nil, Conflict, err
		case errors.As(err, &apiErr):
			w.finish(ctx, entry, "failed", map[string]string{"error": err.Error()}, nil)
			return nil, Failed, err
		}
		// No answer: the write may have been applied. The entry stays open
		// and the next read of the activity resolves it.
		w.log().Warn("write unanswered", "activity", ids[0], "intent", in, "error", err)
		return nil, Failed, err
	}
	after := map[string]*view{}
	afterRaw := map[string]any{}
	var bad []string
	sent := sentChanges(body, rows[0].raw)
	for i, r := range rows {
		raw, act, err := w.wf.GetActivityRaw(ctx, r.id)
		if err != nil {
			// Applied but not re-read: the entry stays open until a read
			// proves it.
			return nil, Failed, fmt.Errorf("re-read %s after the write: %w", r.id, err)
		}
		a := &view{id: r.id, raw: raw, act: act, extras: r.extras}
		after[r.id], afterRaw[r.id] = a, raw
		for _, k := range violations(r.raw, raw, reach(sent, i == 0)) {
			bad = append(bad, r.id+"."+k)
		}
	}
	if r := rows[0]; opOf(after[r.id].raw) != op {
		bad = append(bad, r.id+".metadata.enableBanking.op")
	}
	if len(bad) > 0 {
		w.finish(ctx, entry, "post_violation", resp, map[string]any{"rows": afterRaw, "violations": bad})
		w.log().Error("a write changed more than permitted", "intent", in, "changes", bad)
		for _, r := range rows {
			if err := w.markTouched(ctx, r.id, "write changed more than permitted: "+strings.Join(bad, ", ")); err != nil {
				return after, Written, err
			}
			if err := w.forgetStatus(ctx, r.id); err != nil {
				return after, Written, err
			}
			after[r.id].touched, after[r.id].reasons = true, bad
		}
		return after, Written, nil
	}
	w.finish(ctx, entry, "ok", resp, afterRaw)
	for _, r := range rows {
		a := after[r.id]
		if err := w.baseline(ctx, r.id, a.act.UpdatedAt, a.act.Status, owned(a.raw)); err != nil {
			return after, Written, err
		}
	}
	return after, Written, nil
}

// Touched reports whether the user touched an activity, and why. A new
// finding is recorded for good.
func (w *Writer) Touched(ctx context.Context, id string) (bool, []string, error) {
	v, err := w.read(ctx, id)
	if err != nil {
		return false, nil, err
	}
	return v.touched, v.reasons, nil
}

// MarkUserKept records that the user chose, in Issues, to keep their version
// of an activity over the bank's: from then on it is theirs.
func (w *Writer) MarkUserKept(ctx context.Context, id string) error {
	return w.markTouched(ctx, id, "kept by the user in Issues")
}
