package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// seeds[i] inserts representative rows into the schema as of migration i+1.
var seeds = []string{
	`INSERT INTO join_tokens VALUES (x'74', 100, 200, 150, 'n1');
	INSERT INTO nodes (id, public_key, tailscale_id, hostname, paired_at) VALUES ('n1', x'01', 'ts1', 'box', 100);
	INSERT INTO profiles VALUES ('n1', '{"os":"linux"}', 100);`,
	`UPDATE nodes SET tags = 'prod,web', note = 'careful';
	INSERT INTO outputs VALUES ('o1', 'n1', 100, 9999999999, x'6f7574');
	INSERT INTO audit (at, via, tool, node_id, command) VALUES (100, 'local', 'fleet.exec', 'n1', 'make');
	INSERT INTO mcp_tokens (id, name, hash, created_at) VALUES ('m1', 'codex', x'68', 100);`,
	`INSERT INTO secrets VALUES ('S', x'6e', x'76', '*', 100, 100);`,
	`INSERT INTO dashboard_devices VALUES ('ts9', 'me', 'phone', 100);`,
}

// rawDB opens path without migrating.
func rawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func userVersion(t *testing.T, db *sql.DB) int {
	t.Helper()
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestUpgradeKeepsRows(t *testing.T) {
	if len(seeds) < len(migrations)-1 {
		t.Fatalf("add seed rows for migration %d so its upgrade is tested", len(seeds)+1)
	}
	ctx := context.Background()
	for k := 1; k < len(migrations); k++ {
		t.Run(fmt.Sprintf("v%d", k), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "plane.db")
			db := rawDB(t, path)
			for i := range k {
				if _, err := db.Exec(migrations[i] + seeds[i]); err != nil {
					t.Fatalf("v%d: %v", i+1, err)
				}
			}
			if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, k)); err != nil {
				t.Fatal(err)
			}
			db.Close()

			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if v := userVersion(t, s.db); v != len(migrations) {
				t.Fatalf("user_version %d, want %d", v, len(migrations))
			}
			n, err := s.Node(ctx, "n1")
			if err != nil || n.Hostname != "box" || string(n.Profile) != `{"os":"linux"}` || n.PairedAt.Unix() != 100 {
				t.Fatalf("node %+v %v", n, err)
			}
			if by, err := s.TokenUsedBy(ctx, []byte("t")); err != nil || by != "n1" {
				t.Fatalf("token used by %q %v", by, err)
			}
			if k >= 2 {
				if strings.Join(n.Tags, ",") != "prod,web" || n.Note != "careful" {
					t.Fatalf("tags/note %+v", n)
				}
				if o, err := s.Output(ctx, "o1", time.Unix(100, 0)); err != nil || string(o.Data) != "out" {
					t.Fatalf("output %q %v", o.Data, err)
				}
				if a, err := s.Audit(ctx, AuditQuery{NodeID: "n1"}); err != nil || len(a) != 1 || a[0].Command != "make" {
					t.Fatalf("audit %+v %v", a, err)
				}
				if tok, err := s.MCPTokenByHash(ctx, []byte("h"), time.Now()); err != nil || tok.ID != "m1" {
					t.Fatalf("mcp token %+v %v", tok, err)
				}
			}
			// The newest schema is usable.
			if err := s.PutSecret(ctx, Secret{Name: "k", Nonce: []byte("n"), Sealed: []byte("v")}, time.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNewerSchemaRejected(t *testing.T) {
	ctx := context.Background()
	s, path := open(t)
	if err := s.PutSecret(ctx, Secret{Name: "k", Nonce: []byte("n"), Sealed: []byte("v")}, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	db := rawDB(t, path)
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, len(migrations)+1)); err != nil {
		t.Fatal(err)
	}

	if s, err := Open(path); err == nil || !strings.Contains(err.Error(), "newer than this build") {
		if s != nil {
			s.Close()
		}
		t.Fatalf("Open: %v", err)
	}
	var names string
	if err := db.QueryRow(`SELECT group_concat(name || nonce || value) FROM secrets`).Scan(&names); err != nil || names != "knv" {
		t.Fatalf("secrets %q %v", names, err)
	}
	if v := userVersion(t, db); v != len(migrations)+1 {
		t.Fatalf("user_version %d, want %d", v, len(migrations)+1)
	}
}
