package wfwrite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// DeleteForUndo is the intent of deleting an imported activity when the user
// undoes an account's import.
const DeleteForUndo Intent = "delete_for_undo"

// Why undo keeps an activity.
const (
	// KeptLinked: one side of a linked transfer (Wealthfolio would delete
	// the whole group) or retyped; never deleted.
	KeptLinked = "linked"
	// KeptEdited: the user changed it, or the sidecar cannot prove they did
	// not.
	KeptEdited = "edited"
	// KeptCategorised: the user set a category, a split or an event tag.
	KeptCategorised = "categorised"
	// KeptUnknown: its account is in Spending but Spending does not list it,
	// so its categories, splits and event cannot be seen; or an earlier
	// write to it is unresolved.
	KeptUnknown = "unknown"
)

// DeleteResult is what undo did with one activity.
type DeleteResult struct {
	Outcome  Outcome // Written: deleted; Unchanged: kept (Kept says why)
	Kept     string
	Reasons  []string
	Activity *wf.ActivityDetails
	Err      error
}

// UndoCheck says whether undo may delete an activity, and if not why.
func (w *Writer) UndoCheck(ctx context.Context, id string, includeEdited bool) (DeleteResult, error) {
	v, err := w.read(ctx, id)
	if errors.Is(err, wf.ErrNotFound) {
		return DeleteResult{Outcome: Gone}, nil
	}
	if err != nil {
		return DeleteResult{}, err
	}
	return w.undoVerdict(ctx, v, includeEdited)
}

// undoVerdict keeps anything that may be the user's (I5): linked or retyped
// rows always; edited, categorised or unknown ones unless includeEdited.
func (w *Writer) undoVerdict(ctx context.Context, v *view, includeEdited bool) (DeleteResult, error) {
	r := DeleteResult{Outcome: Unchanged, Reasons: v.reasons, Activity: v.act}
	blocked, err := w.blocked(ctx, v.id)
	if err != nil {
		return r, err
	}
	switch t := v.act.ActivityType; {
	case v.linked() || (t != wf.TypeDeposit && t != wf.TypeWithdrawal && t != wf.TypeCredit):
		r.Kept = KeptLinked
	case blocked:
		r.Kept, r.Reasons = KeptUnknown, append(r.Reasons, "an earlier write is unresolved")
	case includeEdited:
	case v.outOfRow:
		r.Kept = KeptCategorised
	case v.touched:
		r.Kept = KeptEdited
	case !v.extras.NoHiddenData():
		r.Kept, r.Reasons = KeptUnknown, append(r.Reasons, "Spending does not list it, so its categories, splits and event cannot be seen")
	}
	return r, nil
}

// DeleteForUndo deletes an imported activity, re-read and checked
// immediately before (Wealthfolio has no conditional delete: an edit in the
// milliseconds between the two is the remaining risk). It keeps the activity
// in the cases UndoCheck reports.
func (w *Writer) DeleteForUndo(ctx context.Context, id string, includeEdited bool) (DeleteResult, error) {
	v, err := w.read(ctx, id)
	if errors.Is(err, wf.ErrNotFound) {
		return DeleteResult{Outcome: Gone}, nil
	}
	if err != nil {
		return DeleteResult{}, err
	}
	r, err := w.undoVerdict(ctx, v, includeEdited)
	if err != nil || r.Kept != "" {
		return r, err
	}
	op := newOpID()
	body := map[string]any{"id": id}
	entry, err := w.journal(ctx, op, string(DeleteForUndo), []string{id}, v.touched, v.reasons, []string{"delete"},
		map[string]any{id: v.raw}, map[string]wf.Extras{id: v.extras}, body)
	if err != nil {
		return r, err
	}
	var resp map[string]any
	if err := w.conn.Mutate(ctx, http.MethodDelete, "/activities/"+url.PathEscape(id), nil, &resp); err != nil {
		var apiErr *wf.APIError
		if errors.As(err, &apiErr) {
			w.finish(ctx, entry, "failed", map[string]string{"error": err.Error()}, nil)
		}
		r.Outcome, r.Err = Failed, err
		return r, nil
	}
	if _, _, err := w.wf.GetActivityRaw(ctx, id); !errors.Is(err, wf.ErrNotFound) {
		w.finish(ctx, entry, "failed", resp, map[string]string{"after": fmt.Sprint(err)})
		r.Outcome, r.Err = Failed, fmt.Errorf("activity %s still there after its delete", id)
		return r, nil
	}
	w.finish(ctx, entry, "ok", resp, nil)
	now := w.now()
	if err := w.q().MarkActivityDeleted(ctx, db.MarkActivityDeletedParams{ActivityID: id, DeletedAt: &now, UpdatedAt: now}); err != nil {
		return r, err
	}
	r.Outcome, r.Reasons = Written, nil
	return r, nil
}
