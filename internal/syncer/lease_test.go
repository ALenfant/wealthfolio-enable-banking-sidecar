package syncer

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A run that loses its lease (another process took it) stops at once: its
// context is cancelled, so no write happens without the lease.
func TestLostLeaseCancelsTheWork(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.e.leaseRenewEvery = 5 * time.Millisecond
	ctx, release, err := h.e.acquireLease(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := h.e.Store.DB.Exec(`UPDATE run_lease SET holder = 'another process'`); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the work kept its context after losing the lease")
	}
	if !errors.Is(context.Cause(ctx), ErrLeaseLost) {
		t.Fatalf("cause %v", context.Cause(ctx))
	}
}

// The lease is renewed while held, and the work keeps running.
func TestHeldLeaseKeepsTheWork(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.e.leaseRenewEvery = 5 * time.Millisecond
	ctx, release, err := h.e.acquireLease(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatalf("cancelled while held: %v", context.Cause(ctx))
	}
	release()
	if ctx.Err() == nil {
		t.Fatal("the context outlives the lease")
	}
}

// WithLease hands its work the lease's context.
func TestWithLeaseGivesTheLeaseContext(t *testing.T) {
	t.Parallel()
	h := setup(t, "CASH", "wf-cash", "EUR")
	h.e.leaseRenewEvery = 5 * time.Millisecond
	err := h.e.WithLease(h.ctx, func(ctx context.Context) error {
		if _, err := h.e.Store.DB.Exec(`UPDATE run_lease SET holder = 'another process'`); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(2 * time.Second):
			return nil
		}
	})
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("work ran on after the lease was lost: %v", err)
	}
}
