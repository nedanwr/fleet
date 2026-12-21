package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/keys"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Application Support", "plane.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func newNode(id, tsID string) Node {
	k, _ := keys.Generate()
	return Node{ID: id, PublicKey: keys.Public(k), TailscaleID: tsID, Hostname: id,
		Profile: json.RawMessage(`{"os":"linux"}`)}
}

func TestPairing(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t)
	now := time.Now()

	if err := s.AddToken(ctx, []byte("t1"), now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.AddToken(ctx, []byte("old"), now.Add(-time.Hour), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.AddToken(ctx, []byte("t2"), now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	if err := s.PairNode(ctx, []byte("old"), newNode("a", "ts-a"), now); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("expired token: got %v", err)
	}
	if err := s.PairNode(ctx, []byte("nope"), newNode("a", "ts-a"), now); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("unknown token: got %v", err)
	}
	if err := s.PairNode(ctx, []byte("t1"), newNode("a", "ts-a"), now); err != nil {
		t.Fatal(err)
	}
	if err := s.PairNode(ctx, []byte("t1"), newNode("b", "ts-b"), now); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("reused token: got %v", err)
	}
	// A paired device can't be allowed on the dashboard.
	if err := s.AllowDashboard(ctx, DashboardDevice{TailscaleID: "ts-a", Login: "u", AllowedAt: now}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("allowing a node on the dashboard: %v", err)
	}
	if err := s.PairNode(ctx, []byte("t2"), newNode("c", "ts-a"), now); !errors.Is(err, ErrDeviceTaken) {
		t.Fatalf("same device: got %v", err)
	}
	// A failed pairing must not burn the token.
	if err := s.PairNode(ctx, []byte("t2"), newNode("c", "ts-c"), now); err != nil {
		t.Fatalf("token burnt by failed pairing: %v", err)
	}

	n, err := s.Node(ctx, "a")
	if err != nil || n.TailscaleID != "ts-a" || string(n.Profile) != `{"os":"linux"}` {
		t.Fatalf("Node: %+v %v", n, err)
	}
	all, err := s.Nodes(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("Nodes: %d %v", len(all), err)
	}
}

func TestRotateDeleteReopen(t *testing.T) {
	ctx := context.Background()
	s, path := open(t)
	now := time.Now()
	s.AddToken(ctx, []byte("t"), now, now.Add(time.Minute))
	n := newNode("a", "ts-a")
	if err := s.PairNode(ctx, []byte("t"), n, now); err != nil {
		t.Fatal(err)
	}

	k2, _ := keys.Generate()
	if err := s.RotateKey(ctx, "a", n.PublicKey, keys.Public(k2), now); err != nil {
		t.Fatal(err)
	}
	if err := s.RotateKey(ctx, "a", n.PublicKey, keys.Public(k2), now); !errors.Is(err, ErrKeyChanged) {
		t.Fatalf("stale rotate: got %v", err)
	}
	if err := s.SetProfile(ctx, "a", "box", json.RawMessage(`{"os":"darwin"}`), now); err != nil {
		t.Fatal(err)
	}
	if err := s.Touch(ctx, "a", now); err != nil {
		t.Fatal(err)
	}

	// Survives a restart.
	s.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Node(ctx, "a")
	if err != nil || !got.PublicKey.Equal(keys.Public(k2)) || got.Hostname != "box" ||
		got.LastSeen.Unix() != now.Unix() || got.KeyRotatedAt.IsZero() {
		t.Fatalf("after reopen: %+v %v", got, err)
	}

	if err := s.DeleteNode(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Node(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted node: got %v", err)
	}
	if err := s.DeleteNode(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double delete: got %v", err)
	}
	var c int
	s.db.QueryRow(`SELECT COUNT(*) FROM profiles`).Scan(&c)
	if c != 0 {
		t.Fatal("profile not deleted with node")
	}
}

func TestNotesTagsOutputsAudit(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t)
	now := time.Now()
	s.AddToken(ctx, []byte("t"), now, now.Add(time.Minute))
	if err := s.PairNode(ctx, []byte("t"), newNode("n1", "ts1"), now); err != nil {
		t.Fatal(err)
	}
	if err := s.SetNote(ctx, "n1", "never touch /data"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTags(ctx, "n1", []string{"prod", "web"}); err != nil {
		t.Fatal(err)
	}
	n, _ := s.Node(ctx, "n1")
	if n.Note != "never touch /data" || len(n.Tags) != 2 || n.Tags[1] != "web" {
		t.Fatalf("node %+v", n)
	}
	for i, err := range []error{s.SetNote(ctx, "nope", "x"), s.SetTags(ctx, "nope", nil),
		s.DeleteSecret(ctx, "nope"), s.DeleteMCPToken(ctx, "nope")} {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing row %d: %v", i, err)
		}
	}

	if err := s.PutOutput(ctx, "o-1", "n1", []byte("full"), now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.PutOutput(ctx, "o-old", "n1", []byte("old"), now.Add(-2*time.Hour), now.Add(-time.Hour))
	if o, err := s.Output(ctx, "o-1", now); err != nil || string(o.Data) != "full" {
		t.Fatalf("output: %v %q", err, o.Data)
	}
	if _, err := s.Output(ctx, "o-old", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired output: %v", err)
	}
	if c, err := s.PruneOutputs(ctx, now); err != nil || c != 1 {
		t.Fatalf("prune: %d %v", c, err)
	}

	code := 2
	for i, e := range []AuditEntry{
		{At: now, Via: "local", Tool: "fleet.exec", NodeID: "n1", Command: "make", ExitCode: &code, Elevated: true},
		{At: now, Via: "local", Tool: "fleet.machines"},
	} {
		if err := s.AddAudit(ctx, e); err != nil {
			t.Fatalf("entry %d: %v", i, err)
		}
	}
	all, _ := s.Audit(ctx, AuditQuery{})
	if len(all) != 2 || all[0].Tool != "fleet.machines" || all[1].ExitCode == nil || *all[1].ExitCode != 2 || !all[1].Elevated {
		t.Fatalf("audit %+v", all)
	}
	if mine, _ := s.Audit(ctx, AuditQuery{NodeID: "n1"}); len(mine) != 1 {
		t.Fatalf("filtered audit %+v", mine)
	}
	if older, _ := s.Audit(ctx, AuditQuery{Before: all[0].ID}); len(older) != 1 || older[0].ID != all[1].ID {
		t.Fatalf("paged audit %+v", older)
	}

	if err := s.AddMCPToken(ctx, "t-1", "codex", []byte("h"), now); err != nil {
		t.Fatal(err)
	}
	if tok, err := s.MCPTokenByHash(ctx, []byte("h"), now); err != nil || tok.Name != "codex" {
		t.Fatalf("token: %+v %v", tok, err)
	}
	if list, _ := s.MCPTokens(ctx); len(list) != 1 || list[0].LastUsed.IsZero() {
		t.Fatalf("tokens %+v", list)
	}
	if err := s.DeleteMCPToken(ctx, "t-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MCPTokenByHash(ctx, []byte("h"), now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted token: %v", err)
	}
}
