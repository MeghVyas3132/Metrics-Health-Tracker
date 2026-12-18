// Command healthtrack checks websites and APIs on a schedule, exports Prometheus metrics,
// serves a dashboard and sends multi-signal alerts.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/alert"
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/check"
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/monitor"
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/store"
	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/web"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
)

func main() {
	// "healthtrack healthcheck" is the container health probe: the runtime image has no
	// shell or curl, so the binary checks itself.
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(env("HT_DB", "healthtrack.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	if err := seed(ctx, st, env("HT_SEED", ""), log); err != nil {
		return err
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metrics := monitor.NewMetrics(reg)

	var dedupe alert.Deduper = alert.NewMemoryDeduper()
	if addr := env("HT_REDIS_ADDR", ""); addr != "" {
		rc := redis.NewClient(&redis.Options{Addr: addr})
		defer rc.Close()
		dedupe = alert.RedisDeduper{Client: rc, Prefix: "healthtrack:"}
		log.Info("alert dedupe uses redis", "addr", addr)
	}
	var senders []alert.Sender
	if hook := env("HT_SLACK_WEBHOOK", ""); hook != "" {
		senders = append(senders, alert.SlackSender{URL: hook})
	}

	slow := ms("HT_SLOW_MS", 1000)
	mon := &monitor.Monitor{
		Store:  st,
		Prober: check.NewProber(env("HT_ALLOW_PRIVATE", "") == "true"),
		Eval: alert.NewEvaluator(alert.Rule{
			MinSignals:  num("HT_ALERT_MIN_SIGNALS", 2),
			Consecutive: num("HT_ALERT_CONSECUTIVE", 3),
		}),
		Notifier: &alert.Notifier{
			Senders: senders, Dedupe: dedupe, Fallback: alert.NewMemoryDeduper(),
			Cooldown: time.Duration(num("HT_ALERT_COOLDOWN_MIN", 30)) * time.Minute, Log: log,
		},
		Metrics: metrics,
		Cfg: monitor.Config{
			SlowThreshold: slow,
			ErrorRatePct:  float64(num("HT_ERROR_RATE_PCT", 5)),
			Window:        num("HT_ERROR_WINDOW", 20),
			Retention:     time.Duration(num("HT_RETENTION_DAYS", 7)) * 24 * time.Hour,
		},
		Log: log,
	}
	if err := mon.Start(ctx); err != nil {
		return err
	}

	srv := &web.Server{
		Store: st, Monitor: mon, Firing: mon.Eval.Firing,
		Metrics:       promhttp.HandlerFor(reg, promhttp.HandlerOpts{}),
		AdminPassword: env("HT_ADMIN_PASSWORD", ""),
		GrafanaURL:    env("HT_GRAFANA_URL", ""),
		ApdexT:        ms("HT_APDEX_MS", 500),
		SlowThreshold: slow,
		Log:           log,
	}
	hs := &http.Server{
		Addr:              env("HT_ADDR", ":8080"),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", hs.Addr)
		if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = hs.Shutdown(sctx)
	mon.Wait()
	return err
}

// seed adds "name=url,name=url" services when the database is empty.
func seed(ctx context.Context, st *store.Store, spec string, log *slog.Logger) error {
	if spec == "" {
		return nil
	}
	existing, err := st.Services(ctx)
	if err != nil || len(existing) > 0 {
		return err
	}
	for _, pair := range strings.Split(spec, ",") {
		name, u, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok {
			return fmt.Errorf("HT_SEED entry %q: want name=url", pair)
		}
		in := web.NewServiceInput{Name: name, URL: u}
		svc, err := in.Validate()
		if err != nil {
			return fmt.Errorf("HT_SEED entry %q: %w", pair, err)
		}
		if _, err := st.AddService(ctx, svc); err != nil {
			return err
		}
		log.Info("seeded service", "name", name, "url", u)
	}
	return nil
}

func healthcheck() int {
	addr := env("HT_ADDR", ":8080")
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + addr + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "healthz:", resp.Status)
		return 1
	}
	return 0
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

func num(k string, def int) int {
	if v, err := strconv.Atoi(env(k, "")); err == nil {
		return v
	}
	return def
}

func ms(k string, def int) time.Duration { return time.Duration(num(k, def)) * time.Millisecond }
