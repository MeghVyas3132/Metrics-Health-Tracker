package monitor

import (
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/check"
	"github.com/prometheus/client_golang/prometheus"
)

// Metrics are the Prometheus series HealthTrack exports. Prometheus keeps the long-term
// history; Grafana and the alert rules read from it.
type Metrics struct {
	checks   *prometheus.CounterVec
	duration *prometheus.HistogramVec
	up       *prometheus.GaugeVec
	firing   *prometheus.GaugeVec
	last     *prometheus.GaugeVec
}

// NewMetrics registers the series on reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		checks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "healthtrack_checks_total",
			Help: "Health checks run, by service and result (ok, warn, error, down).",
		}, []string{"service", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "healthtrack_check_duration_seconds",
			Help:    "Time to response headers for checks that got a response.",
			Buckets: []float64{.025, .05, .1, .2, .3, .5, .75, 1, 1.5, 2, 3, 5, 10},
		}, []string{"service"}),
		up: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "healthtrack_up",
			Help: "1 if the last check got a non-5xx response, else 0.",
		}, []string{"service"}),
		firing: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "healthtrack_alert_firing",
			Help: "1 while HealthTrack's own multi-signal alert is firing for the service.",
		}, []string{"service"}),
		last: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "healthtrack_last_check_timestamp_seconds",
			Help: "Unix time of the last completed check.",
		}, []string{"service"}),
	}
	reg.MustRegister(m.checks, m.duration, m.up, m.firing, m.last)
	return m
}

// Observe records one result.
func (m *Metrics) Observe(service string, r check.Result) {
	m.checks.WithLabelValues(service, string(r.Status)).Inc()
	if r.Responded() {
		m.duration.WithLabelValues(service).Observe(r.Latency.Seconds())
	}
	up := 0.0
	if r.Status == check.OK || r.Status == check.Warn {
		up = 1
	}
	m.up.WithLabelValues(service).Set(up)
	m.last.WithLabelValues(service).Set(float64(r.At.Unix()))
}

// SetFiring records the alert state.
func (m *Metrics) SetFiring(service string, firing bool) {
	v := 0.0
	if firing {
		v = 1
	}
	m.firing.WithLabelValues(service).Set(v)
}

// Forget removes a deleted service's series so it stops showing in Grafana.
func (m *Metrics) Forget(service string) {
	for _, s := range []check.Status{check.OK, check.Warn, check.Error, check.Down} {
		m.checks.DeleteLabelValues(service, string(s))
	}
	m.duration.DeleteLabelValues(service)
	m.up.DeleteLabelValues(service)
	m.firing.DeleteLabelValues(service)
	m.last.DeleteLabelValues(service)
}
