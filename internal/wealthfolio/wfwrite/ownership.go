package wfwrite

import (
	"sort"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// Field is a part of an activity a write may change.
type Field string

const (
	Notes  Field = "notes"
	Date   Field = "date"
	Amount Field = "amount"
	Type   Field = "type"
	Status Field = "status"
	// Splits is the removal of the activity's category splits, which
	// Wealthfolio does when the amount or the type changes.
	Splits Field = "splits"
	// Link is joining two activities into a linked transfer.
	Link Field = "link"
	// review is the needs-review flag, which the sidecar never sends:
	// Wealthfolio clears it on the other side of a pair when a status
	// change reaches that side.
	review Field = "review"
)

type fields map[Field]bool

func newFields(fs ...Field) fields {
	out := fields{}
	for _, f := range fs {
		out[f] = true
	}
	return out
}

func (f fields) list() []string {
	out := make([]string, 0, len(f))
	for k, ok := range f {
		if ok {
			out = append(out, string(k))
		}
	}
	sort.Strings(out)
	return out
}

func (f fields) fields() []Field {
	var out []Field
	for _, s := range f.list() {
		out = append(out, Field(s))
	}
	return out
}

// Intent is why the sidecar writes an activity.
type Intent string

const (
	// BookPending: the bank booked a pending transaction.
	BookPending Intent = "book_pending"
	// UpdatePending: a pending transaction changed at the bank.
	UpdatePending Intent = "update_pending"
	// MoveDate: the bank moved a booked transaction to another day.
	MoveDate Intent = "move_date"
	// VoidFromBank: the bank no longer lists a pending transaction.
	VoidFromBank Intent = "void_from_bank"
	// UserBankFigures: in Issues, the user chose the bank's amount, date and
	// status.
	UserBankFigures Intent = "user_bank_figures"
	// UserMoveDate: in Issues, the user chose the bank's day.
	UserMoveDate Intent = "user_move_date"
	// UserVoid: in Issues, the user voided the activity.
	UserVoid Intent = "user_void"
)

// fromBank reports whether the intent follows the bank rather than a choice
// the user made in Issues.
func (in Intent) fromBank() bool {
	switch in {
	case BookPending, UpdatePending, MoveDate, VoidFromBank:
		return true
	}
	return false
}

// permitted is the field-ownership table (DESIGN.md §8.3): what an intent
// may change on an activity, given whether the user touched it (or the other
// side of its linked transfer) and whether it is one side of a linked
// transfer. A status change on a touched activity is further limited by
// statusAllowed.
//
//	intent              untouched                touched
//	bank, booking       notes date amount type   status
//	  and pending                status
//	bank, move or void  notes date amount type   -
//	                    status
//	user: bank figures  notes date amount type   date amount status
//	                    status
//	user: move date     notes date               date
//	user: void          status                   status
//
// The type never changes on a linked transfer, which Wealthfolio refuses.
// Removing splits needs the user's explicit choice (removeSplits).
func permitted(in Intent, touched, linked, removeSplits bool) fields {
	var f fields
	switch {
	case in == BookPending || in == UpdatePending:
		f = newFields(Status)
		if !touched {
			f = newFields(Notes, Date, Amount, Type, Status)
		}
	case in == MoveDate || in == VoidFromBank:
		f = newFields()
		if !touched {
			f = newFields(Notes, Date, Amount, Type, Status)
		}
	case in == UserBankFigures:
		f = newFields(Date, Amount, Status)
		if !touched {
			f[Notes], f[Type] = true, true
		}
	case in == UserMoveDate:
		f = newFields(Date)
		if !touched {
			f[Notes] = true
		}
	case in == UserVoid:
		f = newFields(Status)
	default:
		f = newFields()
	}
	if linked {
		delete(f, Type)
	}
	if removeSplits {
		f[Splits] = true
	}
	return f
}

// statusAllowed is rule S: on an activity the user touched, the bank changes
// the status only from the last status the sidecar itself wrote and
// confirmed, and only to book a pending row or to revive a row the sidecar
// voided. A status the user set, or one the sidecar adopted, is kept.
func statusAllowed(st *db.WfActivityState, from, to string) bool {
	if st == nil || st.LastStatus == nil || st.LastStatusOurs != 1 || *st.LastStatus != from {
		return false
	}
	switch from {
	case wf.StatusPending:
		return to == wf.StatusPosted
	case wf.StatusVoid:
		return to == wf.StatusPosted || to == wf.StatusPending
	}
	return false
}
