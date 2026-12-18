package web

import (
	"fmt"
	"html/template"
	"strings"
	"time"

	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/check"
)

// Trace geometry, in SVG user units. The grid in the CSS uses the same 8-unit step.
const (
	traceW   = 480
	traceH   = 64
	tracePad = 4
)

// Trace draws the response-time trace for recent checks (oldest first) as an inline SVG.
// Responded checks form the line; checks with no response or a 5xx get a red tick and
// break the line. The dashed line marks the slow threshold. All values are numbers
// computed here, so the markup is safe to emit unescaped.
func Trace(rs []check.Result, slow time.Duration, slots int) template.HTML {
	if len(rs) == 0 {
		return ""
	}
	// Scale to the slowest response in view, so normal variation is visible. The slow
	// threshold line is drawn only when it falls inside that range.
	var peak time.Duration
	for _, r := range rs {
		if r.Responded() && r.Latency > peak {
			peak = r.Latency
		}
	}
	top := peak + peak/4
	if top < 50*time.Millisecond {
		top = 50 * time.Millisecond
	}
	step := float64(traceW-2*tracePad) / float64(max(slots-1, 1))
	offset := slots - len(rs) // right-align so the newest check sits at the right edge
	y := func(d time.Duration) float64 {
		f := float64(d) / float64(top)
		return float64(traceH-tracePad) - f*float64(traceH-2*tracePad)
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="trace" viewBox="0 0 %d %d" role="img" aria-label="Response time for the last %d checks">`,
		traceW, traceH, len(rs))
	if slow < top {
		fmt.Fprintf(&b, `<line class="limit" x1="0" x2="%d" y1="%.1f" y2="%.1f"/>`, traceW, y(slow), y(slow))
	}

	var seg []string
	flush := func() {
		if len(seg) == 1 {
			seg = append(seg, seg[0]) // a lone point still draws as a dot via round caps
		}
		if len(seg) > 1 {
			fmt.Fprintf(&b, `<polyline class="line" pathLength="1" points="%s"/>`, strings.Join(seg, " "))
		}
		seg = seg[:0]
	}
	for i, r := range rs {
		x := float64(tracePad) + float64(offset+i)*step
		if r.Status == check.Down || r.Status == check.Error {
			flush()
			fmt.Fprintf(&b, `<line class="fail" x1="%.1f" x2="%.1f" y1="%d" y2="%d"/>`, x, x, tracePad, traceH-tracePad)
			continue
		}
		seg = append(seg, fmt.Sprintf("%.1f,%.1f", x, y(r.Latency)))
		if r.Status == check.Warn {
			fmt.Fprintf(&b, `<circle class="warn" cx="%.1f" cy="%.1f" r="2.5"/>`, x, y(r.Latency))
		}
	}
	flush()
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}
