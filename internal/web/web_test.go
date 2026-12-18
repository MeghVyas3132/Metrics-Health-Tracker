package web

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/check"
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/store"
)

type fakeMonitor struct {
	mu      sync.Mutex
	added   []string
	removed []string
}

func (f *fakeMonitor) Add(s store.Service) {
	f.mu.Lock()
	f.added = append(f.added, s.Name)
	f.mu.Unlock()
}
func (f *fakeMonitor) Remove(s store.Service) {
	f.mu.Lock()
	f.removed = append(f.removed, s.Name)
	f.mu.Unlock()
}

func newServer(t *testing.T) (http.Handler, *store.Store, *fakeMonitor) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fm := &fakeMonitor{}
	s := &Server{
		Store: st, Monitor: fm, Firing: func(int64) bool { return false },
		Metrics:       http.NotFoundHandler(),
		AdminPassword: "secret", ApdexT: 500 * time.Millisecond, SlowThreshold: time.Second,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return s.Handler(), st, fm
}

func do(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDashboardRendersRealData(t *testing.T) {
	h, st, _ := newServer(t)
	ctx := context.Background()
	svc, _ := st.AddService(ctx, store.Service{Name: "Zyphron <x>", URL: "https://zyphron.art", Interval: time.Minute, Timeout: 5 * time.Second})
	for i := 0; i < 5; i++ {
		st.AddCheck(ctx, svc.ID, check.Result{At: time.Now().Add(-time.Duration(5-i) * time.Minute), Status: check.OK, Code: 200, Latency: 200 * time.Millisecond})
	}
	st.AddCheck(ctx, svc.ID, check.Result{At: time.Now(), Status: check.Down, Err: "timeout"})
	rec := do(h, httptest.NewRequest("GET", "/", nil))
	body := rec.Body.String()
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	for _, want := range []string{"1 of 1 services is down.", "Zyphron &lt;x&gt;", `class="trace"`, `class="fail"`, "83.33%", "200 ms"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	if strings.Contains(body, "Zyphron <x>") {
		t.Error("service name not escaped")
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("missing CSP")
	}
}

func TestEmptyDashboardAndHeadlines(t *testing.T) {
	h, _, _ := newServer(t)
	if body := do(h, httptest.NewRequest("GET", "/", nil)).Body.String(); !strings.Contains(body, "Nothing is being checked yet.") {
		t.Error("empty headline missing")
	}
	cases := map[string][]string{
		"All 2 services are healthy.":                  {"up", "up"},
		"2 of 3 services are down.":                    {"down", "up", "down"},
		"1 of 2 services is slow or returning errors.": {"degraded", "up"},
		"Waiting for the first checks.":                {"pending"},
		"The service is healthy.":                      {"up"},
	}
	for want, states := range cases {
		var vs []ServiceView
		for _, s := range states {
			vs = append(vs, ServiceView{State: s})
		}
		if got := headline(vs); got != want {
			t.Errorf("headline(%v) = %q, want %q", states, got, want)
		}
	}
}

func TestAdminNeedsPassword(t *testing.T) {
	h, _, fm := newServer(t)
	for _, req := range []*http.Request{
		httptest.NewRequest("GET", "/admin", nil),
		httptest.NewRequest("POST", "/api/services", strings.NewReader(`{"name":"a","url":"https://a.example"}`)),
		httptest.NewRequest("DELETE", "/api/services/1", nil),
	} {
		if rec := do(h, req); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without auth: %d", req.Method, req.URL.Path, rec.Code)
		}
	}
	req := httptest.NewRequest("GET", "/admin", nil)
	req.SetBasicAuth("x", "wrong")
	if rec := do(h, req); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong password: %d", rec.Code)
	}
	if len(fm.added) != 0 {
		t.Fatal("unauthenticated add reached the monitor")
	}
}

