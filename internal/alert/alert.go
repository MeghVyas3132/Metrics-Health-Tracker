// Package alert decides when a service is unhealthy enough to tell someone, and sends
// the message once.
//
// A single bad check never alerts. Three signals are read on every check:
//
//   - status: the check was not OK (4xx, 5xx or no response)
//   - speed: no response, or slower than the slow threshold
//   - error rate: over the recent window, more than the allowed share of checks failed
//
// A check counts as bad when at least MinSignals of the three agree. An alert fires after
// Consecutive bad checks in a row, and a resolve message is sent after Consecutive good
// checks in a row. Duplicate firing messages inside the cooldown are dropped by a Deduper
// (Redis in production), so restarts or flapping do not spam the channel.
package alert

import (
	"context"
	"sync"
	"time"
)

// Signals are the three health signals for one check.
type Signals struct {
	Status    bool
	Slow      bool
	ErrorRate bool
}

// Count returns how many signals are bad.
func (s Signals) Count() int {
	n := 0
	for _, b := range []bool{s.Status, s.Slow, s.ErrorRate} {
		if b {
			n++
		}
	}
	return n
}

// Rule configures the evaluator.
type Rule struct {
	MinSignals  int // signals that must agree for a check to count as bad (1-3)
	Consecutive int // bad checks in a row to fire; good checks in a row to resolve
}

// Event is what Observe decided.
type Event int

const (
	None Event = iota
	Firing
	Resolved
)

type state struct {
	bad, good int
	firing    bool
}

// Evaluator tracks each service. It is safe for concurrent use.
type Evaluator struct {
	rule  Rule
	mu    sync.Mutex
	state map[int64]*state
}

// NewEvaluator returns an Evaluator for rule. Out-of-range values are clamped.
func NewEvaluator(rule Rule) *Evaluator {
	if rule.MinSignals < 1 {
		rule.MinSignals = 1
	}
	if rule.MinSignals > 3 {
		rule.MinSignals = 3
	}
	if rule.Consecutive < 1 {
		rule.Consecutive = 1
	}
	return &Evaluator{rule: rule, state: map[int64]*state{}}
}

// Observe records one check for service id and reports whether an alert starts or ends.
func (e *Evaluator) Observe(id int64, s Signals) Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.state[id]
	if st == nil {
		st = &state{}
		e.state[id] = st
	}
	if s.Count() >= e.rule.MinSignals {
		st.bad++
		st.good = 0
		if !st.firing && st.bad >= e.rule.Consecutive {
			st.firing = true
			return Firing
		}
		return None
	}
	st.good++
	st.bad = 0
	if st.firing && st.good >= e.rule.Consecutive {
		st.firing = false
		return Resolved
	}
	return None
}

// Firing reports whether service id is currently alerting.
func (e *Evaluator) Firing(id int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.state[id]
	return st != nil && st.firing
}

// Forget drops the state for a deleted service.
func (e *Evaluator) Forget(id int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.state, id)
}

// Deduper lets a message through at most once per key per ttl.
type Deduper interface {
	Allow(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

// MemoryDeduper is an in-process Deduper, used in tests and when Redis is not configured.
type MemoryDeduper struct {
	mu   sync.Mutex
	seen map[string]time.Time
	now  func() time.Time
}

// NewMemoryDeduper returns an empty MemoryDeduper.
func NewMemoryDeduper() *MemoryDeduper {
	return &MemoryDeduper{seen: map[string]time.Time{}, now: time.Now}
}

// Allow implements Deduper.
func (m *MemoryDeduper) Allow(_ context.Context, key string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if until, ok := m.seen[key]; ok && now.Before(until) {
		return false, nil
	}
	m.seen[key] = now.Add(ttl)
	return true, nil
}
