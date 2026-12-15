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

// Audit appends one audit entry (ADR-008). Best-effort by callers: a
// failed write must never block the action that produced it.
func (s *Store) Audit(ctx context.Context, actor, action, details string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO audit (ts, actor, action, details) VALUES (?, ?, ?, ?)`,
		nowFunc().Unix(), actor, action, details)
	if err != nil {
		return fmt.Errorf("audit insert: %w", err)
	}
	return nil
}

// AuditEntry is one row of the audit trail.
type AuditEntry struct {
	ID      int64  `json:"id"`
	TS      int64  `json:"ts"`
	Actor   string `json:"actor"`
	Action  string `json:"action"`
	Details string `json:"details"`
}

// ListAudit returns up to limit newest entries.
func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, ts, actor, action, details FROM audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("audit list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.TS, &e.Actor, &e.Action, &e.Details); err != nil {
			return nil, fmt.Errorf("audit scan: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListAuditFiltered returns up to limit newest entries with an exact actor
// match and/or an action-prefix match. Empty filters are skipped; action
// prefixes ("device.", "admin.") are how the operator scopes a tail.
func (s *Store) ListAuditFiltered(ctx context.Context, limit int, actor, action string) ([]AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	q := `SELECT id, ts, actor, action, details FROM audit WHERE 1=1`
	args := []any{}
	if actor != "" {
		q += ` AND actor = ?`
		args = append(args, actor)
	}
	if action != "" {
		q += ` AND action LIKE ?`
		args = append(args, action+"%")
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("audit list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.TS, &e.Actor, &e.Action, &e.Details); err != nil {
			return nil, fmt.Errorf("audit scan: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// MetaGet returns a metadata value; ErrNotFound when unset.
func (s *Store) MetaGet(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("meta get %s: %w", key, err)
	}
	return v, nil
}

// MetaSet writes a metadata value (insert or update).
func (s *Store) MetaSet(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("meta set %s: %w", key, err)
	}
	return nil
}

// AdminUser is the admin-plane account (login + password + TOTP). A
// single row; TOTPOn false means the first-run enrollment has not been
// confirmed yet.
type AdminUser struct {
	Username     string
	PasswordHash string
	TOTPSecret   string
	TOTPOn       bool
}

// AdminAccount returns the admin account; ErrNotFound before the
// first-run setup creates it.
func (s *Store) AdminAccount(ctx context.Context) (*AdminUser, error) {
	var u AdminUser
	var on int
	err := s.db.QueryRowContext(ctx,
		`SELECT username, password_hash, totp_secret, totp_on FROM admin_user WHERE id = 1`,
	).Scan(&u.Username, &u.PasswordHash, &u.TOTPSecret, &on)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("admin account: %w", err)
	}
	u.TOTPOn = on != 0
	return &u, nil
}

// AdminAccountCreate stores the account created by the first-run setup.
// It fails if a row already exists — setup runs exactly once.
func (s *Store) AdminAccountCreate(ctx context.Context, u AdminUser) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO admin_user (id, username, password_hash, totp_secret, totp_on, created_at)
		VALUES (1, ?, ?, ?, 0, ?)`,
		u.Username, u.PasswordHash, u.TOTPSecret, nowFunc().Unix())
	if err != nil {
		return fmt.Errorf("admin account create: %w", err)
	}
	return nil
}

