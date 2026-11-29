package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// SetNote replaces a node's FLEET.md.
func (s *Store) SetNote(ctx context.Context, id, note string) error {
	return s.updateNode(ctx, `UPDATE nodes SET note = ? WHERE id = ?`, note, id)
}

// SetTags replaces a node's tags. Tags must not contain commas.
func (s *Store) SetTags(ctx context.Context, id string, tags []string) error {
	return s.updateNode(ctx, `UPDATE nodes SET tags = ? WHERE id = ?`, strings.Join(tags, ","), id)
}

func (s *Store) updateNode(ctx context.Context, q string, args ...any) error {
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if c, _ := res.RowsAffected(); c == 0 {
		return ErrNotFound
	}
	return nil
}

// PutOutput stores the full output of a trimmed result until expires.
func (s *Store) PutOutput(ctx context.Context, id, nodeID string, data []byte, now, expires time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO outputs (id, node_id, created_at, expires_at, data) VALUES (?, ?, ?, ?, ?)`,
		id, nodeID, now.Unix(), expires.Unix(), data)
	return err
}

// Output is stored command output.
type Output struct {
	ID      string
	NodeID  string
	Created time.Time
	Expires time.Time
	Data    []byte
}

// Output returns a stored output that has not expired by now.
func (s *Store) Output(ctx context.Context, id string, now time.Time) (Output, error) {
	var (
		o                Output
		created, expires int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, node_id, created_at, expires_at, data FROM outputs WHERE id = ? AND expires_at > ?`,
		id, now.Unix()).Scan(&o.ID, &o.NodeID, &created, &expires, &o.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return o, ErrNotFound
	}
	o.Created, o.Expires = time.Unix(created, 0), time.Unix(expires, 0)
	return o, err
}

// PruneOutputs deletes outputs that expired by now.
func (s *Store) PruneOutputs(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM outputs WHERE expires_at <= ?`, now.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// AuditEntry is one tool call in the audit log.
type AuditEntry struct {
	ID       int64     `json:"id"`
	At       time.Time `json:"at"`
	Via      string    `json:"via"` // how the agent connected: "local" or "token:<name>"
	Tool     string    `json:"tool"`
	NodeID   string    `json:"node_id,omitempty"`
	Hostname string    `json:"hostname,omitempty"`
	Identity string    `json:"identity,omitempty"` // the user the node ran it as
	Elevated bool      `json:"elevated,omitempty"`
	Command  string    `json:"command,omitempty"`
	ExitCode *int      `json:"exit_code,omitempty"`
	Duration int64     `json:"duration_ms"`
	Error    string    `json:"error,omitempty"`
}

// AddAudit appends to the audit log.
func (s *Store) AddAudit(ctx context.Context, e AuditEntry) error {
	var exit sql.NullInt64
	if e.ExitCode != nil {
		exit = sql.NullInt64{Int64: int64(*e.ExitCode), Valid: true}
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO audit (at, via, tool, node_id, hostname, identity, elevated, command, exit_code, duration_ms, error)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.At.UnixMilli(), e.Via, e.Tool, e.NodeID, e.Hostname, e.Identity, e.Elevated, e.Command, exit, e.Duration, e.Error)
	return err
}

// AuditQuery filters the audit log.
type AuditQuery struct {
	NodeID string
	Before int64 // entries with smaller IDs only; 0 for the newest
	Limit  int   // default 100
}

// Audit returns audit entries, newest first.
func (s *Store) Audit(ctx context.Context, q AuditQuery) ([]AuditEntry, error) {
	if q.Limit <= 0 {
		q.Limit = 100
	}
	where, args := []string{"1=1"}, []any{}
	if q.NodeID != "" {
		where, args = append(where, "node_id = ?"), append(args, q.NodeID)
	}
	if q.Before > 0 {
		where, args = append(where, "id < ?"), append(args, q.Before)
	}
	args = append(args, q.Limit)
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, at, via, tool, node_id, hostname, identity, elevated, command, exit_code, duration_ms, error
		 FROM audit WHERE `+strings.Join(where, " AND ")+` ORDER BY id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var (
			e    AuditEntry
			at   int64
			exit sql.NullInt64
		)
		if err := rows.Scan(&e.ID, &at, &e.Via, &e.Tool, &e.NodeID, &e.Hostname, &e.Identity, &e.Elevated,
			&e.Command, &exit, &e.Duration, &e.Error); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at)
		if exit.Valid {
			c := int(exit.Int64)
			e.ExitCode = &c
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// MCPToken is a bearer token for the HTTP MCP endpoint. Only its hash is
// stored.
type MCPToken struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"last_used,omitzero"`
}

// AddMCPToken stores a new token's hash.
func (s *Store) AddMCPToken(ctx context.Context, id, name string, hash []byte, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO mcp_tokens (id, name, hash, created_at) VALUES (?, ?, ?, ?)`,
		id, name, hash, now.Unix())
	return err
}

// MCPTokenByHash finds a token by hash and records its use at now.
func (s *Store) MCPTokenByHash(ctx context.Context, hash []byte, now time.Time) (MCPToken, error) {
	var (
		t       MCPToken
		created int64
	)
	err := s.db.QueryRowContext(ctx, `SELECT id, name, created_at FROM mcp_tokens WHERE hash = ?`, hash).
		Scan(&t.ID, &t.Name, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	} else if err != nil {
		return t, err
	}
	t.Created, t.LastUsed = time.Unix(created, 0), now
	_, err = s.db.ExecContext(ctx, `UPDATE mcp_tokens SET last_used = ? WHERE id = ?`, now.Unix(), t.ID)
	return t, err
}

// MCPTokens lists tokens.
func (s *Store) MCPTokens(ctx context.Context) ([]MCPToken, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, created_at, last_used FROM mcp_tokens ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MCPToken{}
	for rows.Next() {
		var (
			t        MCPToken
			created  int64
			lastUsed sql.NullInt64
		)
		if err := rows.Scan(&t.ID, &t.Name, &created, &lastUsed); err != nil {
			return nil, err
		}
		t.Created = time.Unix(created, 0)
		if lastUsed.Valid {
			t.LastUsed = time.Unix(lastUsed.Int64, 0)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteMCPToken revokes a token.
func (s *Store) DeleteMCPToken(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM mcp_tokens WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if c, _ := res.RowsAffected(); c == 0 {
		return ErrNotFound
	}
	return nil
}
