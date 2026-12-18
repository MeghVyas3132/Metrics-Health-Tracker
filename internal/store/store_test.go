package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/check"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestServicesRoundTripAndDuplicates(t *testing.T) {
	s, ctx := open(t), context.Background()
	a, err := s.AddService(ctx, Service{Name: "A", URL: "https://a.example", Interval: time.Minute, Timeout: 5 * time.Second})
	if err != nil || a.ID == 0 {
		t.Fatalf("add: %v %+v", err, a)
	}
	if _, err := s.AddService(ctx, Service{Name: "A", URL: "https://other.example", Interval: time.Minute, Timeout: time.Second}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate name: %v", err)
	}
	if _, err := s.AddService(ctx, Service{Name: "B", URL: "https://a.example", Interval: time.Minute, Timeout: time.Second}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate url: %v", err)
	}
	got, err := s.Service(ctx, a.ID)
	if err != nil || got != a {
		t.Fatalf("get: %v %+v want %+v", err, got, a)
	}
	if _, err := s.Service(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestChecksDeleteCascadeAndPrune(t *testing.T) {
	s, ctx := open(t), context.Background()
	svc, _ := s.AddService(ctx, Service{Name: "A", URL: "https://a.example", Interval: time.Minute, Timeout: time.Second})
	base := time.Now().Add(-48 * time.Hour).Truncate(time.Millisecond)
	for i := 0; i < 4; i++ {
		r := check.Result{At: base.Add(time.Duration(i) * 24 * time.Hour / 2), Status: check.OK, Latency: 123456 * time.Microsecond, Code: 200}
		if i == 3 {
			r = check.Result{At: r.At, Status: check.Down, Err: "timeout"}
		}
		if err := s.AddCheck(ctx, svc.ID, r); err != nil {
			t.Fatal(err)
		}
	}
	last, _ := s.LastChecks(ctx, svc.ID, 2)
	if len(last) != 2 || last[0].Status != check.Down || last[0].Latency != 0 || last[0].Err != "timeout" {
		t.Fatalf("newest first / down has no latency: %+v", last)
	}
	since, _ := s.ChecksSince(ctx, svc.ID, base.Add(time.Hour))
	if len(since) != 3 || since[0].Latency != 123456*time.Microsecond || since[0].Code != 200 {
		t.Fatalf("since: %+v", since)
	}
	if n, _ := s.Prune(ctx, base.Add(time.Hour)); n != 1 {
		t.Fatalf("pruned %d, want 1", n)
	}
	if err := s.DeleteService(ctx, svc.ID); err != nil {
		t.Fatal(err)
	}
	if rest, _ := s.LastChecks(ctx, svc.ID, 10); len(rest) != 0 {
		t.Fatalf("checks survived delete: %d", len(rest))
	}
	if err := s.DeleteService(ctx, svc.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if err := s.AddCheck(ctx, svc.ID, check.Result{At: time.Now(), Status: check.OK}); err == nil {
		t.Fatal("check for deleted service was accepted (foreign keys off?)")
	}
}
