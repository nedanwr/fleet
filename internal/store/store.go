// Package store is the plane's SQLite database: join tokens, nodes, their
// keys, profiles and notes, stored command output, the audit log, MCP
// tokens, the encrypted secrets vault and node metrics. It uses a pure-Go
// SQLite driver so the plane stays a static binary.
package store

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Errors returned by Store methods.
var (
	ErrNotFound     = errors.New("store: not found")
	ErrTokenInvalid = errors.New("store: join token is invalid, expired or already used")
	ErrDeviceTaken  = errors.New("store: this Tailscale device is already paired")
	ErrKeyChanged   = errors.New("store: node key changed concurrently")
)

// Node is a paired machine.
type Node struct {
	ID           string
	PublicKey    ed25519.PublicKey
	TailscaleID  string // stable Tailscale node ID recorded at pairing
	Hostname     string
	PairedAt     time.Time
	KeyRotatedAt time.Time // zero if never rotated
	LastSeen     time.Time // zero if never connected
	Profile      json.RawMessage
	Tags         []string
	Note         string // the node's FLEET.md
}

// Store wraps the database.
type Store struct {
	db *sql.DB
}

// migrations are applied in order; PRAGMA user_version records progress.
var migrations = []string{
	`CREATE TABLE join_tokens (
		hash       BLOB PRIMARY KEY,
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		used_at    INTEGER,
		used_by    TEXT
	);
	CREATE TABLE nodes (
		id             TEXT PRIMARY KEY,
		public_key     BLOB NOT NULL,
		tailscale_id   TEXT NOT NULL UNIQUE,
		hostname       TEXT NOT NULL,
		paired_at      INTEGER NOT NULL,
		key_rotated_at INTEGER,
		last_seen      INTEGER
	);
	CREATE TABLE profiles (
		node_id    TEXT PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
		data       TEXT NOT NULL,
		updated_at INTEGER NOT NULL
	);`,
	`ALTER TABLE nodes ADD COLUMN tags TEXT NOT NULL DEFAULT '';
	ALTER TABLE nodes ADD COLUMN note TEXT NOT NULL DEFAULT '';
	CREATE TABLE outputs (
		id         TEXT PRIMARY KEY,
		node_id    TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		data       BLOB NOT NULL
	);
	CREATE INDEX outputs_expiry ON outputs (expires_at);
	CREATE TABLE audit (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		at          INTEGER NOT NULL,
		via         TEXT NOT NULL,
		tool        TEXT NOT NULL,
		node_id     TEXT NOT NULL DEFAULT '',
		hostname    TEXT NOT NULL DEFAULT '',
		identity    TEXT NOT NULL DEFAULT '',
		elevated    INTEGER NOT NULL DEFAULT 0,
		command     TEXT NOT NULL DEFAULT '',
		exit_code   INTEGER,
		duration_ms INTEGER NOT NULL DEFAULT 0,
		error       TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX audit_node ON audit (node_id, id);
	CREATE TABLE mcp_tokens (
		id         TEXT PRIMARY KEY,
		name       TEXT NOT NULL,
		hash       BLOB NOT NULL UNIQUE,
		created_at INTEGER NOT NULL,
		last_used  INTEGER
	);`,
	`CREATE TABLE secrets (
		name       TEXT PRIMARY KEY,
		nonce      BLOB NOT NULL,
		value      BLOB NOT NULL,
		scope      TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);`,
	`CREATE TABLE dashboard_devices (
		tailscale_id TEXT PRIMARY KEY,
		login        TEXT NOT NULL,
		name         TEXT NOT NULL,
		allowed_at   INTEGER NOT NULL
	);`,
	// One row per sample, or per 5-minute average past a day, which is
	// stamped with its step's start and has last_at, its last sample's time.
	// n is how many samples a row stands for, cpu_n and load1_n how many of
	// them had that value. data is the last sample as JSON, for the latest
	// sample and history's disks.
	`CREATE TABLE metrics (
		node_id   TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
		at        INTEGER NOT NULL,
		last_at   INTEGER,
		n         INTEGER NOT NULL DEFAULT 1,
		cpu       REAL,
		cpu_n     INTEGER NOT NULL,
		load1     REAL,
		load1_n   INTEGER NOT NULL,
		mem_used  INTEGER NOT NULL,
		swap_used INTEGER NOT NULL,
		net_in    REAL NOT NULL,
		net_out   REAL NOT NULL,
		data      TEXT NOT NULL
	);
	CREATE INDEX metrics_node ON metrics (node_id, at);`,
}

