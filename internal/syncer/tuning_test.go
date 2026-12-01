package syncer

import (
	"sync"
	"testing"

	"github.com/shopspring/decimal"
)

func TestSetTuningReplacesTheFields(t *testing.T) {
	t.Parallel()
	e := &Engine{Tuning: Tuning{OverscanDays: 10, Tolerance: decimal.Zero}}
	if got := e.TuningNow(); got.OverscanDays != 10 {
		t.Fatalf("initial = %+v", got)
	}
	e.SetTuning(Tuning{OverscanDays: 3, Tolerance: decimal.RequireFromString("0.05"), PSUExcludedASPSPs: []string{"Bank A"}})
	got := e.TuningNow()
	if got.OverscanDays != 3 || !got.Tolerance.Equal(decimal.RequireFromString("0.05")) || !e.psuExcluded("bank a") {
		t.Fatalf("after SetTuning = %+v", got)
	}
}

func TestSetTuningDuringReads(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(2)
		go func() { defer wg.Done(); e.SetTuning(Tuning{OverscanDays: i}) }()
		go func() { defer wg.Done(); _ = e.TuningNow().OverscanDays; e.psuExcluded("x") }()
	}
	wg.Wait()
}
