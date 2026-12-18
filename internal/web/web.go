// Package web serves the dashboard, the JSON API, the admin page and /metrics.
package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/check"
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/stats"
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// MaxServices bounds how many URLs one instance checks.
const MaxServices = 50

// Monitor is the part of monitor.Monitor the web layer needs.
type Monitor interface {
	Add(store.Service)
	Remove(store.Service)
}

// Firing reports whether a service is alerting.
type Firing func(id int64) bool

// Server holds the handlers' dependencies.
type Server struct {
	Store         *store.Store
	Monitor       Monitor
	Firing        Firing
	Metrics       http.Handler
	AdminPassword string // empty disables every write endpoint
	GrafanaURL    string
	ApdexT        time.Duration
	SlowThreshold time.Duration
	Log           *slog.Logger

	tmpl *template.Template
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	s.tmpl = template.Must(template.New("").Funcs(template.FuncMap{
		"ms":  func(f float64) string { return strconv.FormatFloat(f, 'f', 0, 64) },
		"pct": func(f float64) string { return strconv.FormatFloat(f, 'f', 2, 64) },
		"f2":  func(f float64) string { return strconv.FormatFloat(f, 'f', 2, 64) },
		"ago": ago,
		"dict": func(kv ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		},
		"deref": func(p *float64) float64 {
			if p == nil {
				return 0
			}
			return *p
		},
	}).ParseFS(templateFS, "templates/*.html"))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.dashboard)
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.Handle("GET /static/", http.StripPrefix("/", cacheFor(http.FileServerFS(staticFS), 7*24*time.Hour)))
	mux.Handle("GET /metrics", s.Metrics)
	mux.HandleFunc("GET /api/services", s.apiList)
	mux.HandleFunc("GET /api/services/{id}/checks", s.apiChecks)

	admin := http.NewServeMux()
	admin.HandleFunc("GET /admin", s.adminPage)
	admin.HandleFunc("POST /admin/services", s.adminAdd)
	admin.HandleFunc("POST /admin/services/{id}/delete", s.adminDelete)
	admin.HandleFunc("POST /api/services", s.apiAdd)
	admin.HandleFunc("DELETE /api/services/{id}", s.apiDelete)
	// Browsers resend Basic credentials on cross-site requests, so writes also need
	// cross-origin protection (Sec-Fetch-Site / Origin checks).
	guarded := http.NewCrossOriginProtection().Handler(s.requireAdmin(admin))
	mux.Handle("/admin", guarded)
	mux.Handle("/admin/", guarded)
	mux.Handle("POST /api/services", guarded)
	mux.Handle("DELETE /api/services/{id}", guarded)

	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func cacheFor(next http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(int(d.Seconds())))
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.AdminPassword == "" {
			http.Error(w, "admin is disabled on this instance", http.StatusForbidden)
			return
		}
		_, pass, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(pass), []byte(s.AdminPassword)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="HealthTrack admin", charset="UTF-8"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ServiceView is one service as the dashboard and API show it.
type ServiceView struct {
	ID        int64         `json:"id"`
	Name      string        `json:"name"`
	URL       string        `json:"url"`
	IntervalS int           `json:"interval_seconds"`
	TimeoutS  int           `json:"timeout_seconds"`
	State     string        `json:"state"` // up, degraded, down, pending
	Firing    bool          `json:"alert_firing"`
	Last      *CheckView    `json:"last_check,omitempty"`
	Day       stats.Summary `json:"-"`
	DayJSON   SummaryView   `json:"last_24h"`
	Trace     template.HTML `json:"-"`
}

// SummaryView is the JSON form of a stats.Summary.
type SummaryView struct {
	Checks       int      `json:"checks"`
	UptimePct    float64  `json:"uptime_percent"`
	ErrorRatePct float64  `json:"error_rate_percent"`
	P50Ms        *float64 `json:"p50_ms"`
	P95Ms        *float64 `json:"p95_ms"`
	P99Ms        *float64 `json:"p99_ms"`
	Apdex        float64  `json:"apdex"`
}

// CheckView is one check in API output.
type CheckView struct {
	At        time.Time `json:"at"`
	Status    string    `json:"status"`
	LatencyMs *float64  `json:"latency_ms"`
	Code      int       `json:"code,omitempty"`
	Error     string    `json:"error,omitempty"`
}

func toCheckView(r check.Result) CheckView {
	cv := CheckView{At: r.At.UTC(), Status: string(r.Status), Code: r.Code, Error: r.Err}
	if r.Responded() {
		ms := float64(r.Latency.Microseconds()) / 1000
		cv.LatencyMs = &ms
	}
	return cv
}

