package plane

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/release/fetch"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/version"
)

func newTestPlane(t *testing.T, cfg Config) (*Plane, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "plane.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg.Store = st
	cfg.Key, _ = keys.Generate()
	p := New(cfg)
	t.Cleanup(p.Close)
	return p, st
}

func TestCheckPlaneUpdate(t *testing.T) {
	defer func(f func(context.Context, string) (string, error), v, k string) {
		latestRelease, version.Version, release.PublicKey = f, v, k
	}(latestRelease, version.Version, release.PublicKey)
	calls := 0
	latest, latestErr := "v0.2.0", error(nil)
	latestRelease = func(context.Context, string) (string, error) { calls++; return latest, latestErr }
	now := time.Now()
	p, _ := newTestPlane(t, Config{Now: func() time.Time { return now }})

	version.Version = "v0.1.0"
	st := p.CheckPlaneUpdate(context.Background(), false)
	if !st.Available || st.Latest != "v0.2.0" || st.CanUpdate || !strings.Contains(st.Reason, "binary") {
		t.Errorf("status = %+v", st)
	}
	// Cached until refreshed or stale.
	latest = "v0.3.0"
	if st = p.CheckPlaneUpdate(context.Background(), false); st.Latest != "v0.2.0" || calls != 1 {
		t.Errorf("not cached: %+v after %d calls", st, calls)
	}
	if st = p.CheckPlaneUpdate(context.Background(), true); st.Latest != "v0.3.0" || calls != 2 {
		t.Errorf("refresh: %+v after %d calls", st, calls)
	}
	now = now.Add(latestTTL + time.Minute)
	latestErr = errors.New("offline")
	if st = p.CheckPlaneUpdate(context.Background(), false); st.Error != "offline" || calls != 3 {
		t.Errorf("stale: %+v after %d calls", st, calls)
	}
	latestErr = nil

	// A canceled request keeps the last check.
	ctx, cancel := context.WithCancel(context.Background())
	latestRelease = func(context.Context, string) (string, error) { calls++; cancel(); return "", context.Canceled }
	p.CheckPlaneUpdate(ctx, true)
	latestRelease = func(context.Context, string) (string, error) { calls++; return latest, latestErr }
	if st = p.CheckPlaneUpdate(context.Background(), false); st.Error != "offline" || calls != 4 {
		t.Errorf("canceled check cached: %+v after %d calls", st, calls)
	}

	version.Version = "v0.3.0"
	if st = p.CheckPlaneUpdate(context.Background(), true); st.Available {
		t.Errorf("newest reported as an update: %+v", st)
	}

	// Why the dashboard cannot update it, when it cannot.
	p.exe = "/opt/fleet-plane"
	release.PublicKey = ""
	if ok, why := p.canUpdate(); ok || !strings.Contains(why, "development build") {
		t.Errorf("no release key: %v %q", ok, why)
	}
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	release.PublicKey = base64.StdEncoding.EncodeToString(pub)
	if ok, why := p.canUpdate(); ok || !strings.Contains(why, "restart") {
		t.Errorf("no restart: %v %q", ok, why)
	}
	p.restart = func() {}
	if ok, why := p.canUpdate(); !ok {
		t.Errorf("can update: %q", why)
	}

	// No restart while an update is installing.
	p.self.installing = true
	if err := p.RestartPlane(); err == nil || !strings.Contains(err.Error(), "updating") {
		t.Errorf("restart during an update: %v", err)
	}
	p.self.installing = false

	// No update once a restart is pending.
	if err := p.RestartPlane(); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if _, err := p.UpdatePlane(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "restarting") {
		t.Errorf("update during a restart: %v", err)
	}
	p.self.restarting = false
}

