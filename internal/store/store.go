// Package store provides SQLite-backed persistence. The whole server state is
// one database file inside DataDir; backup = copy that file.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	// Pure-Go SQLite driver (CGO-free).
	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a requested row does not exist.
var ErrNotFound = errors.New("not found")

// nowFunc is swappable so tests can travel in time.
var nowFunc = time.Now

// Store wraps the SQLite database.
type Store struct {
	db *sql.DB
}

// Open creates the parent directory if needed, opens the database in WAL mode
// with a busy timeout, applies pending migrations, and returns the store.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create data dir: %w", err)
		}
	}
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Owner-scale deployment: a single serialized connection avoids
	// SQLITE_BUSY entirely and is far beyond sufficient here.
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// migrations holds one SQL script per schema version; entry i is version i+1.
var migrations = []string{
	// v1 (M0): device registry.
	`CREATE TABLE IF NOT EXISTS devices (
		id            TEXT PRIMARY KEY,
		name          TEXT NOT NULL DEFAULT '',
		mode          TEXT NOT NULL DEFAULT 'assisted' CHECK (mode IN ('managed','assisted')),
		platform      TEXT NOT NULL DEFAULT '',
		public_key    BLOB,
		first_seen_at INTEGER NOT NULL,
		last_seen_at  INTEGER NOT NULL
	)`,
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}
	for i, script := range migrations {
		version := i + 1
		var one int
		err := s.db.QueryRowContext(ctx,
			`SELECT 1 FROM schema_migrations WHERE version = ?`, version).Scan(&one)
		switch {
		case err == nil:
			continue // already applied
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("check migration %d: %w", version, err)
		}
		if _, err := s.db.ExecContext(ctx, script); err != nil {
			return fmt.Errorf("apply migration %d: %w", version, err)
		}
		if _, err := s.db.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			version, nowFunc().Unix()); err != nil {
			return fmt.Errorf("record migration %d: %w", version, err)
		}
	}
	return nil
}

// Device is a registered device row. Mode is "managed" or "assisted".
type Device struct {
	ID          string
	Name        string
	Mode        string
	Platform    string
	PublicKey   []byte // nil until device keypairs land (M3)
	FirstSeenAt time.Time
	LastSeenAt  time.Time
}

// UpsertDevice inserts the device or refreshes name/platform/mode/last_seen
// while keeping the original first_seen. The agent is the source of truth
// for its mode (ADR-004); an absent mode keeps the stored value.
func (s *Store) UpsertDevice(ctx context.Context, d Device) error {
	if d.Mode == "" {
		d.Mode = "assisted"
	}
	now := nowFunc().Unix()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO devices (id, name, mode, platform, public_key, first_seen_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name         = excluded.name,
			mode         = excluded.mode,
			platform     = excluded.platform,
			last_seen_at = excluded.last_seen_at`,
		d.ID, d.Name, d.Mode, d.Platform, d.PublicKey, now, now)
	if err != nil {
		return fmt.Errorf("upsert device %s: %w", d.ID, err)
	}
	return nil
}

const deviceColumns = `id, name, mode, platform, public_key, first_seen_at, last_seen_at`

// UpsertHost records a host registration from the signaling hub: identity
// fields and mode refresh, first_seen stays untouched.
func (s *Store) UpsertHost(ctx context.Context, id, name, platform, mode string) error {
	return s.UpsertDevice(ctx, Device{ID: id, Name: name, Platform: platform, Mode: mode})
}

// DevicePubKey returns the stored public key for a device: (nil, nil) when
// the device is unknown or has no key registered yet (both are the TOFU
// first-use path, ADR-005); a real error only on storage failures.
func (s *Store) DevicePubKey(ctx context.Context, id string) ([]byte, error) {
	var pk []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT public_key FROM devices WHERE id = ?`, id).Scan(&pk)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("device pubkey %s: %w", id, err)
	}
	return pk, nil
}

// SetDevicePubKey records the public key, creating the device row if needed
// (TOFU first use, ADR-005). The rest of the row is filled by the next
// UpsertHost.
func (s *Store) SetDevicePubKey(ctx context.Context, id string, pub []byte) error {
	if len(pub) == 0 {
		return errors.New("empty public key")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO devices (id, public_key, first_seen_at, last_seen_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET public_key = excluded.public_key`,
		id, pub, nowFunc().Unix(), nowFunc().Unix())
	if err != nil {
		return fmt.Errorf("set device pubkey %s: %w", id, err)
	}
	return nil
}

func scanDevice(row interface{ Scan(...any) error }) (Device, error) {
	var d Device
	var mode string
	var first, last int64
	if err := row.Scan(&d.ID, &d.Name, &mode, &d.Platform, &d.PublicKey, &first, &last); err != nil {
		return Device{}, err
	}
	d.Mode = mode
	d.FirstSeenAt = time.Unix(first, 0)
	d.LastSeenAt = time.Unix(last, 0)
	return d, nil
}

// GetDevice returns the device with the given id, or ErrNotFound.
func (s *Store) GetDevice(ctx context.Context, id string) (Device, error) {
	d, err := scanDevice(s.db.QueryRowContext(ctx,
		`SELECT `+deviceColumns+` FROM devices WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, ErrNotFound
	}
	if err != nil {
		return Device{}, fmt.Errorf("get device %s: %w", id, err)
	}
	return d, nil
}

// ListDevices returns all devices, most recently seen first.
func (s *Store) ListDevices(ctx context.Context) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+deviceColumns+` FROM devices ORDER BY last_seen_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("list devices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, fmt.Errorf("scan device: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
