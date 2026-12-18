// Package store keeps the list of monitored services and recent check results in SQLite.
// Long-term history lives in Prometheus; this keeps only what the dashboard and the
// alerting window need, and prunes older rows.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MeghVyas3132/Metrics-Health-Tracker/internal/check"

	_ "modernc.org/sqlite"
)

// Service is one monitored URL.
type Service struct {
	ID       int64
	Name     string
	URL      string
	Interval time.Duration
	Timeout  time.Duration
}

// ErrNotFound is returned when a service does not exist.
var ErrNotFound = errors.New("service not found")

// ErrDuplicate is returned when a service with the same name or URL exists.
var ErrDuplicate = errors.New("a service with this name or URL already exists")

// Store wraps the database.
type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS services (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	name       TEXT NOT NULL UNIQUE,
	url        TEXT NOT NULL UNIQUE,
	interval_s INTEGER NOT NULL,
	timeout_s  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS checks (
	service_id INTEGER NOT NULL REFERENCES services(id) ON DELETE CASCADE,
	at_ms      INTEGER NOT NULL,
	status     TEXT NOT NULL,
	latency_us INTEGER,
	code       INTEGER NOT NULL,
	err        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS checks_service_at ON checks(service_id, at_ms);
`

// Open opens (and creates if needed) the database at path.
func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite allows one writer; serialising avoids "database is locked"
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Ping checks the database is usable.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// AddService inserts svc and returns it with its ID.
func (s *Store) AddService(ctx context.Context, svc Service) (Service, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO services(name, url, interval_s, timeout_s) VALUES(?, ?, ?, ?)`,
		svc.Name, svc.URL, int(svc.Interval/time.Second), int(svc.Timeout/time.Second))
	if err != nil {
		if isUnique(err) {
			return Service{}, ErrDuplicate
		}
		return Service{}, err
	}
	svc.ID, err = res.LastInsertId()
	return svc, err
}

// DeleteService removes a service and its checks.
func (s *Store) DeleteService(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM services WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Services lists all services ordered by name.
func (s *Store) Services(ctx context.Context) ([]Service, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, url, interval_s, timeout_s FROM services ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Service
	for rows.Next() {
		var svc Service
		var iv, to int
		if err := rows.Scan(&svc.ID, &svc.Name, &svc.URL, &iv, &to); err != nil {
			return nil, err
		}
		svc.Interval, svc.Timeout = time.Duration(iv)*time.Second, time.Duration(to)*time.Second
		out = append(out, svc)
	}
	return out, rows.Err()
}

// Service returns one service.
func (s *Store) Service(ctx context.Context, id int64) (Service, error) {
	var svc Service
	var iv, to int
	err := s.db.QueryRowContext(ctx, `SELECT id, name, url, interval_s, timeout_s FROM services WHERE id = ?`, id).
		Scan(&svc.ID, &svc.Name, &svc.URL, &iv, &to)
	if errors.Is(err, sql.ErrNoRows) {
		return Service{}, ErrNotFound
	}
	svc.Interval, svc.Timeout = time.Duration(iv)*time.Second, time.Duration(to)*time.Second
	return svc, err
}

// AddCheck stores one result.
func (s *Store) AddCheck(ctx context.Context, serviceID int64, r check.Result) error {
	var lat any
	if r.Responded() {
		lat = r.Latency.Microseconds()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO checks(service_id, at_ms, status, latency_us, code, err) VALUES(?, ?, ?, ?, ?, ?)`,
		serviceID, r.At.UnixMilli(), string(r.Status), lat, r.Code, r.Err)
	return err
}

// ChecksSince returns a service's checks at or after since, oldest first.
func (s *Store) ChecksSince(ctx context.Context, serviceID int64, since time.Time) ([]check.Result, error) {
	return s.query(ctx, `SELECT at_ms, status, latency_us, code, err FROM checks
		WHERE service_id = ? AND at_ms >= ? ORDER BY at_ms`, serviceID, since.UnixMilli())
}

// LastChecks returns a service's most recent n checks, newest first.
func (s *Store) LastChecks(ctx context.Context, serviceID int64, n int) ([]check.Result, error) {
	return s.query(ctx, `SELECT at_ms, status, latency_us, code, err FROM checks
		WHERE service_id = ? ORDER BY at_ms DESC LIMIT ?`, serviceID, n)
}

// Prune deletes checks older than before and returns how many were removed.
func (s *Store) Prune(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM checks WHERE at_ms < ?`, before.UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) query(ctx context.Context, q string, args ...any) ([]check.Result, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []check.Result
	for rows.Next() {
		var r check.Result
		var at int64
		var status string
		var lat sql.NullInt64
		if err := rows.Scan(&at, &status, &lat, &r.Code, &r.Err); err != nil {
			return nil, err
		}
		r.At = time.UnixMilli(at)
		r.Status = check.Status(status)
		if lat.Valid {
			r.Latency = time.Duration(lat.Int64) * time.Microsecond
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
