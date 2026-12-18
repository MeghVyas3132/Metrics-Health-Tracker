// Package monitor runs a check loop per service and feeds results to storage, metrics
// and alerting.
package monitor

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/alert"
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/check"
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/store"
)

// Config tunes the signals.
type Config struct {
	SlowThreshold time.Duration // a response slower than this is a bad speed signal
	ErrorRatePct  float64       // error rate above this, over Window checks, is a bad signal
	Window        int           // recent checks used for the error-rate signal
	Retention     time.Duration // checks older than this are pruned from SQLite
}

// Prober is the part of check.Prober the monitor uses.
type Prober interface {
	Probe(ctx context.Context, url string, timeout time.Duration) check.Result
}

// Monitor owns the per-service loops.
type Monitor struct {
	Store    *store.Store
	Prober   Prober
	Eval     *alert.Evaluator
	Notifier *alert.Notifier
	Metrics  *Metrics
	Cfg      Config
	Log      *slog.Logger

	mu      sync.Mutex
	ctx     context.Context
	running map[int64]loopHandle
	wg      sync.WaitGroup
}

type loopHandle struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Start loads every service and starts its loop, plus the pruner. Loops stop when ctx ends.
func (m *Monitor) Start(ctx context.Context) error {
	m.mu.Lock()
	m.ctx = ctx
	m.running = map[int64]loopHandle{}
	m.mu.Unlock()
	svcs, err := m.Store.Services(ctx)
	if err != nil {
		return err
	}
	for _, s := range svcs {
		m.Add(s)
	}
	m.wg.Add(1)
	go m.prune(ctx)
	return nil
}

// Wait blocks until every loop has stopped.
func (m *Monitor) Wait() { m.wg.Wait() }

// Add starts (or restarts) the loop for svc.
func (m *Monitor) Add(svc store.Service) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h, ok := m.running[svc.ID]; ok {
		h.cancel()
		<-h.done
	}
	ctx, cancel := context.WithCancel(m.ctx)
	h := loopHandle{cancel: cancel, done: make(chan struct{})}
	m.running[svc.ID] = h
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer close(h.done)
		m.loop(ctx, svc)
	}()
}

// Remove stops the loop for a deleted service, waits for an in-flight check to finish,
// then drops its metrics and alert state so nothing re-creates them afterwards.
func (m *Monitor) Remove(svc store.Service) {
	m.mu.Lock()
	h, ok := m.running[svc.ID]
	delete(m.running, svc.ID)
	m.mu.Unlock()
	if ok {
		h.cancel()
		<-h.done
	}
	m.Eval.Forget(svc.ID)
	m.Metrics.Forget(svc.Name)
}

func (m *Monitor) loop(ctx context.Context, svc store.Service) {
	t := time.NewTicker(svc.Interval)
	defer t.Stop()
	for {
		m.CheckOnce(ctx, svc)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// CheckOnce runs one check for svc and handles the result.
func (m *Monitor) CheckOnce(ctx context.Context, svc store.Service) {
	r := m.Prober.Probe(ctx, svc.URL, svc.Timeout)
	if ctx.Err() != nil {
		return // stopping: a cancelled request is not a real outage
	}
	// Storage and alerting finish even if shutdown starts now.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := m.Store.AddCheck(wctx, svc.ID, r); err != nil {
		m.Log.Error("store check", "service", svc.Name, "err", err)
	}
	m.Metrics.Observe(svc.Name, r)

	recent, err := m.Store.LastChecks(wctx, svc.ID, m.Cfg.Window)
	if err != nil {
		m.Log.Error("load recent checks", "service", svc.Name, "err", err)
		recent = []check.Result{r}
	}
	sig := Signals(r, recent, m.Cfg)
	ev := m.Eval.Observe(svc.ID, sig)
	m.Metrics.SetFiring(svc.Name, m.Eval.Firing(svc.ID))
	switch ev {
	case alert.Firing:
		m.Notifier.Notify(wctx, svc.Name, ev, fmt.Sprintf(":red_circle: %s is unhealthy (%s). %s",
			svc.Name, describe(sig, r, recent), svc.URL))
	case alert.Resolved:
		m.Notifier.Notify(wctx, svc.Name, ev, fmt.Sprintf(":large_green_circle: %s has recovered. %s", svc.Name, svc.URL))
	}
}

// Signals derives the three alert signals from the latest result and the recent window
// (which includes the latest result).
func Signals(latest check.Result, recent []check.Result, cfg Config) alert.Signals {
	return alert.Signals{
		Status:    latest.Status != check.OK,
		Slow:      !latest.Responded() || latest.Latency > cfg.SlowThreshold,
		ErrorRate: errorRate(recent) > cfg.ErrorRatePct,
	}
}

func errorRate(rs []check.Result) float64 {
	if len(rs) == 0 {
		return 0
	}
	bad := 0
	for _, r := range rs {
		if r.Status != check.OK {
			bad++
		}
	}
	return 100 * float64(bad) / float64(len(rs))
}

func describe(sig alert.Signals, r check.Result, recent []check.Result) string {
	var parts []string
	if sig.Status {
		if r.Responded() {
			parts = append(parts, fmt.Sprintf("HTTP %d", r.Code))
		} else {
			parts = append(parts, "no response: "+r.Err)
		}
	}
	if sig.Slow && r.Responded() {
		parts = append(parts, fmt.Sprintf("slow: %d ms", r.Latency.Milliseconds()))
	}
	if sig.ErrorRate {
		parts = append(parts, fmt.Sprintf("error rate %.0f%% over last %d checks", errorRate(recent), len(recent)))
	}
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "; "
		}
		out += p
	}
	return out
}

func (m *Monitor) prune(ctx context.Context) {
	defer m.wg.Done()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		n, err := m.Store.Prune(ctx, time.Now().Add(-m.Cfg.Retention))
		if err != nil && ctx.Err() == nil {
			m.Log.Error("prune checks", "err", err)
		} else if n > 0 {
			m.Log.Info("pruned old checks", "rows", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