func TestAdminDisabledWithoutPassword(t *testing.T) {
	st, _ := store.Open(filepath.Join(t.TempDir(), "d.db"))
	defer st.Close()
	s := &Server{Store: st, Monitor: &fakeMonitor{}, Firing: func(int64) bool { return false }, Metrics: http.NotFoundHandler(),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	req := httptest.NewRequest("GET", "/admin", nil)
	req.SetBasicAuth("x", "")
	if rec := do(s.Handler(), req); rec.Code != http.StatusForbidden {
		t.Fatalf("empty password must disable admin, got %d", rec.Code)
	}
}

func TestCrossSiteFormIsRejected(t *testing.T) {
	h, _, fm := newServer(t)
	form := url.Values{"name": {"evil"}, "url": {"https://evil.example"}}
	req := httptest.NewRequest("POST", "/admin/services", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.SetBasicAuth("admin", "secret") // the browser would attach saved credentials
	if rec := do(h, req); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST got %d", rec.Code)
	}
	if len(fm.added) != 0 {
		t.Fatal("cross-site add reached the monitor")
	}
}

func TestAddValidateAndDelete(t *testing.T) {
	h, st, fm := newServer(t)
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/services", strings.NewReader(body))
		req.SetBasicAuth("admin", "secret")
		return do(h, req)
	}
	for _, bad := range []string{
		`{"name":"","url":"https://a.example"}`,
		`{"name":"a","url":"ftp://a.example"}`,
		`{"name":"a","url":"https://user:pw@a.example"}`,
		`{"name":"a","url":"a.example"}`,
		`{"name":"a","url":"https://a.example","interval_seconds":5}`,
		`{"name":"a","url":"https://a.example","interval_seconds":20,"timeout_seconds":20}`,
		`{"name":"a","url":"https://a.example","extra":1}`,
	} {
		if rec := post(bad); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d", bad, rec.Code)
		}
	}
	rec := post(`{"name":"Site","url":"https://a.example"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add: %d %s", rec.Code, rec.Body)
	}
	var out struct{ ID int64 }
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec := post(`{"name":"Site","url":"https://b.example"}`); rec.Code != http.StatusConflict {
		t.Errorf("duplicate: %d", rec.Code)
	}
	svcs, _ := st.Services(context.Background())
	if len(svcs) != 1 || svcs[0].Interval != time.Minute || svcs[0].Timeout != 10*time.Second || len(fm.added) != 1 {
		t.Fatalf("defaults / monitor: %+v %v", svcs, fm.added)
	}
	req := httptest.NewRequest("DELETE", "/api/services/"+strconv.FormatInt(out.ID, 10), nil)
	req.SetBasicAuth("admin", "secret")
	if rec := do(h, req); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", rec.Code)
	}
	if len(fm.removed) != 1 {
		t.Fatal("monitor not told about delete")
	}
	if rec := do(h, httptest.NewRequest("GET", "/api/services/"+strconv.FormatInt(out.ID, 10)+"/checks", nil)); rec.Code != http.StatusNotFound {
		t.Errorf("checks for deleted service: %d", rec.Code)
	}
}

func TestStaticFontServed(t *testing.T) {
	h, _, _ := newServer(t)
	rec := do(h, httptest.NewRequest("GET", "/static/plex-cond-400.woff2", nil))
	if rec.Code != 200 || rec.Body.Len() < 1000 || !strings.Contains(rec.Header().Get("Cache-Control"), "max-age") {
		t.Fatalf("font: %d len=%d cache=%q", rec.Code, rec.Body.Len(), rec.Header().Get("Cache-Control"))
	}
}

func TestTraceIsBoundedAndNumeric(t *testing.T) {
	rs := []check.Result{
		{Status: check.OK, Latency: 100 * time.Millisecond},
		{Status: check.Down},
		{Status: check.Warn, Latency: 300 * time.Millisecond},
		{Status: check.OK, Latency: 200 * time.Millisecond},
	}
	svg := string(Trace(rs, time.Second, 40))
	if !strings.HasPrefix(svg, "<svg") || strings.Count(svg, `class="fail"`) != 1 || strings.Count(svg, "<polyline") != 2 {
		t.Fatalf("unexpected trace: %s", svg)
	}
	if strings.Contains(svg, `class="limit"`) {
		t.Error("1 s threshold drawn although every response is far below it")
	}
	if Trace(nil, time.Second, 40) != "" {
		t.Error("empty trace should render nothing")
	}
}
