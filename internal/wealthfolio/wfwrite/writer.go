// Package wfwrite is the only code that changes activities in Wealthfolio
// (DESIGN.md §8.3). Each change is an intent: the writer re-reads the
// activity, decides whether the user touched it, sends only the fields the
// intent may change, makes the write conditional, journals it, checks the
// result and records what it proved. A field the user owns is never
// overwritten by a write the user did not ask for.
package wfwrite

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/internal/transport"
)

// Writer changes activities in one Wealthfolio server. It shares its login
// session with the read client returned by Open.
type Writer struct {
	conn  *transport.Conn
	wf    *wf.Client
	store *store.Store
	// Location is the user's time zone, in which Wealthfolio dates have a day.
	Location *time.Location
	Now      func() time.Time
	Log      *slog.Logger
}

// Open connects to Wealthfolio: it returns the read client and the writer,
// which share one login session. It performs no network calls.
func Open(opts wf.Options, st *store.Store) (*wf.Client, *Writer, error) {
	conn, err := transport.New(opts)
	if err != nil {
		return nil, nil, err
	}
	c := wf.FromConn(conn)
	return c, &Writer{conn: conn, wf: c, store: st, Location: time.UTC}, nil
}

func (w *Writer) now() string {
	if w.Now != nil {
		return w.Now().UTC().Format(time.RFC3339Nano)
	}
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func (w *Writer) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.New(slog.DiscardHandler)
}

func (w *Writer) q() *db.Queries { return w.store.Q }

// newOpID returns a fresh operation id, written into the activity's
// enableBanking.op so a write whose response was lost can be recognised.
func newOpID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "op_" + hex.EncodeToString(b)
}

func jsonString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(b)
}

func jsonPtr(v any) *string {
	s := jsonString(v)
	return &s
}

// journal opens a journal entry before a write is sent.
func (w *Writer) journal(ctx context.Context, op, intent string, ids []string, touched bool, reasons []string, permitted []string,
	before, extras, request any) (int64, error) {
	if ids == nil {
		ids = []string{}
	}
	if permitted == nil {
		permitted = []string{}
	}
	t := int64(0)
	if touched {
		t = 1
	}
	var rs *string
	if len(reasons) > 0 {
		rs = jsonPtr(reasons)
	}
	return w.q().InsertJournal(ctx, db.InsertJournalParams{OpID: op, At: w.now(), Intent: intent, ActivityIds: jsonString(ids),
		Touched: t, Reasons: rs, Permitted: jsonString(permitted), BeforeJson: optJSON(before), ExtrasJson: optJSON(extras),
		RequestJson: jsonString(request)})
}

func optJSON(v any) *string {
	if v == nil {
		return nil
	}
	return jsonPtr(v)
}

// finish closes a journal entry with the write's outcome.
func (w *Writer) finish(ctx context.Context, id int64, outcome string, response, after any) {
	if _, err := w.q().FinishJournal(ctx, db.FinishJournalParams{Outcome: outcome, ResponseJson: optJSON(response),
		AfterJson: optJSON(after), FinishedAt: store.Str(w.now()), ID: id}); err != nil {
		w.log().Warn("write journal not closed", "entry", id, "error", err)
	}
}

// baseline records what the sidecar proved about an activity after its own
// confirmed write: it is untouched, with this updatedAt and status.
func (w *Writer) baseline(ctx context.Context, id, updatedAt, status string, owned map[string]any) error {
	return w.setBaseline(ctx, id, updatedAt, status, owned, true)
}

// setBaseline records a proven baseline; ours is whether the status is one
// the sidecar wrote (an adopted status is not, for rule S).
func (w *Writer) setBaseline(ctx context.Context, id, updatedAt, status string, owned map[string]any, ours bool) error {
	var ownedJSON *string
	if owned != nil {
		ownedJSON = jsonPtr(owned)
	}
	o := int64(0)
	if ours {
		o = 1
	}
	return w.q().UpsertActivityBaseline(ctx, db.UpsertActivityBaselineParams{ActivityID: id, BaselineUpdatedAt: &updatedAt,
		BaselineOwnedJson: ownedJSON, LastStatus: &status, LastStatusOurs: o, UpdatedAt: w.now()})
}

// forgetStatus records that the activity's status may no longer be the
// sidecar's own: a write of ours that may have changed it was not observed
// alone.
func (w *Writer) forgetStatus(ctx context.Context, id string) error {
	return w.q().ForgetOurStatus(ctx, db.ForgetOurStatusParams{UpdatedAt: w.now(), ActivityID: id})
}

// markTouched records for good that the user touched an activity (or that
// its state cannot be proven).
func (w *Writer) markTouched(ctx context.Context, id, reason string) error {
	now := w.now()
	return w.q().MarkActivityTouched(ctx, db.MarkActivityTouchedParams{ActivityID: id, TouchedAt: &now, TouchedReason: &reason, UpdatedAt: now})
}
