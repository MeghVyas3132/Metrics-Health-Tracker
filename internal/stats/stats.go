// Package stats turns a window of check results into the numbers the dashboard shows.
package stats

import (
	"math"
	"sort"
	"time"

	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/check"
)

// Summary describes a window of checks.
type Summary struct {
	Checks       int
	UptimePct    float64 // share of checks where the site answered without a 5xx
	ErrorRatePct float64 // share of checks that were not OK (4xx, 5xx or no response)
	// Latency percentiles in milliseconds, over every check that got a response,
	// failed ones included, so a slow 500 still shows up. Zero when HasLatency is false.
	P50, P95, P99 float64
	HasLatency    bool
	// Apdex with target T: OK and <= T is satisfied, OK and <= 4T is tolerating,
	// everything else (slower, or not OK) is frustrated.
	Apdex float64
}

// Summarize computes a Summary. An empty window returns the zero Summary.
func Summarize(results []check.Result, apdexT time.Duration) Summary {
	var s Summary
	s.Checks = len(results)
	if s.Checks == 0 {
		return s
	}
	var up, notOK, satisfied, tolerating int
	lat := make([]float64, 0, len(results))
	for _, r := range results {
		if r.Status == check.OK || r.Status == check.Warn {
			up++
		}
		if r.Status != check.OK {
			notOK++
		}
		if r.Responded() {
			lat = append(lat, float64(r.Latency)/float64(time.Millisecond))
		}
		if r.Status == check.OK {
			switch {
			case r.Latency <= apdexT:
				satisfied++
			case r.Latency <= 4*apdexT:
				tolerating++
			}
		}
	}
	n := float64(s.Checks)
	s.UptimePct = 100 * float64(up) / n
	s.ErrorRatePct = 100 * float64(notOK) / n
	s.Apdex = (float64(satisfied) + float64(tolerating)/2) / n
	if len(lat) > 0 {
		sort.Float64s(lat)
		s.HasLatency = true
		s.P50 = Percentile(lat, 50)
		s.P95 = Percentile(lat, 95)
		s.P99 = Percentile(lat, 99)
	}
	return s
}

// Percentile returns the nearest-rank percentile of sorted, which must be non-empty and
// ascending.
func Percentile(sorted []float64, p float64) float64 {
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}
