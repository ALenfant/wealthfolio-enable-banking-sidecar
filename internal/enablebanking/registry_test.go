package enablebanking

import (
	"fmt"
	"slices"
	"sync"
	"testing"
)

func TestRegistry(t *testing.T) {
	a, b := &Client{}, &Client{}
	r := NewRegistry(map[string]*Client{"app-b": b})
	r.Set("app-a", a, "Me")
	if c, ok := r.Get("app-a"); !ok || c != a || r.Owner("app-a") != "Me" {
		t.Fatalf("get app-a: %v %v %q", c, ok, r.Owner("app-a"))
	}
	if ids := r.IDs(); !slices.Equal(ids, []string{"app-a", "app-b"}) {
		t.Fatalf("ids = %v", ids)
	}
	r.Delete("app-a")
	if _, ok := r.Get("app-a"); ok || r.Owner("app-a") != "" || r.Len() != 1 {
		t.Fatal("app-a still present")
	}
}

func TestRegistryConcurrentUse(t *testing.T) {
	r := NewRegistry(nil)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(2)
		go func() { defer wg.Done(); r.Set(fmt.Sprint(i%3), &Client{}, "x") }()
		go func() { defer wg.Done(); r.Get(fmt.Sprint(i % 3)); r.IDs(); r.Owners() }()
	}
	wg.Wait()
}
