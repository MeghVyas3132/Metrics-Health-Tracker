package check

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestClassify(t *testing.T) {
	for code, want := range map[int]Status{200: OK, 204: OK, 301: OK, 404: Warn, 429: Warn, 500: Error, 503: Error} {
		if got := Classify(code); got != want {
			t.Errorf("Classify(%d) = %s, want %s", code, got, want)
		}
	}
}

func TestIsPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "140.238.167.7": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.0.0.5": false, "172.17.0.2": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::1": false,
		"fe80::1": false, "fd00::1": false, "::ffff:127.0.0.1": false,
	} {
		if got := IsPublic(netip.MustParseAddr(addr)); got != want {
			t.Errorf("IsPublic(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestProbeStatuses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(200)
		case "/missing":
			w.WriteHeader(404)
		case "/broken":
			w.WriteHeader(502)
		case "/slow":
			time.Sleep(300 * time.Millisecond)
		}
	}))
	defer srv.Close()
	p := NewProber(true) // the test server is on loopback
	ctx := context.Background()
	for path, want := range map[string]Status{"/ok": OK, "/missing": Warn, "/broken": Error} {
		r := p.Probe(ctx, srv.URL+path, time.Second)
		if r.Status != want || !r.Responded() || r.Latency <= 0 {
			t.Errorf("%s: %+v, want %s", path, r, want)
		}
	}
	r := p.Probe(ctx, srv.URL+"/slow", 100*time.Millisecond)
	if r.Status != Down || r.Latency != 0 || r.Err == "" {
		t.Errorf("timeout: %+v", r)
	}
}

func TestProbeBlocksPrivateTargets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	r := NewProber(false).Probe(context.Background(), srv.URL, time.Second)
	if r.Status != Down {
		t.Fatalf("loopback target was reachable: %+v", r)
	}
	if !strings.Contains(r.Err, ErrBlockedAddress.Error()) {
		t.Fatalf("want blocked-address error, got %q", r.Err)
	}
}

func TestProbeGuardsEveryRedirectHop(t *testing.T) {
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer inner.Close()
	outer := httptest.NewServer(http.RedirectHandler(inner.URL, http.StatusFound))
	defer outer.Close()
	outerPort := netip.MustParseAddrPort(outer.Listener.Addr().String()).Port()
	// Allow only the first hop. If redirects bypassed the guard, the inner server would
	// answer 200.
	p := newProber(func(ap netip.AddrPort) bool { return ap.Port() == outerPort })
	r := p.Probe(context.Background(), outer.URL, time.Second)
	if r.Status != Down || !strings.Contains(r.Err, ErrBlockedAddress.Error()) {
		t.Fatalf("redirect to a blocked address was followed: %+v", r)
	}
	// Sanity: with both allowed the same chain succeeds.
	if r := newProber(func(netip.AddrPort) bool { return true }).Probe(context.Background(), outer.URL, time.Second); r.Status != OK {
		t.Fatalf("unguarded chain: %+v", r)
	}
}
