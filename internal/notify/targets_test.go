package notify

import (
	"context"
	"sync"
	"testing"
)

func TestSetTargets(t *testing.T) {
	n, out := newNotifier(t, false)
	n.SetTargets(nil, []int{7})
	if n.Enabled() {
		t.Fatal("still enabled without URLs")
	}
	n.SetTargets([]string{"generic://other"}, []int{7})
	if ok, err := n.Notify(context.Background(), "", "T", "M"); !ok || err != nil || len(*out) != 1 || (*out)[0].url != "generic://other" {
		t.Fatalf("sent %v, %v: %+v", ok, err, *out)
	}
	if got := n.warningDays(); len(got) != 1 || got[0] != 7 {
		t.Fatalf("warning days = %v", got)
	}
}

func TestSetTargetsWhileSending(t *testing.T) {
	n, _ := newNotifier(t, false)
	n.Send = func(context.Context, string, string, string) error { return nil }
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(2)
		go func() { defer wg.Done(); n.SetTargets([]string{"generic://x"}, []int{3}) }()
		go func() { defer wg.Done(); _, _ = n.Notify(context.Background(), "", "T", "M") }()
	}
	wg.Wait()
}
