package wffake

import (
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

// The functions below change the store directly, without Wealthfolio's rules
// (no updatedAt change, no counter), to set up states for a test.

// Insert stores an activity as given, e.g. a row the user typed in.
func (f *Server) Insert(d wf.ActivityDetails) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	a := &Activity{ID: d.ID, AccountID: d.AccountID, Type: d.ActivityType, Status: d.Status, Date: d.Date,
		Currency: d.Currency, Amount: d.Amount, Notes: d.Comment, Metadata: d.Metadata, IdempotencyKey: d.IdempotencyKey,
		SourceRecordID: d.SourceRecordID, SourceSystem: d.SourceSystem, SourceGroupID: d.SourceGroupID,
		IsUserModified: d.IsUserModified, CreatedAt: d.UpdatedAt, UpdatedAt: d.UpdatedAt}
	if a.Metadata == nil {
		a.Metadata = map[string]any{}
	}
	if a.Status == "" {
		a.Status = wf.StatusPosted
	}
	f.acts[a.ID] = a
	if a.IdempotencyKey != nil {
		f.keys[*a.IdempotencyKey] = a.ID
	}
}

// Modify changes a stored activity in place.
func (f *Server) Modify(id string, fn func(a *Activity)) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	fn(f.acts[id])
}

// ModifyLocked is Modify for a hook that runs with the lock held.
func (f *Server) ModifyLocked(id string, fn func(a *Activity)) { fn(f.acts[id]) }

// Has reports whether an activity exists.
func (f *Server) Has(id string) bool {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return f.acts[id] != nil
}

// Remove deletes one activity only, leaving its linked group.
func (f *Server) Remove(id string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if a := f.acts[id]; a != nil && a.IdempotencyKey != nil {
		delete(f.keys, *a.IdempotencyKey)
	}
	delete(f.acts, id)
}
