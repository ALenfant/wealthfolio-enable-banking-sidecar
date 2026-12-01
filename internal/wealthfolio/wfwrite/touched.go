package wfwrite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// view is an activity as re-read just before a write, with what the
// sidecar knows about it.
type view struct {
	id      string
	raw     map[string]any
	act     *wf.ActivityDetails
	extras  wf.Extras
	state   *db.WfActivityState
	touched bool
	reasons []string
	// outOfRow is set when what makes the activity the user's is a category,
	// split or event tag.
	outOfRow bool
}

func (v *view) linked() bool { return v.act.SourceGroupID != nil && *v.act.SourceGroupID != "" }

// read re-reads an activity and decides whether the user touched it. It
// returns wf.ErrNotFound if the activity is gone.
func (w *Writer) read(ctx context.Context, id string) (*view, error) {
	raw, act, err := w.wf.GetActivityRaw(ctx, id)
	if err != nil {
		return nil, err
	}
	extras, err := w.wf.ActivityExtras(ctx, map[string]string{id: act.AccountID})
	if err != nil {
		return nil, err
	}
	v := &view{id: id, raw: raw, act: act, extras: extras[id]}
	if err := w.loadState(ctx, v); err != nil {
		return nil, err
	}
	if v.state == nil {
		// A create whose re-read failed is proven by its operation id.
		if _, err := w.proveCreate(ctx, v); err != nil {
			return nil, err
		}
		if err := w.loadState(ctx, v); err != nil {
			return nil, err
		}
	}
	if err := w.resolveOpen(ctx, v); err != nil {
		return nil, err
	}
	return v, w.judge(ctx, v)
}

func (w *Writer) loadState(ctx context.Context, v *view) error {
	st, err := w.q().GetActivityState(ctx, v.id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		v.state = nil
	case err != nil:
		return err
	default:
		v.state = &st
	}
	return nil
}

// judge decides whether the user touched an activity (I4): a durable mark,
// no proven baseline, a changed updatedAt, changed content at the same
// updatedAt, or a category, split or event tag the user chose. A new finding
// is recorded for good.
func (w *Writer) judge(ctx context.Context, v *view) error {
	st := v.state
	var reasons []string
	switch {
	case st != nil && st.TouchedAt != nil:
		reasons = append(reasons, "marked: "+deref(st.TouchedReason))
	case st == nil || st.BaselineUpdatedAt == nil:
		reasons = append(reasons, "no proven baseline")
	case v.act.UpdatedAt != *st.BaselineUpdatedAt:
		reasons = append(reasons, "changed in Wealthfolio")
	case st.BaselineOwnedJson != nil && !sameOwned(*st.BaselineOwnedJson, v.raw):
		reasons = append(reasons, "content changed in Wealthfolio")
	}
	if v.extras.Known && v.extras.UserData() {
		reasons = append(reasons, "categorised, split or tagged in Wealthfolio")
		v.outOfRow = true
	}
	v.touched, v.reasons = len(reasons) > 0, reasons
	if v.touched && (st == nil || st.TouchedAt == nil) {
		if err := w.markTouched(ctx, v.id, reasons[0]); err != nil {
			return err
		}
		return w.loadState(ctx, v)
	}
	return nil
}

// sameOwned compares an activity with its baseline on the keys the baseline
// holds. A key that appears later comes from a newer Wealthfolio, not from
// the user, whose edits move updatedAt.
func sameOwned(baseline string, raw map[string]any) bool {
	var b map[string]any
	if json.Unmarshal([]byte(baseline), &b) != nil {
		return false
	}
	cur := owned(raw)
	for k, v := range b {
		if !equalValue(k, v, cur[k]) {
			return false
		}
	}
	return true
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// resolveOpen closes a journal entry left open for the activity, because a
// write's response was lost or the sidecar stopped mid-write. The entry is
// settled as a whole, from the activity the write was sent for (the other
// side of a linked transfer is written without the operation id):
//   - that activity carries the operation id and shows what the write asked
//     for, and no affected activity changed beyond what the write reaches:
//     the write is ours, and every activity it affected gets its current
//     state as baseline;
//   - no operation id and every affected updatedAt unchanged: the write was
//     not applied;
//   - otherwise: every affected activity is touched for good.
func (w *Writer) resolveOpen(ctx context.Context, v *view) error {
	entry, err := w.q().UnresolvedJournalForActivity(ctx, &v.id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var body map[string]any
	_ = json.Unmarshal([]byte(entry.RequestJson), &body)
	var before map[string]map[string]any
	if entry.BeforeJson != nil {
		_ = json.Unmarshal([]byte(*entry.BeforeJson), &before)
	}
	var ids []string
	_ = json.Unmarshal([]byte(entry.ActivityIds), &ids)
	rows := map[string]map[string]any{}
	acts := map[string]*wf.ActivityDetails{}
	for _, id := range ids {
		raw, act, err := w.wf.GetActivityRaw(ctx, id)
		if errors.Is(err, wf.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		rows[id], acts[id] = raw, act
	}
	primary, _ := body["id"].(string)
	unchanged := len(rows) == len(ids)
	for id, raw := range rows {
		if before[id] == nil || before[id]["updatedAt"] != raw["updatedAt"] {
			unchanged = false
		}
	}
	ours := rows[primary] != nil && before[primary] != nil && opOf(rows[primary]) == entry.OpID && w.shows(acts[primary], rows[primary], body)
	if ours {
		sent := sentChanges(body, before[primary])
		for id, raw := range rows {
			if before[id] == nil || len(violations(before[id], raw, reach(sent, id == primary))) > 0 {
				ours = false
			}
		}
	}
	switch {
	case ours:
		w.finish(ctx, entry.ID, "ok", map[string]string{"resolved": "operation id found"}, rows)
		for id, raw := range rows {
			if err := w.baseline(ctx, id, acts[id].UpdatedAt, acts[id].Status, owned(raw)); err != nil {
				return err
			}
		}
	case unchanged && (rows[primary] == nil || opOf(rows[primary]) != entry.OpID):
		w.finish(ctx, entry.ID, "failed", map[string]string{"resolved": "not applied"}, rows)
	default:
		w.finish(ctx, entry.ID, "failed", map[string]string{"resolved": "unproven"}, rows)
		for _, id := range ids {
			if err := w.markTouched(ctx, id, "unconfirmed write "+entry.OpID); err != nil {
				return err
			}
			if err := w.forgetStatus(ctx, id); err != nil {
				return err
			}
		}
	}
	return w.loadState(ctx, v)
}

// shows reports whether an activity holds every change an update asked for.
func (w *Writer) shows(act *wf.ActivityDetails, raw, body map[string]any) bool {
	for k, rk := range map[string]string{"notes": "comment", "amount": "amount", "status": "status", "activityType": "activityType"} {
		if want, sent := body[k]; sent && !equalValue(rk, want, raw[rk]) {
			return false
		}
	}
	if day, _ := body["activityDate"].(string); len(day) == 10 {
		return wf.LocalDay(act.Date, w.loc(nil)) == day
	}
	return equalValue("date", body["activityDate"], raw["date"])
}

func (w *Writer) loc(l *time.Location) *time.Location {
	if l != nil {
		return l
	}
	if w.Location != nil {
		return w.Location
	}
	return time.UTC
}

func isNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }
