package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Secret is a vault entry. The value is sealed by the plane before it is
// stored; the store never sees it in the clear.
type Secret struct {
	Name    string    `json:"name"`
	Nonce   []byte    `json:"-"`
	Sealed  []byte    `json:"-"`
	Scope   []string  `json:"scope"` // node IDs, "tag:<tag>", or "*" for every node
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
}

// PutSecret creates or replaces a secret.
func (s *Store) PutSecret(ctx context.Context, sec Secret, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO secrets (name, nonce, value, scope, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (name) DO UPDATE SET nonce = excluded.nonce, value = excluded.value,
		 scope = excluded.scope, updated_at = excluded.updated_at`,
		sec.Name, sec.Nonce, sec.Sealed, strings.Join(sec.Scope, ","), now.Unix(), now.Unix())
	return err
}

// Secret returns one secret.
func (s *Store) Secret(ctx context.Context, name string) (Secret, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT name, nonce, value, scope, created_at, updated_at FROM secrets WHERE name = ?`, name)
	sec, err := scanSecret(row)
	if errors.Is(err, sql.ErrNoRows) {
		return sec, ErrNotFound
	}
	return sec, err
}

// Secrets lists the named secrets, or every secret if none are named, sealed,
// by name.
func (s *Store) Secrets(ctx context.Context, names ...string) ([]Secret, error) {
	q, args := `SELECT name, nonce, value, scope, created_at, updated_at FROM secrets`, make([]any, len(names))
	if len(names) > 0 {
		q += ` WHERE name IN (?` + strings.Repeat(", ?", len(names)-1) + `)`
		for i, n := range names {
			args[i] = n
		}
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Secret
	for rows.Next() {
		sec, err := scanSecret(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sec)
	}
	return out, rows.Err()
}

// DeleteSecret removes a secret.
func (s *Store) DeleteSecret(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM secrets WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if c, _ := res.RowsAffected(); c == 0 {
		return ErrNotFound
	}
	return nil
}

func scanSecret(row interface{ Scan(...any) error }) (Secret, error) {
	var (
		sec              Secret
		scope            string
		created, updated int64
	)
	if err := row.Scan(&sec.Name, &sec.Nonce, &sec.Sealed, &scope, &created, &updated); err != nil {
		return sec, err
	}
	if scope != "" {
		sec.Scope = strings.Split(scope, ",")
	}
	sec.Created, sec.Updated = time.Unix(created, 0), time.Unix(updated, 0)
	return sec, nil
}
