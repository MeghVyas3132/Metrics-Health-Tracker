package alert

import (
	"context"
	"testing"
	"time"
)

var (
	bad2  = Signals{Status: true, Slow: true}
	bad1  = Signals{Status: true}
	clean = Signals{}
)

func TestOneSignalNeverFires(t *testing.T) {
	e := NewEvaluator(Rule{MinSignals: 2, Consecutive: 3})
	for i := 0; i < 50; i++ {
		if ev := e.Observe(1, bad1); ev != None {
			t.Fatalf("check %d: single signal produced %v", i, ev)
		}
	}
}

func TestFiresAfterConsecutiveAndResolvesOnce(t *testing.T) {
	e := NewEvaluator(Rule{MinSignals: 2, Consecutive: 3})
	got := []Event{}
	seq := []Signals{bad2, bad2, bad2, bad2, clean, clean, clean, clean}
	for _, s := range seq {
		got = append(got, e.Observe(1, s))
	}
	want := []Event{None, None, Firing, None, None, None, Resolved, None}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("step %d: got %v want %v (all: %v)", i, got[i], want[i], got)
		}
	}
	if e.Firing(1) {
		t.Fatal("still firing after resolve")
	}
}

func TestStreakResetsOnGoodCheck(t *testing.T) {
	e := NewEvaluator(Rule{MinSignals: 2, Consecutive: 3})
	for _, s := range []Signals{bad2, bad2, clean, bad2, bad2} {
		if ev := e.Observe(1, s); ev != None {
			t.Fatalf("flapping fired: %v", ev)
		}
	}
	if ev := e.Observe(1, bad2); ev != Firing {
		t.Fatalf("third bad in a row: %v", ev)
	}
}

func TestOneBadCheckDoesNotResolveStreak(t *testing.T) {
	e := NewEvaluator(Rule{MinSignals: 2, Consecutive: 2})
	e.Observe(1, bad2)
	e.Observe(1, bad2) // firing
	for _, s := range []Signals{clean, bad2, clean} {
		if ev := e.Observe(1, s); ev != None {
			t.Fatalf("resolved early: %v", ev)
		}
	}
	if ev := e.Observe(1, clean); ev != Resolved {
		t.Fatalf("want resolved, got %v", ev)
	}
}

func TestServicesAreIndependent(t *testing.T) {
	e := NewEvaluator(Rule{MinSignals: 2, Consecutive: 2})
	e.Observe(1, bad2)
	e.Observe(2, bad2)
	if ev := e.Observe(1, bad2); ev != Firing {
		t.Fatalf("service 1: %v", ev)
	}
	if e.Firing(2) {
		t.Fatal("service 2 should not be firing yet")
	}
	e.Forget(1)
	if e.Firing(1) {
		t.Fatal("forgotten service still firing")
	}
}

func TestRuleClamped(t *testing.T) {
	e := NewEvaluator(Rule{MinSignals: 9, Consecutive: 0})
	if ev := e.Observe(1, Signals{true, true, true}); ev != Firing {
		t.Fatalf("clamped rule: %v", ev)
	}
}

func TestMemoryDeduperCooldown(t *testing.T) {
	d := NewMemoryDeduper()
	now := time.Unix(1000, 0)
	d.now = func() time.Time { return now }
	ctx := context.Background()
	if ok, _ := d.Allow(ctx, "k", time.Minute); !ok {
		t.Fatal("first should pass")
	}
	if ok, _ := d.Allow(ctx, "k", time.Minute); ok {
		t.Fatal("second inside cooldown should be blocked")
	}
	if ok, _ := d.Allow(ctx, "other", time.Minute); !ok {
		t.Fatal("other key should pass")
	}
	now = now.Add(61 * time.Second)
	if ok, _ := d.Allow(ctx, "k", time.Minute); !ok {
		t.Fatal("after cooldown should pass")
	}
}