func (s *Server) views(ctx context.Context) ([]ServiceView, error) {
	svcs, err := s.Store.Services(ctx)
	if err != nil {
		return nil, err
	}
	since := time.Now().Add(-24 * time.Hour)
	out := make([]ServiceView, 0, len(svcs))
	for _, svc := range svcs {
		day, err := s.Store.ChecksSince(ctx, svc.ID, since)
		if err != nil {
			return nil, err
		}
		v := ServiceView{
			ID: svc.ID, Name: svc.Name, URL: svc.URL,
			IntervalS: int(svc.Interval / time.Second), TimeoutS: int(svc.Timeout / time.Second),
			Firing: s.Firing(svc.ID), State: "pending",
		}
		v.Day = stats.Summarize(day, s.ApdexT)
		v.DayJSON = SummaryView{Checks: v.Day.Checks, UptimePct: v.Day.UptimePct, ErrorRatePct: v.Day.ErrorRatePct, Apdex: v.Day.Apdex}
		if v.Day.HasLatency {
			p50, p95, p99 := v.Day.P50, v.Day.P95, v.Day.P99
			v.DayJSON.P50Ms, v.DayJSON.P95Ms, v.DayJSON.P99Ms = &p50, &p95, &p99
		}
		start := len(day) - 40
		if start < 0 {
			start = 0
		}
		v.Trace = Trace(day[start:], s.SlowThreshold, 40)
		if n := len(day); n > 0 {
			last := day[n-1]
			cv := toCheckView(last)
			v.Last = &cv
			switch {
			case v.Firing || last.Status == check.Down || last.Status == check.Error:
				v.State = "down"
			case last.Status == check.Warn || last.Latency > s.SlowThreshold:
				v.State = "degraded"
			default:
				v.State = "up"
			}
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	vs, err := s.views(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, "dashboard.html", map[string]any{
		"Services": vs, "Headline": headline(vs), "HeadlineClass": headlineClass(vs), "GrafanaURL": s.GrafanaURL,
		"ApdexMs": s.ApdexT.Milliseconds(), "SlowMs": s.SlowThreshold.Milliseconds(),
	})
}

func (s *Server) adminPage(w http.ResponseWriter, r *http.Request) {
	vs, err := s.views(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, "admin.html", map[string]any{"Services": vs, "Error": r.URL.Query().Get("error"), "Max": MaxServices})
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok\n"))
}

func (s *Server) apiList(w http.ResponseWriter, r *http.Request) {
	vs, err := s.views(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vs)
}

func (s *Server) apiChecks(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	if _, err := s.Store.Service(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	} else if err != nil {
		s.fail(w, err)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rs, err := s.Store.LastChecks(r.Context(), id, limit)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]CheckView, 0, len(rs))
	for _, c := range rs {
		out = append(out, toCheckView(c))
	}
	writeJSON(w, http.StatusOK, out)
}

// NewServiceInput is what the admin form and POST /api/services accept.
type NewServiceInput struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	IntervalS int    `json:"interval_seconds"`
	TimeoutS  int    `json:"timeout_seconds"`
}

