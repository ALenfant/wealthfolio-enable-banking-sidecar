package wfwrite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// ConvertTransfer is the intent of linking a withdrawal and a deposit as one
// transfer between two of the user's accounts.
const ConvertTransfer Intent = "convert_transfer"

// ConvertResult is what a conversion did.
type ConvertResult struct {
	Outcome Outcome
	// Reasons say why a conversion was not made.
	Reasons []string
	Out, In *wf.ActivityDetails
	Err     error
}

// ConvertTransfer links a withdrawal and a deposit, in the given accounts, as
// one transfer. A conversion retypes both rows and clears their spending and
// income categories, so it is made only when neither side is the user's:
// both untouched, unlinked, posted, of the expected type, and neither with
// a category the user chose, a split or an event tag that Spending shows or
// may hide (outside Spending there are none to show). Wealthfolio's review of both sides makes it conditional, and the
// result is checked like any write.
func (w *Writer) ConvertTransfer(ctx context.Context, outID, inID, outAccount, inAccount string) (ConvertResult, error) {
	out, err := w.read(ctx, outID)
	if errors.Is(err, wf.ErrNotFound) {
		return ConvertResult{Outcome: Gone}, nil
	}
	if err != nil {
		return ConvertResult{}, err
	}
	in, err := w.read(ctx, inID)
	if errors.Is(err, wf.ErrNotFound) {
		return ConvertResult{Outcome: Gone}, nil
	}
	if err != nil {
		return ConvertResult{}, err
	}
	res := ConvertResult{Out: out.act, In: in.act}
	var why []string
	for _, side := range []struct {
		v       *view
		account string
		typ     string
	}{{out, outAccount, wf.TypeWithdrawal}, {in, inAccount, wf.TypeDeposit}} {
		v := side.v
		switch {
		case v.touched:
			why = append(why, v.id+": "+strings.Join(v.reasons, "; "))
		case v.linked():
			why = append(why, v.id+": already linked")
		case v.act.AccountID != side.account || v.act.ActivityType != side.typ || v.act.Status != wf.StatusPosted:
			why = append(why, fmt.Sprintf("%s: a %s %s in %s", v.id, v.act.Status, v.act.ActivityType, v.act.AccountID))
		case !v.extras.NoHiddenData():
			why = append(why, v.id+": Spending does not list it, so its categories, splits and event cannot be seen")
		}
		if blocked, err := w.blocked(ctx, v.id); err != nil {
			return res, err
		} else if blocked {
			why = append(why, v.id+": an earlier write is unresolved")
		}
	}
	if len(why) > 0 {
		res.Outcome, res.Reasons = Unchanged, why
		return res, nil
	}
	effects, err := w.wf.ConvertSplitEffects(ctx, outID, inID)
	if err != nil {
		res.Outcome, res.Err = Failed, err
		return res, nil
	}
	if n := wf.RemovedSplits(effects); n > 0 {
		res.Outcome, res.Err = Refused, fmt.Errorf("would remove %d splits", n)
		return res, nil
	}
	body := map[string]any{"activityId": outID, "counterpartActivityId": inID, "splitReview": effects}
	after, outcome, err := w.commitConvert(ctx, newOpID(), body, []*view{out, in})
	res.Outcome, res.Err = outcome, err
	if a := after[outID]; a != nil {
		res.Out = a.act
	}
	if a := after[inID]; a != nil {
		res.In = a.act
	}
	return res, nil
}

// commitConvert journals a conversion, sends it, re-reads both sides and
// checks that only the type, the link and the transfer flag changed.
func (w *Writer) commitConvert(ctx context.Context, op string, body map[string]any, rows []*view) (map[string]*view, Outcome, error) {
	perm := newFields(Type, Link)
	ids := []string{rows[0].id, rows[1].id}
	before := map[string]map[string]any{}
	extras := map[string]wf.Extras{}
	for _, r := range rows {
		before[r.id], extras[r.id] = r.raw, r.extras
	}
	entry, err := w.journal(ctx, op, string(ConvertTransfer), ids, false, nil, perm.list(), before, extras, body)
	if err != nil {
		return nil, Failed, err
	}
	var resp map[string]any
	if err := w.conn.Mutate(ctx, http.MethodPost, "/activities/convert-to-transfer", body, &resp); err != nil {
		var apiErr *wf.APIError
		switch {
		case errors.As(err, &apiErr) && strings.Contains(apiErr.Message, errReview):
			w.finish(ctx, entry, "cas_conflict", map[string]string{"error": err.Error()}, nil)
			return nil, Conflict, err
		case errors.As(err, &apiErr):
			w.finish(ctx, entry, "failed", map[string]string{"error": err.Error()}, nil)
			return nil, Failed, err
		}
		w.log().Warn("conversion unanswered", "activities", ids, "error", err)
		return nil, Failed, err
	}
	after := map[string]*view{}
	afterRaw := map[string]any{}
	var bad []string
	for _, r := range rows {
		raw, act, err := w.wf.GetActivityRaw(ctx, r.id)
		if err != nil {
			return nil, Failed, fmt.Errorf("re-read %s after the conversion: %w", r.id, err)
		}
		after[r.id], afterRaw[r.id] = &view{id: r.id, raw: raw, act: act, extras: r.extras}, raw
		for _, k := range violations(r.raw, raw, perm) {
			bad = append(bad, r.id+"."+k)
		}
		if act.SourceGroupID == nil || *act.SourceGroupID == "" {
			bad = append(bad, r.id+".sourceGroupId")
		}
	}
	if len(bad) > 0 {
		w.finish(ctx, entry, "post_violation", resp, map[string]any{"rows": afterRaw, "violations": bad})
		w.log().Error("a conversion changed more than permitted", "changes", bad)
		for _, r := range rows {
			if err := w.markTouched(ctx, r.id, "conversion changed more than permitted: "+strings.Join(bad, ", ")); err != nil {
				return after, Written, err
			}
			if err := w.forgetStatus(ctx, r.id); err != nil {
				return after, Written, err
			}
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