// AdminAccountConfirmTOTP marks the enrollment confirmed after the
// first valid code.
func (s *Store) AdminAccountConfirmTOTP(ctx context.Context) error {
	res, err := s.db.ExecContext(ctx, `UPDATE admin_user SET totp_on = 1 WHERE id = 1`)
	if err != nil {
		return fmt.Errorf("admin confirm totp: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ResetDeviceKey clears the stored public key so the next host connect
// re-runs TOFU registration (ADR-008: the recovery path for a compromised
// or replaced device key).
func (s *Store) ResetDeviceKey(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devices SET public_key = NULL WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("reset device key %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RenameDevice sets a device's display name (ADR-008 admin action).
func (s *Store) RenameDevice(ctx context.Context, id, name string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devices SET name = ? WHERE id = ?`, name, id)
	if err != nil {
		return fmt.Errorf("rename device %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetDeviceMode overrides a device's mode from the admin plane (ADR-008).
// The agent refreshes it on the next registration; the registry is the
// source of truth for display until live enforcement lands (M4).
func (s *Store) SetDeviceMode(ctx context.Context, id, mode string) error {
	if mode != "managed" && mode != "assisted" {
		return fmt.Errorf("mode %q must be managed|assisted", mode)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE devices SET mode = ? WHERE id = ?`, mode, id)
	if err != nil {
		return fmt.Errorf("set device mode %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetDevicePreviews flips the per-device preview-thumbnails toggle.
func (s *Store) SetDevicePreviews(ctx context.Context, id string, on bool) error {
	v := 0
	if on {
		v = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE devices SET previews = ? WHERE id = ?`, v, id)
	if err != nil {
		return fmt.Errorf("set device previews %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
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
	// v2 (M3c): durable audit trail (ADR-008).
	`CREATE TABLE IF NOT EXISTS audit (
		id      INTEGER PRIMARY KEY AUTOINCREMENT,
		ts      INTEGER NOT NULL,
		actor   TEXT NOT NULL,
		action  TEXT NOT NULL,
		details TEXT NOT NULL DEFAULT ''
	)`,
	// v2 (M3c): key/value metadata (admin TOTP secret).
	`CREATE TABLE IF NOT EXISTS meta (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	// v3: Wake-on-LAN MAC advertised by the agent at registration.
	`ALTER TABLE devices ADD COLUMN wol_mac TEXT NOT NULL DEFAULT ''`,
	// v4: session audit (ADR-008 follow-up). One row per finished
	// agent-reported session; bytes_tx -1 = unknown (p2p media bypasses
	// the hub and is not counted agent-side).
	`CREATE TABLE IF NOT EXISTS sessions (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		device_id    TEXT NOT NULL,
		controller   TEXT NOT NULL,
		transport    TEXT NOT NULL DEFAULT '',
		started_at   INTEGER NOT NULL,
		ended_at     INTEGER NOT NULL,
		duration_ms  INTEGER NOT NULL,
		bytes_tx     INTEGER NOT NULL DEFAULT -1,
		input_events INTEGER NOT NULL DEFAULT 0,
		input_bad    INTEGER NOT NULL DEFAULT 0,
		actions      INTEGER NOT NULL DEFAULT 0,
		transfers    INTEGER NOT NULL DEFAULT 0,
		terms        INTEGER NOT NULL DEFAULT 0,
		audios       INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_device ON sessions(device_id, id)`,
	// v5: admin account (login + password + TOTP enrollment state).
	// One row (id = 1): created by the first-run web setup, confirmed
	// once the TOTP enrollment code verifies.
	`CREATE TABLE IF NOT EXISTS admin_user (
		id            INTEGER PRIMARY KEY CHECK (id = 1),
		username      TEXT NOT NULL,
		password_hash TEXT NOT NULL,
		totp_secret   TEXT NOT NULL,
		totp_on       INTEGER NOT NULL DEFAULT 0,
		created_at    INTEGER NOT NULL
	)`,
	// v6: per-device preview-thumbnails toggle (device list previews);
	// on by default, the admin can disable thumbnails per device.
	`ALTER TABLE devices ADD COLUMN previews INTEGER NOT NULL DEFAULT 1`,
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
	WoLMAC      string // 12 hex chars; "" until a wol-capable agent registers
	Previews    bool   // device-list preview thumbnails allowed (admin toggle)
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
		INSERT INTO devices (id, name, mode, platform, public_key, wol_mac, first_seen_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name         = excluded.name,
			mode         = excluded.mode,
			platform     = excluded.platform,
			wol_mac      = CASE WHEN excluded.wol_mac = '' THEN devices.wol_mac ELSE excluded.wol_mac END,
			last_seen_at = excluded.last_seen_at`,
		d.ID, d.Name, d.Mode, d.Platform, d.PublicKey, d.WoLMAC, now, now)
	if err != nil {
		return fmt.Errorf("upsert device %s: %w", d.ID, err)
	}
	return nil
}

const deviceColumns = `id, name, mode, platform, public_key, wol_mac, previews, first_seen_at, last_seen_at`

// UpsertHost records a host registration from the signaling hub: identity
// fields and mode refresh, first_seen stays untouched. wolMAC is the
// agent's primary interface MAC for Wake-on-LAN ("" keeps the stored one —
// pre-WoL agents must not erase it).
func (s *Store) UpsertHost(ctx context.Context, id, name, platform, mode, wolMAC string) error {
	return s.UpsertDevice(ctx, Device{ID: id, Name: name, Platform: platform, Mode: mode, WoLMAC: wolMAC})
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
	var first, last, previews int64
	if err := row.Scan(&d.ID, &d.Name, &mode, &d.Platform, &d.PublicKey, &d.WoLMAC, &previews, &first, &last); err != nil {
		return Device{}, err
	}
	d.Mode = mode
	d.Previews = previews != 0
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

// DeleteDevice removes the device registration entirely: the row, its key,
// and the trust that came with it. A device that connects afterwards goes
// through first-use (TOFU) registration again. ErrNotFound when unknown.
func (s *Store) DeleteDevice(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM devices WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete device %s: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return ErrNotFound
	}
	return nil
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

// SessionRecord is one finished session (agent-reported, session audit).
// Row identity is the autoincrement id; (device, started_at) is not
// unique — two sessions cannot overlap, but restarted agents may report
// coarse timestamps.
type SessionRecord struct {
	ID          int64
	DeviceID    string
	Controller  string
	Transport   string // "" / "p2p" / "relay"
	StartedAt   int64  // unix seconds
	EndedAt     int64  // unix seconds
	DurationMS  int64
	BytesTX     int64 // -1 = unknown (p2p media is not counted)
	InputEvents int64
	InputBad    int64
	Actions     int64
	Transfers   int64
	Terms       int64
	Audios      int64
}

// InsertSession persists one session report.
func (s *Store) InsertSession(ctx context.Context, r SessionRecord) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions (device_id, controller, transport, started_at, ended_at,
			duration_ms, bytes_tx, input_events, input_bad, actions, transfers, terms, audios)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.DeviceID, r.Controller, r.Transport, r.StartedAt, r.EndedAt,
		r.DurationMS, r.BytesTX, r.InputEvents, r.InputBad, r.Actions,
		r.Transfers, r.Terms, r.Audios)
	if err != nil {
		return fmt.Errorf("insert session: %w", err)
	}
	return nil
}

// ListSessions returns up to limit newest sessions, optionally filtered
// to one device ("": all).
func (s *Store) ListSessions(ctx context.Context, limit int, device string) ([]SessionRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	q := `SELECT id, device_id, controller, transport, started_at, ended_at,
		duration_ms, bytes_tx, input_events, input_bad, actions, transfers, terms, audios
		FROM sessions`
	args := []any{}
	if device != "" {
		q += ` WHERE device_id = ?`
		args = append(args, device)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []SessionRecord
	for rows.Next() {
		var r SessionRecord
		if err := rows.Scan(&r.ID, &r.DeviceID, &r.Controller, &r.Transport,
			&r.StartedAt, &r.EndedAt, &r.DurationMS, &r.BytesTX,
			&r.InputEvents, &r.InputBad, &r.Actions, &r.Transfers, &r.Terms, &r.Audios); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
