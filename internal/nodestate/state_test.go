package nodestate

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/keys"
)

func paired(t *testing.T) (State, *Config) {
	t.Helper()
	s := State{Dir: filepath.Join(t.TempDir(), "state")}
	pk, _ := keys.Generate()
	cfg := &Config{NodeID: "n1", PlaneID: "p1", PlaneURL: "https://plane.test", PlanePublicKey: keys.Public(pk)}
	if err := s.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	return s, cfg
}

func TestConfigRoundTrip(t *testing.T) {
	s, cfg := paired(t)
	got, err := s.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, cfg) {
		t.Fatalf("got %+v, want %+v", got, cfg)
	}
	if runtime.GOOS != "windows" {
		perms := func(when string) {
			for p, want := range map[string]os.FileMode{s.Dir: 0o700, s.ConfigPath(): 0o600} {
				fi, err := os.Stat(p)
				if err != nil {
					t.Fatal(err)
				}
				if fi.Mode().Perm() != want {
					t.Errorf("%s: %s is %04o, want %04o", when, p, fi.Mode().Perm(), want)
				}
			}
		}
		perms("after SaveConfig")
		// Secure tightens a directory that already exists too loosely.
		if err := os.Chmod(s.Dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := s.Secure(); err != nil {
			t.Fatal(err)
		}
		perms("after Secure")
	}

	if err := s.Unpair(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadConfig(); !errors.Is(err, ErrNotPaired) {
		t.Fatalf("after Unpair: got %v, want ErrNotPaired", err)
	}
	if err := s.Unpair(); err != nil {
		t.Fatalf("second Unpair: %v", err)
	}
}

func TestLoadConfigRejectsIncompleteRecord(t *testing.T) {
	s, cfg := paired(t)
	cfg.PlanePublicKey = cfg.PlanePublicKey[:5]
	if err := s.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadConfig(); err == nil || errors.Is(err, ErrNotPaired) {
		t.Fatalf("got %v, want an incomplete-record error", err)
	}
}

// TestInterruptedRotation recreates each state that a crash during
// node.Client.RotateKey can leave behind: keys.Save writes node.key.new via a
// temp file and rename, and promotion renames it over node.key.
func TestInterruptedRotation(t *testing.T) {
	oldKey, _ := keys.Generate()
	newKey, _ := keys.Generate()
	cases := []struct {
		name       string
		setup      func(t *testing.T, s State)
		pending    bool               // HasPendingKey before promotion
		current    ed25519.PrivateKey // key SignProof(pending=false) must use
		afterwards ed25519.PrivateKey // current key once any pending key is promoted
	}{{
		name: "crash while writing pending key",
		setup: func(t *testing.T, s State) {
			// A torn temp file from WriteFileAtomic, never renamed.
			if err := os.WriteFile(filepath.Join(s.Dir, ".node.key.new.tmp123"), []byte("-----BEGIN PRIV"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		current: oldKey, afterwards: oldKey,
	}, {
		name:    "crash before promotion",
		setup:   func(t *testing.T, s State) { save(t, s.PendingKeyPath(), newKey) },
		pending: true, current: oldKey, afterwards: newKey,
	}, {
		name: "crash after promotion",
		setup: func(t *testing.T, s State) {
			save(t, s.PendingKeyPath(), newKey)
			if err := s.PromotePendingKey(); err != nil {
				t.Fatal(err)
			}
		},
		current: newKey, afterwards: newKey,
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, cfg := paired(t)
			save(t, s.KeyPath(), oldKey)
			tc.setup(t, s)
			k := LocalKeys{State: s}
			ctx := context.Background()

			has, err := k.HasPendingKey(ctx)
			if err != nil || has != tc.pending {
				t.Fatalf("HasPendingKey = %v, %v; want %v", has, err, tc.pending)
			}
			checkProof(t, k, cfg, false, tc.current)
			if tc.pending {
				checkProof(t, k, cfg, true, newKey)
				if err := k.PromotePendingKey(ctx); err != nil {
					t.Fatal(err)
				}
			} else if _, err := k.SignProof(ctx, nonce(), time.Now().Unix(), true); !errors.Is(err, ErrNoPendingKey) {
				t.Fatalf("pending SignProof: got %v, want ErrNoPendingKey", err)
			}
			if has, err := k.HasPendingKey(ctx); err != nil || has {
				t.Fatalf("after recovery HasPendingKey = %v, %v", has, err)
			}
			checkProof(t, k, cfg, false, tc.afterwards)
		})
	}
}

func TestSignProofRefusesStaleChallenge(t *testing.T) {
	s, cfg := paired(t)
	key, _ := keys.Generate()
	save(t, s.KeyPath(), key)
	stale := time.Now().Add(-2 * gateway.ClockSkew).Unix()
	if _, err := s.SignProof(cfg, nonce(), stale, false); err == nil {
		t.Fatal("signed a stale timestamp")
	}
	if _, err := s.SignProof(cfg, nonce()[1:], time.Now().Unix(), false); err == nil {
		t.Fatal("signed a short nonce")
	}
}

func checkProof(t *testing.T, k LocalKeys, cfg *Config, pending bool, want ed25519.PrivateKey) {
	t.Helper()
	n, ts := nonce(), time.Now().Unix()
	sig, err := k.SignProof(context.Background(), n, ts, pending)
	if err != nil {
		t.Fatalf("SignProof(pending=%v): %v", pending, err)
	}
	if !ed25519.Verify(keys.Public(want), gateway.NodeProofPayload(n, cfg.NodeID, cfg.PlaneID, ts), sig) {
		t.Fatalf("SignProof(pending=%v) signed with the wrong key", pending)
	}
}

func nonce() []byte { return bytes.Repeat([]byte{7}, gateway.NonceSize) }

func save(t *testing.T, path string, key ed25519.PrivateKey) {
	t.Helper()
	if err := keys.Save(path, key); err != nil {
		t.Fatal(err)
	}
}
