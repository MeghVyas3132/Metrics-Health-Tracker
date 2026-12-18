package stats

import (
	"testing"
	"time"

	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/check"
)

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

func TestPercentileNearestRank(t *testing.T) {
	data := []float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	for _, tc := range []struct {
		p    float64
		want float64
	}{{50, 50}, {95, 100}, {99, 100}, {10, 10}, {1, 10}, {100, 100}} {
		if got := Percentile(data, tc.p); got != tc.want {
			t.Errorf("p%v = %v, want %v", tc.p, got, tc.want)
		}
	}
	if got := Percentile([]float64{7}, 99); got != 7 {
		t.Errorf("single value p99 = %v", got)
	}
}

func TestSummarizeEmpty(t *testing.T) {
	if s := Summarize(nil, ms(500)); s != (Summary{}) {
		t.Fatalf("empty window: %+v", s)
	}
}

func TestSummarizeCountsEveryOutcome(t *testing.T) {
	rs := []check.Result{
		{Status: check.OK, Latency: ms(100)},   // satisfied
		{Status: check.OK, Latency: ms(1500)},  // tolerating (T < x <= 4T)
		{Status: check.OK, Latency: ms(2500)},  // frustrated (> 4T)
		{Status: check.Warn, Latency: ms(50)},  // up, but an error and frustrated
		{Status: check.Error, Latency: ms(30)}, // not up, error, frustrated
		{Status: check.Down},                   // not up, error, no latency
	}
	s := Summarize(rs, ms(500))
	if s.Checks != 6 {
		t.Fatalf("checks = %d", s.Checks)
	}
	if want := 100 * 4.0 / 6; !near(s.UptimePct, want) {
		t.Errorf("uptime = %v, want %v", s.UptimePct, want)
	}
	if want := 100 * 3.0 / 6; !near(s.ErrorRatePct, want) {
		t.Errorf("error rate = %v, want %v", s.ErrorRatePct, want)
	}
	if want := (1 + 0.5) / 6; !near(s.Apdex, want) {
		t.Errorf("apdex = %v, want %v", s.Apdex, want)
	}
	// Five responses (Down excluded): 30, 50, 100, 1500, 2500. Failed answers count.
	if !s.HasLatency || s.P50 != 100 || s.P95 != 2500 || s.P99 != 2500 {
		t.Errorf("percentiles = %v/%v/%v has=%v", s.P50, s.P95, s.P99, s.HasLatency)
	}
}

func TestSummarizeAllDownHasNoLatency(t *testing.T) {
	s := Summarize([]check.Result{{Status: check.Down}, {Status: check.Down}}, ms(500))
	if s.HasLatency || s.UptimePct != 0 || s.ErrorRatePct != 100 || s.Apdex != 0 {
		t.Fatalf("all down: %+v", s)
	}
}

func near(a, b float64) bool { d := a - b; return d < 1e-9 && d > -1e-9 }