// Validate checks the input and fills defaults.
func (in *NewServiceInput) Validate() (store.Service, error) {
	in.Name = strings.TrimSpace(in.Name)
	in.URL = strings.TrimSpace(in.URL)
	if in.Name == "" || len(in.Name) > 60 {
		return store.Service{}, errors.New("name must be 1 to 60 characters")
	}
	u, err := url.Parse(in.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || len(in.URL) > 2048 {
		return store.Service{}, errors.New("url must be a full http:// or https:// address without credentials")
	}
	if in.IntervalS == 0 {
		in.IntervalS = 60
	}
	if in.TimeoutS == 0 {
		in.TimeoutS = 10
	}
	if in.IntervalS < 10 || in.IntervalS > 3600 {
		return store.Service{}, errors.New("interval must be 10 to 3600 seconds")
	}
	if in.TimeoutS < 1 || in.TimeoutS > 30 || in.TimeoutS >= in.IntervalS {
		return store.Service{}, errors.New("timeout must be 1 to 30 seconds and shorter than the interval")
	}
	return store.Service{Name: in.Name, URL: u.String(),
		Interval: time.Duration(in.IntervalS) * time.Second, Timeout: time.Duration(in.TimeoutS) * time.Second}, nil
}

func (s *Server) add(ctx context.Context, in NewServiceInput) (store.Service, int, error) {
	svc, err := in.Validate()
	if err != nil {
		return store.Service{}, http.StatusBadRequest, err
	}
	existing, err := s.Store.Services(ctx)
	if err != nil {
		return store.Service{}, http.StatusInternalServerError, err
	}
	if len(existing) >= MaxServices {
		return store.Service{}, http.StatusConflict, errors.New("service limit reached")
	}
	svc, err = s.Store.AddService(ctx, svc)
	if errors.Is(err, store.ErrDuplicate) {
		return store.Service{}, http.StatusConflict, err
	}
	if err != nil {
		return store.Service{}, http.StatusInternalServerError, err
	}
	s.Monitor.Add(svc)
	s.Log.Info("service added", "id", svc.ID, "name", svc.Name, "url", svc.URL)
	return svc, http.StatusCreated, nil
}

func (s *Server) remove(ctx context.Context, idStr string) (int, error) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return http.StatusBadRequest, errors.New("bad id")
	}
	svc, err := s.Store.Service(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return http.StatusNotFound, err
	}
	if err != nil {
		return http.StatusInternalServerError, err
	}
	s.Monitor.Remove(svc)
	if err := s.Store.DeleteService(ctx, id); err != nil {
		return http.StatusInternalServerError, err
	}
	s.Log.Info("service removed", "id", svc.ID, "name", svc.Name)
	return http.StatusNoContent, nil
}

func (s *Server) apiAdd(w http.ResponseWriter, r *http.Request) {
	var in NewServiceInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	svc, code, err := s.add(r.Context(), in)
	if err != nil {
		s.clientOrServer(w, code, err)
		return
	}
	writeJSON(w, code, map[string]any{"id": svc.ID, "name": svc.Name, "url": svc.URL})
}

func (s *Server) apiDelete(w http.ResponseWriter, r *http.Request) {
	code, err := s.remove(r.Context(), r.PathValue("id"))
	if err != nil {
		s.clientOrServer(w, code, err)
		return
	}
	w.WriteHeader(code)
}

func (s *Server) adminAdd(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	iv, _ := strconv.Atoi(r.PostFormValue("interval_seconds"))
	to, _ := strconv.Atoi(r.PostFormValue("timeout_seconds"))
	_, code, err := s.add(r.Context(), NewServiceInput{Name: r.PostFormValue("name"), URL: r.PostFormValue("url"), IntervalS: iv, TimeoutS: to})
	if err != nil {
		if code >= 500 {
			s.fail(w, err)
			return
		}
		http.Redirect(w, r, "/admin?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) adminDelete(w http.ResponseWriter, r *http.Request) {
	code, err := s.remove(r.Context(), r.PathValue("id"))
	if err != nil && code >= 500 {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) clientOrServer(w http.ResponseWriter, code int, err error) {
	if code >= 500 {
		s.fail(w, err)
		return
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		s.Log.Error("render", "template", name, "err", err)
	}
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	s.Log.Error("request failed", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func headlineClass(vs []ServiceView) string {
	cls := ""
	for _, v := range vs {
		switch v.State {
		case "down":
			return "is-down"
		case "degraded":
			cls = "is-slow"
		}
	}
	return cls
}

// headline is the one-sentence state of everything on the page.
func headline(vs []ServiceView) string {
	var down, degraded, pending int
	for _, v := range vs {
		switch v.State {
		case "down":
			down++
		case "degraded":
			degraded++
		case "pending":
			pending++
		}
	}
	n := len(vs)
	plural := func(k int, one, many string) string {
		if k == 1 {
			return one
		}
		return many
	}
	switch {
	case n == 0:
		return "Nothing is being checked yet."
	case down > 0:
		return fmt.Sprintf("%d of %d services %s down.", down, n, plural(down, "is", "are"))
	case degraded > 0:
		return fmt.Sprintf("%d of %d services %s slow or returning errors.", degraded, n, plural(degraded, "is", "are"))
	case pending == n:
		return "Waiting for the first checks."
	case n == 1:
		return "The service is healthy."
	default:
		return fmt.Sprintf("All %d services are healthy.", n)
	}
}

func ago(t time.Time) string {
	d := time.Since(t).Round(time.Second)
	switch {
	case d < time.Minute:
		return strconv.Itoa(int(d.Seconds())) + "s ago"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + "m ago"
	default:
		return strconv.Itoa(int(d.Hours())) + "h ago"
	}
}
