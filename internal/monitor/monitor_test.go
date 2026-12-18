package monitor

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/alert"
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/check"
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fakeProber struct {
	mu   sync.Mutex
	next check.Result
	n    int
}

func (f *fakeProber) Probe(context.Context, string, time.Duration) check.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	r := f.next
	r.At = time.Now()
	return r
}

func (f *fakeProber) set(r check.Result) { f.mu.Lock(); f.next = r; f.mu.Unlock() }

type recorder struct {
	mu   sync.Mutex
	msgs []string
}

func (r *recorder) Send(_ context.Context, text string) error {
	r.mu.Lock()
	r.msgs = append(r.msgs, text)
	r.mu.Unlock()
	return nil
}

func setup(t *testing.T) (*Monitor, *fakeProber, *recorder, *prometheus.Registry, store.Service) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc, _ := st.AddService(context.Background(), store.Service{Name: "site", URL: "https://site.example", Interval: time.Hour, Timeout: time.Second})
	reg := prometheus.NewRegistry()
	fp, rec := &fakeProber{}, &recorder{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := &Monitor{
		Store: st, Prober: fp, Metrics: NewMetrics(reg), Log: log,
		Eval:     alert.NewEvaluator(alert.Rule{MinSignals: 2, Consecutive: 3}),
		Notifier: &alert.Notifier{Senders: []alert.Sender{rec}, Dedupe: alert.NewMemoryDeduper(), Fallback: alert.NewMemoryDeduper(), Cooldown: time.Hour, Log: log},
		Cfg:      Config{SlowThreshold: time.Second, ErrorRatePct: 5, Window: 20, Retention: 24 * time.Hour},
	}
	return m, fp, rec, reg, svc
}

func TestOutageFiresOnceThenResolves(t *testing.T) {
	m, fp, rec, reg, svc := setup(t)
	ctx := context.Background()
	fp.set(check.Result{Status: check.OK, Code: 200, Latency: 100 * time.Millisecond})
	for i := 0; i < 5; i++ {
		m.CheckOnce(ctx, svc)
	}
	fp.set(check.Result{Status: check.Down, Err: "connection refused"})
	for i := 0; i < 6; i++ {
		m.CheckOnce(ctx, svc)
	}
	if len(rec.msgs) != 1 || !strings.Contains(rec.msgs[0], "unhealthy") || !strings.Contains(rec.msgs[0], "connection refused") {
		t.Fatalf("want one firing message, got %q", rec.msgs)
	}
	if v := testutil.ToFloat64(m.Metrics.firing.WithLabelValues("site")); v != 1 {
		t.Fatalf("firing gauge = %v", v)
	}
	fp.set(check.Result{Status: check.OK, Code: 200, Latency: 100 * time.Millisecond})
	for i := 0; i < 5; i++ {
		m.CheckOnce(ctx, svc)
	}
	if len(rec.msgs) != 2 || !strings.Contains(rec.msgs[1], "recovered") {
		t.Fatalf("want resolve message, got %q", rec.msgs)
	}
	if n := testutil.CollectAndCount(reg, "healthtrack_checks_total"); n != 2 { // ok + down series
		t.Fatalf("checks_total series = %d", n)
	}
}

func TestSlowButSuccessfulNeverAlerts(t *testing.T) {
	m, fp, rec, _, svc := setup(t)
	fp.set(check.Result{Status: check.OK, Code: 200, Latency: 3 * time.Second}) // only the speed signal
	for i := 0; i < 10; i++ {
		m.CheckOnce(context.Background(), svc)
	}
	if len(rec.msgs) != 0 {
		t.Fatalf("one signal alerted: %q", rec.msgs)
	}
}

func TestRemoveStopsLoopAndDropsSeries(t *testing.T) {
	m, fp, _, reg, svc := setup(t)
	fp.set(check.Result{Status: check.OK, Code: 200, Latency: time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for testutil.CollectAndCount(reg, "healthtrack_up") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	m.Remove(svc)
	if n := testutil.CollectAndCount(reg, "healthtrack_up"); n != 0 {
		t.Fatalf("series left after remove: %d", n)
	}
	fp.mu.Lock()
	before := fp.n
	fp.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	fp.mu.Lock()
	after := fp.n
	fp.mu.Unlock()
	if after != before {
		t.Fatalf("loop still probing after remove")
	}
	cancel()
	m.Wait()
}

func TestSignals(t *testing.T) {
	cfg := Config{SlowThreshold: time.Second, ErrorRatePct: 5}
	ok := check.Result{Status: check.OK, Latency: 10 * time.Millisecond}
	down := check.Result{Status: check.Down}
	s := Signals(down, []check.Result{ok, ok, ok, down}, cfg)
	if !s.Status || !s.Slow || !s.ErrorRate {
		t.Fatalf("down: %+v", s)
	}
	recent := make([]check.Result, 19)
	for i := range recent {
		recent[i] = ok
	}
	s = Signals(ok, append(recent, check.Result{Status: check.Warn}), cfg) // 1/20 = 5%, not above
	if s.Status || s.Slow || s.ErrorRate {
		t.Fatalf("healthy: %+v", s)
	}
}
