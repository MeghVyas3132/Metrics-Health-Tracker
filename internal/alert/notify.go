package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/redis/go-redis/v9"
)

// Sender delivers one message.
type Sender interface {
	Send(ctx context.Context, text string) error
}

// SlackSender posts to a Slack incoming webhook.
type SlackSender struct {
	URL    string
	Client *http.Client
}

// Send implements Sender.
func (s SlackSender) Send(ctx context.Context, text string) error {
	body, _ := json.Marshal(map[string]string{"text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c := s.Client
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("slack webhook returned %s", resp.Status)
	}
	return nil
}

// RedisDeduper is a Deduper backed by Redis SET NX EX, so the cooldown survives restarts.
type RedisDeduper struct {
	Client *redis.Client
	Prefix string
}

// Allow implements Deduper.
func (r RedisDeduper) Allow(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	return r.Client.SetNX(ctx, r.Prefix+key, 1, ttl).Result()
}

// Notifier sends firing and resolved messages.
type Notifier struct {
	Senders  []Sender
	Dedupe   Deduper
	Fallback Deduper // used when Dedupe returns an error (for example Redis is down)
	Cooldown time.Duration
	Log      *slog.Logger
}

// Notify sends text for service key. Firing messages are deduplicated; resolved messages
// always go out, because the evaluator only produces one per incident.
func (n *Notifier) Notify(ctx context.Context, key string, ev Event, text string) {
	if ev == Firing {
		ok, err := n.Dedupe.Allow(ctx, "alert:"+key, n.Cooldown)
		if err != nil {
			n.Log.Warn("alert dedupe store unavailable, using in-process fallback", "err", err)
			ok, _ = n.Fallback.Allow(ctx, "alert:"+key, n.Cooldown)
		}
		if !ok {
			n.Log.Info("alert suppressed (cooldown)", "service", key)
			return
		}
	}
	n.Log.Info("alert", "service", key, "event", map[Event]string{Firing: "firing", Resolved: "resolved"}[ev], "text", text)
	for _, s := range n.Senders {
		if err := s.Send(ctx, text); err != nil {
			n.Log.Error("alert delivery failed", "service", key, "err", err)
		}
	}
}
