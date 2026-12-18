// Package check runs one HTTP health check and classifies the result.
package check

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// Status is the outcome of one check.
type Status string

const (
	OK    Status = "ok"    // 2xx or 3xx
	Warn  Status = "warn"  // 4xx: the site answered, but not with success
	Error Status = "error" // 5xx
	Down  Status = "down"  // no HTTP response at all (DNS, connect, TLS, timeout)
)

// Result is one completed check.
type Result struct {
	At      time.Time
	Status  Status
	Latency time.Duration // time to response headers; 0 when Down
	Code    int           // HTTP status code; 0 when Down
	Err     string        // set when Down
}

// Responded reports whether the target sent an HTTP response.
func (r Result) Responded() bool { return r.Status != Down }

// Classify maps an HTTP status code to a Status.
func Classify(code int) Status {
	switch {
	case code >= 500:
		return Error
	case code >= 400:
		return Warn
	default:
		return OK
	}
}

// ErrBlockedAddress is returned when a target resolves to an address that is not public.
var ErrBlockedAddress = errors.New("target resolves to a private, loopback or link-local address")

// Prober performs checks. The zero value is not usable; call NewProber.
type Prober struct {
	client *http.Client
}

// NewProber returns a Prober. Unless allowPrivate is set, every connection (including
// those made while following redirects) is refused if the address is not public, so a
// public instance cannot be used to reach services inside the host's network.
func NewProber(allowPrivate bool) *Prober {
	return newProber(func(ap netip.AddrPort) bool { return allowPrivate || IsPublic(ap.Addr()) })
}

func newProber(allowed func(netip.AddrPort) bool) *Prober {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	dialer.Control = func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		if !allowed(ap) {
			return fmt.Errorf("%w: %s", ErrBlockedAddress, ap.Addr())
		}
		return nil
	}
	transport := &http.Transport{
		Proxy:               nil,
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        50,
		IdleConnTimeout:     90 * time.Second,
		DisableKeepAlives:   true, // each check measures a fresh connection, like a new visitor
	}
	return &Prober{client: &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}}
}

// IsPublic reports whether ip is a globally routable unicast address.
func IsPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	// Carrier-grade NAT (100.64.0.0/10) is not covered by IsPrivate.
	if netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
		return false
	}
	return true
}

// Probe sends one GET to url and waits at most timeout for the response headers.
func (p *Prober) Probe(ctx context.Context, url string, timeout time.Duration) Result {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res := Result{At: time.Now()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		res.Status, res.Err = Down, err.Error()
		return res
	}
	req.Header.Set("User-Agent", "HealthTrack/1.0 (+https://sre.zyphron.art)")
	start := time.Now()
	resp, err := p.client.Do(req)
	if err != nil {
		res.Status, res.Err = Down, err.Error()
		return res
	}
	res.Latency = time.Since(start)
	resp.Body.Close()
	res.Code = resp.StatusCode
	res.Status = Classify(resp.StatusCode)
	return res
}
