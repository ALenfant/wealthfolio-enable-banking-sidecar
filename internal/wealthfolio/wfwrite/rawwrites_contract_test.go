//go:build contract

package wfwrite

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// Legacy sends raw writes, for the client contract tests that pin
// Wealthfolio's own API behaviour. The sidecar writes only through intents.
type Legacy struct{ w *Writer }

// Legacy returns the direct writes.
func (w *Writer) Legacy() Legacy { return Legacy{w} }

// send journals one write, sends it and closes the entry.
func (l Legacy) send(ctx context.Context, intent, method, path string, ids []string, body, out any) error {
	op := newOpID()
	entry, err := l.w.journal(ctx, op, intent, ids, false, nil, nil, nil, nil, body)
	if err != nil {
		return err
	}
	if err := l.w.conn.Mutate(ctx, method, path, body, out); err != nil {
		outcome := "failed"
		var apiErr *wf.APIError
		if !errors.As(err, &apiErr) {
			// No answer: the write may have been applied. The entry stays
			// open, and the activity gets no other write until it is resolved.
			outcome = ""
		}
		if outcome != "" {
			l.w.finish(ctx, entry, outcome, map[string]string{"error": err.Error()}, nil)
		}
		return err
	}
	l.w.finish(ctx, entry, "ok", out, nil)
	return nil
}

// CreateActivity creates one activity. If the idempotency key already exists,
// it returns a *wf.DuplicateError (matching wf.ErrDuplicate) carrying the
// existing activity id.
//
// Wealthfolio 3.13.0 reports a duplicate key as HTTP 400 "internal_error"
// (409 DUPLICATE_ACTIVITY only from the next release, upstream commit c739cfc),
// and neither response carries the id. So any 4xx on a keyed create is
// resolved through check-duplicates.
func (l Legacy) CreateActivity(ctx context.Context, a wf.NewActivity) (*wf.Activity, error) {
	var out wf.Activity
	err := l.send(ctx, "legacy_create", http.MethodPost, "/activities", nil, a, &out)
	if err == nil {
		return &out, l.w.baseline(ctx, out.ID, out.UpdatedAt, out.Status, nil)
	}
	var apiErr *wf.APIError
	if a.IdempotencyKey == "" || !errors.As(err, &apiErr) || apiErr.Status < 400 || apiErr.Status > 499 {
		return nil, err
	}
	dups, cerr := l.w.wf.CheckDuplicates(ctx, []string{a.IdempotencyKey})
	if cerr != nil {
		return nil, errors.Join(err, cerr)
	}
	if id, ok := dups[a.IdempotencyKey]; ok {
		return nil, &wf.DuplicateError{Key: a.IdempotencyKey, ActivityID: id}
	}
	return nil, err
}

// UpdateActivity updates one activity (see wf.ActivityUpdate for semantics).
// edited is whether the caller found the activity edited by the user: then
// it stays marked touched; otherwise the result is its new baseline.
func (l Legacy) UpdateActivity(ctx context.Context, u wf.ActivityUpdate, edited bool) (*wf.Activity, error) {
	var out wf.Activity
	if err := l.send(ctx, "legacy_update", http.MethodPut, "/activities", []string{u.ID}, u, &out); err != nil {
		return nil, err
	}
	if edited {
		return &out, l.w.markTouched(ctx, u.ID, "edited in Wealthfolio")
	}
	return &out, l.w.baseline(ctx, out.ID, out.UpdatedAt, out.Status, nil)
}

// ConvertToTransfer turns a withdrawal and a deposit in two accounts into one
// linked transfer: both rows are retyped to TRANSFER_OUT and TRANSFER_IN and
// share a sourceGroupId, in one transaction. Other metadata keys are kept.
func (l Legacy) ConvertToTransfer(ctx context.Context, withdrawalID, depositID string) (out, in *wf.Activity, err error) {
	body := map[string]string{"activityId": withdrawalID, "counterpartActivityId": depositID}
	var pair struct {
		TransferOut wf.Activity `json:"transferOut"`
		TransferIn  wf.Activity `json:"transferIn"`
	}
	if err := l.send(ctx, "legacy_convert", http.MethodPost, "/activities/convert-to-transfer",
		[]string{withdrawalID, depositID}, body, &pair); err != nil {
		return nil, nil, err
	}
	for _, a := range []wf.Activity{pair.TransferOut, pair.TransferIn} {
		if err := l.w.baseline(ctx, a.ID, a.UpdatedAt, a.Status, nil); err != nil {
			return nil, nil, err
		}
	}
	return &pair.TransferOut, &pair.TransferIn, nil
}

// DeleteActivity hard-deletes an activity (and every row sharing its
// sourceGroupId).
func (l Legacy) DeleteActivity(ctx context.Context, id string) (*wf.Activity, error) {
	var out wf.Activity
	if err := l.send(ctx, "legacy_delete", http.MethodDelete, "/activities/"+url.PathEscape(id), []string{id}, nil, &out); err != nil {
		return nil, err
	}
	now := l.w.now()
	return &out, l.w.q().MarkActivityDeleted(ctx, db.MarkActivityDeletedParams{ActivityID: id, DeletedAt: &now, UpdatedAt: now})
}