// Open opens or creates the database at path and applies migrations.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// One connection serialises writers and keeps pragmas per-connection
	// state consistent. Load is tiny, so this costs nothing.
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if v > len(migrations) {
		return fmt.Errorf("store: database schema v%d is newer than this build (v%d)", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// AddToken stores the hash of a new join token.
func (s *Store) AddToken(ctx context.Context, hash []byte, now, expires time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO join_tokens (hash, created_at, expires_at) VALUES (?, ?, ?)`,
		hash, now.Unix(), expires.Unix())
	return err
}

// PairNode consumes the join token with hash tokenHash and records n, in one
// transaction. profile is stored as the node's initial profile.
func (s *Store) PairNode(ctx context.Context, tokenHash []byte, n Node, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx,
		`UPDATE join_tokens SET used_at = ?, used_by = ?
		 WHERE hash = ? AND used_at IS NULL AND expires_at > ?`,
		now.Unix(), n.ID, tokenHash, now.Unix())
	if err != nil {
		return err
	}
	if c, _ := res.RowsAffected(); c != 1 {
		return ErrTokenInvalid
	}
	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM nodes WHERE tailscale_id = ?`, n.TailscaleID).Scan(&exists)
	if err == nil {
		return ErrDeviceTaken
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO nodes (id, public_key, tailscale_id, hostname, paired_at) VALUES (?, ?, ?, ?, ?)`,
		n.ID, []byte(n.PublicKey), n.TailscaleID, n.Hostname, now.Unix()); err != nil {
		return err
	}
	// A node may not open the dashboard, even once it is revoked, until it
	// is allowed again.
	if _, err := tx.ExecContext(ctx, `DELETE FROM dashboard_devices WHERE tailscale_id = ?`, n.TailscaleID); err != nil {
		return err
	}
	if len(n.Profile) > 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO profiles (node_id, data, updated_at) VALUES (?, ?, ?)`,
			n.ID, string(n.Profile), now.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const nodeColumns = `n.id, n.public_key, n.tailscale_id, n.hostname, n.paired_at,
	n.key_rotated_at, n.last_seen, p.data, n.tags, n.note`

const nodeFrom = ` FROM nodes n LEFT JOIN profiles p ON p.node_id = n.id`

func scanNode(row interface{ Scan(...any) error }) (Node, error) {
	var (
		n                 Node
		pub               []byte
		paired            int64
		rotated, lastSeen sql.NullInt64
		profile           sql.NullString
		tags              string
	)
	if err := row.Scan(&n.ID, &pub, &n.TailscaleID, &n.Hostname, &paired, &rotated, &lastSeen, &profile, &tags, &n.Note); err != nil {
		return Node{}, err
	}
	if tags != "" {
		n.Tags = strings.Split(tags, ",")
	}
	n.PublicKey = pub
	n.PairedAt = time.Unix(paired, 0)
	if rotated.Valid {
		n.KeyRotatedAt = time.Unix(rotated.Int64, 0)
	}
	if lastSeen.Valid {
		n.LastSeen = time.Unix(lastSeen.Int64, 0)
	}
	if profile.Valid {
		n.Profile = json.RawMessage(profile.String)
	}
	return n, nil
}

// Node returns the node with id.
func (s *Store) Node(ctx context.Context, id string) (Node, error) {
	n, err := scanNode(s.db.QueryRowContext(ctx, `SELECT `+nodeColumns+nodeFrom+` WHERE n.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Node{}, ErrNotFound
	}
	return n, err
}

// Nodes returns all nodes ordered by hostname.
func (s *Store) Nodes(ctx context.Context) ([]Node, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+nodeColumns+nodeFrom+` ORDER BY n.hostname, n.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// DeleteNode removes a node, its key, profile and metrics.
func (s *Store) DeleteNode(ctx context.Context, id string) error {
	return s.execOne(ctx, `DELETE FROM nodes WHERE id = ?`, id)
}

// RotateKey replaces a node's public key if it is still oldPub.
func (s *Store) RotateKey(ctx context.Context, id string, oldPub, newPub ed25519.PublicKey, now time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE nodes SET public_key = ?, key_rotated_at = ? WHERE id = ? AND public_key = ?`,
		[]byte(newPub), now.Unix(), id, []byte(oldPub))
	if err != nil {
		return err
	}
	if c, _ := res.RowsAffected(); c == 0 {
		if _, err := s.Node(ctx, id); err != nil {
			return err
		}
		return ErrKeyChanged
	}
	return nil
}

// Touch records that a node was seen at t.
func (s *Store) Touch(ctx context.Context, id string, t time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE nodes SET last_seen = ? WHERE id = ?`, t.Unix(), id)
	return err
}

// SetProfile stores a node's profile and keeps its hostname in sync.
func (s *Store) SetProfile(ctx context.Context, id, hostname string, data json.RawMessage, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if hostname != "" {
		res, err := tx.ExecContext(ctx, `UPDATE nodes SET hostname = ? WHERE id = ?`, hostname, id)
		if err != nil {
			return err
		}
		if c, _ := res.RowsAffected(); c == 0 {
			return ErrNotFound
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO profiles (node_id, data, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT (node_id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
		id, string(data), now.Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// PruneTokens deletes tokens that expired more than a day before now.
func (s *Store) PruneTokens(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM join_tokens WHERE expires_at < ?`, now.Add(-24*time.Hour).Unix())
	return err
}

// TokenUsedBy returns the ID of the node that paired with the join token
// whose hash is given.
func (s *Store) TokenUsedBy(ctx context.Context, hash []byte) (string, error) {
	var id sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT used_by FROM join_tokens WHERE hash = ?`, hash).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !id.Valid) {
		return "", ErrNotFound
	}
	return id.String, err
}

// DashboardDevice is a tailnet device allowed to open the dashboard.
type DashboardDevice struct {
	TailscaleID string    `json:"tailscale_id"` // stable node ID
	Login       string    `json:"login"`        // its user's login, or its tags, when allowed
	Name        string    `json:"name"`
	AllowedAt   time.Time `json:"allowed_at"`
}

// AllowDashboard records d, replacing any earlier record of the device.
func (s *Store) AllowDashboard(ctx context.Context, d DashboardDevice) error {
	// In one statement, so a pairing cannot slip in between check and insert.
	return s.execOne(ctx, `INSERT OR REPLACE INTO dashboard_devices (tailscale_id, login, name, allowed_at)
		SELECT ?1, ?2, ?3, ?4 WHERE NOT EXISTS (SELECT 1 FROM nodes WHERE tailscale_id = ?1)`,
		d.TailscaleID, d.Login, d.Name, d.AllowedAt.Unix())
}

// DisallowDashboard removes a device's record.
func (s *Store) DisallowDashboard(ctx context.Context, tailscaleID string) error {
	return s.execOne(ctx, `DELETE FROM dashboard_devices WHERE tailscale_id = ?`, tailscaleID)
}

// DashboardDevices lists the devices allowed to open the dashboard.
func (s *Store) DashboardDevices(ctx context.Context) ([]DashboardDevice, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tailscale_id, login, name, allowed_at FROM dashboard_devices ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DashboardDevice{}
	for rows.Next() {
		var (
			d  DashboardDevice
			at int64
		)
		if err := rows.Scan(&d.TailscaleID, &d.Login, &d.Name, &at); err != nil {
			return nil, err
		}
		d.AllowedAt = time.Unix(at, 0)
		out = append(out, d)
	}
	return out, rows.Err()
}

// DashboardAccess returns the login a device was allowed the dashboard
// with ("" if it was not) and whether it is paired as a node.
func (s *Store) DashboardAccess(ctx context.Context, tailscaleID string) (login string, node bool, err error) {
	var l sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT (SELECT login FROM dashboard_devices WHERE tailscale_id = ?1),
		EXISTS (SELECT 1 FROM nodes WHERE tailscale_id = ?1)`, tailscaleID).Scan(&l, &node)
	return l.String, node, err
}
