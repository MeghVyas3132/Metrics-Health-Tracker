# HealthTrack

Checks websites and APIs on a schedule, shows their health on a live page, and sends an
alert only when a problem is real.

Live: [sre.zyphron.art](https://sre.zyphron.art)

## What it does

- Sends an HTTP request to each site on its own schedule (10 s to 1 h) and records the
  result: ok (2xx/3xx), warn (4xx), error (5xx) or down (no response).
- Shows, per site, the last 24 hours: uptime, error rate, p50/p95/p99 response time,
  Apdex, and a response-time trace of the last 40 checks.
- Exports Prometheus metrics; Prometheus keeps 30 days of history and Grafana shows it.
- Alerts on Slack only when at least 2 of 3 signals agree for 3 checks in a row:
  1. the check failed,
  2. the response was slow (over 1 s) or missing,
  3. more than 5% of the last 20 checks failed.

  A recovery message is sent after 3 good checks in a row. Repeat alerts inside a
  30-minute cooldown are dropped, using Redis so the cooldown survives restarts.

## Design choices

- **One Go binary.** Checker, dashboard, JSON API and metrics in about 1,700 lines of Go
  with three dependencies (Prometheus client, Redis client, pure-Go SQLite).
- **SQLite holds only the site list and 7 days of checks.** Long-term history is
  Prometheus's job.
- **Percentiles include failed responses**, so a slow 500 is not hidden.
- **Safe to run in public.** Requests to private, loopback and link-local addresses
  are refused at connect time, on every redirect hop, so the checker cannot be used to
  reach the host's internal network. The admin page needs a password and refuses
  cross-site form posts.

## Metrics

| Metric | Type | Labels |
|---|---|---|
| `healthtrack_checks_total` | counter | service, status |
| `healthtrack_check_duration_seconds` | histogram | service |
| `healthtrack_up` | gauge | service |
| `healthtrack_alert_firing` | gauge | service |
| `healthtrack_last_check_timestamp_seconds` | gauge | service |

Prometheus rules in `deploy/prometheus/rules.yml` record p95 and error ratio per service
and define `ServiceDown`, `ServiceSlow` and `ChecksStalled`.

## Run locally

```sh
go run ./cmd/healthtrack          # http://localhost:8080
HT_ADMIN_PASSWORD=dev HT_SEED="GitHub=https://github.com" go run ./cmd/healthtrack
go test -race ./...
```

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `HT_ADDR` | `:8080` | listen address |
| `HT_DB` | `healthtrack.db` | SQLite file |
| `HT_ADMIN_PASSWORD` | empty | password for `/admin`; empty disables every write |
| `HT_REDIS_ADDR` | empty | Redis for alert cooldowns; in-memory if empty |
| `HT_SLACK_WEBHOOK` | empty | Slack incoming webhook; alerts are only logged if empty |
| `HT_SEED` | empty | `name=url,name=url` added when the database is empty |
| `HT_SLOW_MS` | `1000` | slower than this counts as slow |
| `HT_APDEX_MS` | `500` | Apdex target |
| `HT_ALERT_MIN_SIGNALS` | `2` | signals that must agree |
| `HT_ALERT_CONSECUTIVE` | `3` | bad checks in a row to alert, good ones to recover |
| `HT_ERROR_RATE_PCT` / `HT_ERROR_WINDOW` | `5` / `20` | error-rate signal |
| `HT_ALERT_COOLDOWN_MIN` | `30` | minutes before the same alert can repeat |
| `HT_RETENTION_DAYS` | `7` | days of checks kept in SQLite |
| `HT_ALLOW_PRIVATE` | `false` | allow private targets (local testing only) |

## Deploy

`deploy/` runs the app, Redis, Prometheus and Grafana with Docker Compose behind the
server's shared Caddy proxy (the app and Grafana join the external `edge` network).

```sh
cd deploy
cp .env.example .env      # set passwords
docker compose up -d --build
cp sre.zyphron.art.caddy /srv/edge/sites/   # only after DNS points at the server
docker exec edge-caddy-1 caddy reload --config /etc/caddy/Caddyfile
```

### CI/CD

`.github/workflows/ci.yml` runs on every push and pull request: gofmt, go vet,
staticcheck, govulncheck, race-enabled tests, promtool on the Prometheus rules, the
Compose config, shellcheck, and an arm64 image build.

On `main`, once every check passes, the deploy job streams the image to the server over
SSH. The deploy key is pinned in `authorized_keys` to
`command="/usr/local/bin/healthtrack-deploy",restrict`, a root-owned copy of
`deploy/remote-deploy.sh`, so it can do nothing except deploy a commit that is on `main`.
The script loads the image, restarts only HealthTrack's containers, waits for the health
check, and rolls back to the previous image and commit if the app does not become
healthy. The shared Caddy proxy is never touched by CI.

Secrets: `OCI_DEPLOY_KEY`, `OCI_HOST`, `OCI_KNOWN_HOSTS`.

The earlier Python/Next.js version is on the `legacy-python` branch.

## Font

The bundled IBM Plex Sans Condensed font is under the SIL Open Font License
(`internal/web/static/OFL.txt`).