func TestUpdatePlaneFromDashboard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake binaries are shell scripts")
	}
	defer func(v, k, b string) { version.Version, release.PublicKey, fetch.DownloadBase = v, k, b }(
		version.Version, release.PublicKey, fetch.DownloadBase)
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	release.PublicKey = base64.StdEncoding.EncodeToString(pub)
	version.Version = "v0.1.0"

	fake := func(cmd, v string) string { return "#!/bin/sh\necho '" + cmd + " " + v + "'\n" }
	rel := filepath.Join(t.TempDir(), "v0.2.0")
	files := map[string]string{}
	for _, cmd := range []string{"fleet-plane", "fleet-node"} {
		files[release.AssetName(cmd, runtime.GOOS, runtime.GOARCH)] = fake(cmd, "v0.2.0")
	}
	SignRelease(t, rel, "v0.2.0", key, nil, files)
	srv := httptest.NewServer(http.FileServer(http.Dir(filepath.Dir(rel))))
	defer srv.Close()
	fetch.DownloadBase = srv.URL + "/"

	bin := t.TempDir()
	exe := filepath.Join(bin, "fleet-plane")
	os.WriteFile(exe, []byte(fake("fleet-plane", "v0.1.0")), 0o755)
	os.WriteFile(filepath.Join(bin, "fleet-node"), []byte(fake("fleet-node", "v0.1.0")), 0o755)
	var restarted atomic.Int32
	p, st := newTestPlane(t, Config{Executable: exe, Restart: func() { restarted.Add(1) }})
	api := httptest.NewServer(p.AdminHandler())
	defer api.Close()

	post := func(path, body string) (int, map[string]any) {
		res, err := http.Post(api.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	// Trailing data is refused, not read as a request for the latest.
	for _, body := range []string{`{}x`, `{"version":"v0.2.0"}{}`} {
		if code, _ := post("/admin/plane/update", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, code)
		}
	}
	// Never a downgrade from the dashboard.
	if code, out := post("/admin/plane/update", `{"version":"v0.0.1"}`); code != http.StatusForbidden ||
		!strings.Contains(out["error"].(string), "downgrade") {
		t.Errorf("downgrade: %d %v", code, out)
	}
	code, out := post("/admin/plane/update", `{"version":"v0.2.0"}`)
	if code != http.StatusOK || out["to"] != "v0.2.0" || out["restarting"] != true || out["node"] != filepath.Join(bin, "fleet-node") {
		t.Fatalf("update: %d %v", code, out)
	}
	for _, f := range []string{"fleet-plane", "fleet-node"} {
		if b, _ := os.ReadFile(filepath.Join(bin, f)); !strings.Contains(string(b), "v0.2.0") {
			t.Errorf("%s not updated: %q", f, b)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for restarted.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if restarted.Load() != 1 {
		t.Errorf("restarted %d times", restarted.Load())
	}
	entries, _ := st.Audit(context.Background(), store.AuditQuery{})
	if len(entries) == 0 || entries[0].Tool != "plane.update" || entries[0].Via != "dashboard" ||
		!strings.Contains(entries[0].Command, "v0.1.0 -> v0.2.0") {
		t.Errorf("audit: %+v", entries)
	}
	// 'fleet plane update' reports its own update.
	if code, _ := post("/admin/plane/update/audit", `{"update":"v0.2.0 -> v0.3.0","error":"boom","duration_ms":5}`); code != http.StatusNoContent {
		t.Errorf("cli audit: %d", code)
	}
	if e, _ := st.Audit(context.Background(), store.AuditQuery{}); e[0].Via != "cli" || e[0].Command != "update plane v0.2.0 -> v0.3.0" || e[0].Error != "boom" {
		t.Errorf("cli audit: %+v", e[0])
	}
	// Until it restarts, a second update is refused.
	if code, _ := post("/admin/plane/update", ""); code != http.StatusServiceUnavailable {
		t.Errorf("second update: %d", code)
	}
	if code, _ := post("/admin/plane/restart", ""); code != http.StatusAccepted {
		t.Errorf("restart: %d", code)
	}
}

func TestUpdatePlaneUnsupported(t *testing.T) {
	p, _ := newTestPlane(t, Config{})
	api := httptest.NewServer(p.AdminHandler())
	defer api.Close()
	for _, path := range []string{"/admin/plane/update", "/admin/plane/restart"} {
		res, err := http.Post(api.URL+path, "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotImplemented {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	if info := p.Info(); info.StartedAt.IsZero() {
		t.Error("no start time")
	}
}

// A binary replaced without a restart is what the update compares against,
// and the plane restarts on it rather than reinstalling it.
func TestUpdatePlaneAlreadyInstalled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake binaries are shell scripts")
	}
	defer func(v, k string) { version.Version, release.PublicKey = v, k }(version.Version, release.PublicKey)
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	release.PublicKey = base64.StdEncoding.EncodeToString(pub)
	version.Version = "v0.1.0"
	exe := filepath.Join(t.TempDir(), "fleet-plane")
	os.WriteFile(exe, []byte("#!/bin/sh\necho 'fleet-plane v0.2.0'\n"), 0o755)
	p, _ := newTestPlane(t, Config{Executable: exe, Restart: func() {}})
	res, err := p.UpdatePlane(context.Background(), "v0.2.0")
	if err != nil || res.From != "v0.1.0" || res.To != "v0.2.0" || !res.Restarting || !res.StartedAt.Equal(p.Info().StartedAt) {
		t.Fatalf("update: %+v %v", res, err)
	}
	// Downgrades are judged against the installed binary too.
	p.self.updating = false
	if _, err := p.UpdatePlane(context.Background(), "v0.1.0"); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Errorf("downgrade: %v", err)
	}
}
