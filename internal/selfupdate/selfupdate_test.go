package selfupdate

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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/release/fetch"
)

// fakeBinary is a shell script that answers 'version' like cmd at version v.
func fakeBinary(cmd, v string) []byte {
	return []byte("#!/bin/sh\necho '" + cmd + " " + v + " (commit test)'\n")
}

// fakeRelease serves releases at their versions, signed by key, and points
// the fetch package at them.
type fakeRelease struct {
	dir string
	pub ed25519.PublicKey
	key ed25519.PrivateKey
}

// newFakeRelease lists the releases listed (published or not), with the
// assets they have when listed, and makes its key the built-in one.
func newFakeRelease(t *testing.T, listed ...string) *fakeRelease {
	t.Helper()
	r := &fakeRelease{dir: t.TempDir()}
	r.pub, r.key, _ = ed25519.GenerateKey(rand.Reader)
	setKey(t, r.pub)
	mux := http.NewServeMux()
	mux.Handle("/dl/", http.StripPrefix("/dl/", http.FileServer(http.Dir(r.dir))))
	mux.HandleFunc("/releases", func(w http.ResponseWriter, _ *http.Request) {
		type asset struct {
			Name string `json:"name"`
		}
		type rel struct {
			Tag    string  `json:"tag_name"`
			Assets []asset `json:"assets"`
		}
		var list []rel
		for _, v := range listed {
			r1 := rel{Tag: v}
			entries, _ := os.ReadDir(filepath.Join(r.dir, v))
			for _, e := range entries {
				r1.Assets = append(r1.Assets, asset{e.Name()})
			}
			list = append(list, r1)
		}
		json.NewEncoder(w).Encode(list)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	base, api := fetch.DownloadBase, fetch.ReleasesAPI
	t.Cleanup(func() { fetch.DownloadBase, fetch.ReleasesAPI = base, api })
	fetch.DownloadBase, fetch.ReleasesAPI = srv.URL+"/dl/", srv.URL+"/releases"
	return r
}

// publish writes release v with these binaries (by command) for this
// platform, and returns its directory.
func (r *fakeRelease) publish(t *testing.T, v string, bins map[string][]byte) string {
	t.Helper()
	dir := filepath.Join(r.dir, v)
	os.MkdirAll(dir, 0o755)
	var names []string
	for cmd, data := range bins {
		name := release.AssetName(cmd, runtime.GOOS, runtime.GOARCH)
		os.WriteFile(filepath.Join(dir, name), data, 0o755)
		names = append(names, name)
	}
	manifest, _, err := release.Build(dir, v, names, nil)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, release.ManifestName), manifest, 0o644)
	os.WriteFile(filepath.Join(dir, release.SigName), release.Sign(r.key, manifest), 0o644)
	return dir
}

func setKey(t *testing.T, pub ed25519.PublicKey) {
	t.Helper()
	old := release.PublicKey
	t.Cleanup(func() { release.PublicKey = old })
	release.PublicKey = ""
	if pub != nil {
		release.PublicKey = base64.StdEncoding.EncodeToString(pub)
	}
}

func skipOnWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake binaries are shell scripts")
	}
}

// installed is a plane binary at v in its own directory, as Target.
func installed(t *testing.T, v string) string {
	target := filepath.Join(t.TempDir(), "fleet-plane")
	os.WriteFile(target, fakeBinary(PlaneCmd, v), 0o755)
	return target
}

func read(t *testing.T, path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUpdateFromRelease(t *testing.T) {
	skipOnWindows(t)
	r := newFakeRelease(t, "v0.2.0")
	newPlane, newNode := fakeBinary(PlaneCmd, "v0.2.0"), fakeBinary(NodeCmd, "v0.2.0")
	r.publish(t, "v0.2.0", map[string][]byte{PlaneCmd: newPlane, NodeCmd: newNode})
	target := installed(t, "v0.1.0")
	sibling := filepath.Join(filepath.Dir(target), "fleet-node")
	os.WriteFile(sibling, fakeBinary(NodeCmd, "v0.1.0"), 0o755)
	ctx := context.Background()

	s, err := Prepare(ctx, Options{Target: target, Current: "v0.1.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.UpToDate || s.To != "v0.2.0" || s.Trust != TrustRelease || s.Describe() != "v0.1.0 -> v0.2.0 (release)" {
		t.Fatalf("staged %+v", s)
	}
	if read(t, target) == string(newPlane) {
		t.Fatal("Prepare replaced the binary")
	}
	if err := s.Install(); err != nil {
		t.Fatal(err)
	}
	if read(t, target) != string(newPlane) {
		t.Error("the plane binary was not replaced")
	}
	if path, err := s.UpdateSibling(ctx); err != nil || path != sibling || read(t, sibling) != string(newNode) {
		t.Errorf("sibling %s: %v", path, err)
	}
	s.Close()
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".fleet-plane-update-*")); len(left) != 0 {
		t.Errorf("staging left behind: %v", left)
	}

	// Already there, or newer than the newest release: nothing to do.
	for _, cur := range []string{"v0.2.0", "v0.3.0-beta.1"} {
		s, err = Prepare(ctx, Options{Target: target, Current: cur})
		if err != nil || !s.UpToDate || s.To != cur {
			t.Fatalf("up to date at %s: %+v, %v", cur, s, err)
		}
	}
	// A target that did not report its version is replaced, not taken to
	// be up to date.
	s, err = Prepare(ctx, Options{Target: target, Current: "v0.2.0", TargetBroken: true})
	if err != nil || s.UpToDate || s.To != "v0.2.0" {
		t.Fatalf("broken target: %+v, %v", s, err)
	}
	s.Close()
	// A retry on the same version finishes a sibling an earlier update
	// left behind, without staging the plane again.
	os.WriteFile(sibling, fakeBinary(NodeCmd, "v0.1.0"), 0o755)
	s, err = Prepare(ctx, Options{Target: target, Current: "v0.2.0"})
	if err != nil || !s.UpToDate {
		t.Fatalf("retry: %+v, %v", s, err)
	}
	if path, err := s.UpdateSibling(ctx); err != nil || path != sibling || read(t, sibling) != string(newNode) {
		t.Errorf("sibling repair %s: %v", path, err)
	}
	if _, err := s.UpdateSibling(ctx); !errors.Is(err, ErrSiblingCurrent) {
		t.Errorf("current sibling: %v", err)
	}
	s.Close()
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".fleet-plane-update-*")); len(left) != 0 {
		t.Errorf("staging left behind: %v", left)
	}
	// Newer than any release: no release to match, so the sibling stays.
	os.WriteFile(sibling, fakeBinary(NodeCmd, "v0.1.0"), 0o755)
	s, _ = Prepare(ctx, Options{Target: target, Current: "v0.3.0-beta.1"})
	if _, err := s.UpdateSibling(ctx); !errors.Is(err, ErrSiblingLeft) || read(t, sibling) != string(fakeBinary(NodeCmd, "v0.1.0")) {
		t.Errorf("sibling of an unreleased plane: %v", err)
	}
	s.Close()

	// No sibling: said so.
	os.Remove(sibling)
	s, _ = Prepare(ctx, Options{Target: target, Current: "v0.1.0", Version: "v0.2.0"})
	defer s.Close()
	if _, err := s.UpdateSibling(ctx); !errors.Is(err, ErrNoSibling) {
		t.Errorf("missing sibling: %v", err)
	}
}

// A node-only release is never a plane update, and a plane-only one leaves
// the node binary next to the plane alone.
func TestComponentReleases(t *testing.T) {
	skipOnWindows(t)
	r := newFakeRelease(t, "v0.2.0", "v0.2.1", "v0.3.0")
	r.publish(t, "v0.2.0", map[string][]byte{PlaneCmd: fakeBinary(PlaneCmd, "v0.2.0"), NodeCmd: fakeBinary(NodeCmd, "v0.2.0")})
	r.publish(t, "v0.2.1", map[string][]byte{NodeCmd: fakeBinary(NodeCmd, "v0.2.1")})
	ctx := context.Background()

	s, err := Prepare(ctx, Options{Target: installed(t, "v0.1.0"), Current: "v0.1.0"})
	if err != nil || s.To != "v0.2.0" {
		t.Fatalf("newest plane release: %+v, %v", s, err)
	}
	s.Close()
	if s, err = Prepare(ctx, Options{Target: installed(t, "v0.2.0"), Current: "v0.2.0"}); err != nil || !s.UpToDate {
		t.Fatalf("a node-only release offered to the plane: %+v, %v", s, err)
	}
	if _, err = Prepare(ctx, Options{Target: installed(t, "v0.2.0"), Current: "v0.2.0", Version: "v0.2.1"}); err == nil ||
		!strings.Contains(err.Error(), "node-only") {
		t.Fatalf("installed a node-only release as the plane: %v", err)
	}

	r.publish(t, "v0.3.0", map[string][]byte{PlaneCmd: fakeBinary(PlaneCmd, "v0.3.0")})
	target := installed(t, "v0.2.0")
	sibling := filepath.Join(filepath.Dir(target), "fleet-node")
	os.WriteFile(sibling, fakeBinary(NodeCmd, "v0.2.1"), 0o755)
	s, err = Prepare(ctx, Options{Target: target, Current: "v0.2.0"})
	if err != nil || s.To != "v0.3.0" {
		t.Fatalf("plane-only release: %+v, %v", s, err)
	}
	defer s.Close()
	if err := s.Install(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSibling(ctx); !errors.Is(err, ErrPlaneOnly) || read(t, sibling) != string(fakeBinary(NodeCmd, "v0.2.1")) {
		t.Errorf("sibling of a plane-only release: %v", err)
	}
}

func TestUpdateRefusals(t *testing.T) {
	skipOnWindows(t)
	r := newFakeRelease(t, "v0.2.0")
	r.publish(t, "v0.2.0", map[string][]byte{PlaneCmd: fakeBinary(PlaneCmd, "v0.2.0")})
	r.publish(t, "v0.1.0", map[string][]byte{PlaneCmd: fakeBinary(PlaneCmd, "v0.1.0")})
	// A release whose plane binary is not the plane.
	r.publish(t, "v0.3.0", map[string][]byte{PlaneCmd: fakeBinary(NodeCmd, "v0.3.0")})
	ctx := context.Background()

	check := func(name string, o Options, want string) {
		t.Helper()
		before := read(t, o.Target)
		s, err := Prepare(ctx, o)
		if err == nil {
			s.Close()
			t.Errorf("%s: accepted", name)
			return
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v; want %q", name, err, want)
		}
		if read(t, o.Target) != before {
			t.Errorf("%s: the binary changed", name)
		}
	}
	check("downgrade", Options{Target: installed(t, "v0.2.0"), Current: "v0.2.0", Version: "v0.1.0"}, "refusing to downgrade")
	check("missing release", Options{Target: installed(t, "v0.1.0"), Current: "v0.1.0", Version: "v9.9.9"}, "404")
	check("wrong program", Options{Target: installed(t, "v0.1.0"), Current: "v0.1.0", Version: "v0.3.0"}, "it is not fleet-plane")

	// Tampered: the binary differs from the signed manifest.
	os.WriteFile(filepath.Join(r.dir, "v0.2.0", release.AssetName(PlaneCmd, runtime.GOOS, runtime.GOARCH)),
		fakeBinary(PlaneCmd, "v0.2.0-evil"), 0o755)
	check("tampered", Options{Target: installed(t, "v0.1.0"), Current: "v0.1.0"}, "does not match")

	// Signed by another key.
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	setKey(t, other)
	check("other key", Options{Target: installed(t, "v0.0.1"), Current: "v0.0.1", Version: "v0.1.0"}, "signature")

	// Allowed downgrade goes through, signed by the right key.
	setKey(t, r.pub)
	s, err := Prepare(ctx, Options{Target: installed(t, "v0.2.0"), Current: "v0.2.0", Version: "v0.1.0", AllowDowngrade: true})
	if err != nil || s.To != "v0.1.0" {
		t.Errorf("allowed downgrade: %+v, %v", s, err)
	}
	s.Close()
}

func TestUpdateWithoutKey(t *testing.T) {
	skipOnWindows(t)
	r := newFakeRelease(t, "v0.2.0")
	setKey(t, nil)
	r.publish(t, "v0.2.0", map[string][]byte{PlaneCmd: fakeBinary(PlaneCmd, "v0.2.0")})
	target := installed(t, "dev")
	ctx := context.Background()
	if _, err := Prepare(ctx, Options{Target: target, Current: "dev"}); !errors.Is(err, ErrNoKey) {
		t.Fatalf("development build fetched a release: %v", err)
	}
	s, err := Prepare(ctx, Options{Target: target, Current: "dev", AllowUnsigned: true})
	if err != nil || s.Trust != TrustUnverified || s.To != "v0.2.0" {
		t.Fatalf("unverified: %+v, %v", s, err)
	}
	defer s.Close()
	if err := s.Install(); err != nil || read(t, target) != string(fakeBinary(PlaneCmd, "v0.2.0")) {
		t.Errorf("install: %v", err)
	}
}

func TestUpdateFromLocalBinary(t *testing.T) {
	skipOnWindows(t)
	r := newFakeRelease(t)
	ctx := context.Background()
	build := filepath.Join(t.TempDir(), "fleet-plane")
	os.WriteFile(build, fakeBinary(PlaneCmd, "v0.3.0-dev"), 0o755)

	target := installed(t, "v0.2.0")
	if _, err := Prepare(ctx, Options{Target: target, Current: "v0.2.0", Binary: build}); err == nil ||
		!strings.Contains(err.Error(), "--allow-unsigned") {
		t.Fatalf("unsigned local build without --allow-unsigned: %v", err)
	}
	s, err := Prepare(ctx, Options{Target: target, Current: "v0.2.0", Binary: build, AllowUnsigned: true})
	if err != nil || s.Trust != TrustUnsigned || s.To != "v0.3.0-dev" {
		t.Fatalf("unsigned: %+v, %v", s, err)
	}
	if err := s.Install(); err != nil || read(t, target) != read(t, build) {
		t.Errorf("install: %v", err)
	}
	s.Close()
	if _, err := s.UpdateSibling(ctx); err == nil {
		t.Error("a local build updated the node binary")
	}

	// A local copy of a signed release is checked like a download, and
	// --allow-unsigned does not excuse a bad one.
	dir := r.publish(t, "v0.4.0", map[string][]byte{PlaneCmd: fakeBinary(PlaneCmd, "v0.4.0")})
	asset := filepath.Join(dir, release.AssetName(PlaneCmd, runtime.GOOS, runtime.GOARCH))
	s, err = Prepare(ctx, Options{Target: target, Current: "v0.3.0", Binary: asset})
	if err != nil || s.Trust != TrustRelease || s.To != "v0.4.0" {
		t.Fatalf("signed local release: %+v, %v", s, err)
	}
	s.Close()
	os.WriteFile(asset, fakeBinary(PlaneCmd, "v0.4.0-evil"), 0o755)
	if _, err := Prepare(ctx, Options{Target: target, Current: "v0.3.0", Binary: asset, AllowUnsigned: true}); err == nil {
		t.Error("accepted a local binary that does not match its signed manifest")
	}
	if _, err := Prepare(ctx, Options{Target: target, Current: "v0.3.0", Binary: build, ReleaseDir: t.TempDir()}); err == nil ||
		!strings.Contains(err.Error(), "no signed manifest") {
		t.Errorf("--release without a manifest: %v", err)
	}
}

func TestInstalled(t *testing.T) {
	skipOnWindows(t)
	ctx := context.Background()
	if v, err := Installed(ctx, installed(t, "v0.2.0"), "v0.1.0"); err != nil || v != "v0.2.0" {
		t.Errorf("installed: %q, %v", v, err)
	}
	if v, err := Installed(ctx, filepath.Join(t.TempDir(), "missing"), "v0.1.0"); err == nil || v != "v0.1.0" {
		t.Errorf("fallback: %q, %v", v, err)
	}
}

// A node binary that fails its checks leaves the one next to the plane, and
// the plane, byte for byte as they were, with nothing staged left behind;
// a retry against a good release then finishes the update.
func TestSiblingUpdateFailures(t *testing.T) {
	skipOnWindows(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	newPlane, newNode, oldNode := fakeBinary(PlaneCmd, "v0.2.0"), fakeBinary(NodeCmd, "v0.2.0"), fakeBinary(NodeCmd, "v0.1.0")
	nodeAsset := release.AssetName(NodeCmd, runtime.GOOS, runtime.GOARCH)
	for _, tc := range []struct {
		name, want string
		retry      bool // the plane is already at the release: only the sibling is fetched
		corrupt    func(t *testing.T, r *fakeRelease, dir string)
	}{
		{name: "tampered", want: "does not match", corrupt: func(t *testing.T, _ *fakeRelease, dir string) {
			os.WriteFile(filepath.Join(dir, nodeAsset), fakeBinary(NodeCmd, "v0.2.1"), 0o755) // same length: only the digest differs
		}},
		{name: "truncated file", want: "does not match", corrupt: func(t *testing.T, _ *fakeRelease, dir string) {
			os.WriteFile(filepath.Join(dir, nodeAsset), newNode[:len(newNode)/2], 0o755)
		}},
		{name: "cut-off download", want: "unexpected EOF", corrupt: func(t *testing.T, r *fakeRelease, _ string) {
			// Promises the whole node binary, sends half and hangs up.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				data, err := os.ReadFile(filepath.Join(r.dir, req.URL.Path))
				if err != nil {
					http.NotFound(w, req)
					return
				}
				if filepath.Base(req.URL.Path) == nodeAsset {
					w.Header().Set("Content-Length", strconv.Itoa(len(data)))
					data = data[:len(data)/2]
				}
				w.Write(data)
			}))
			t.Cleanup(srv.Close)
			fetch.DownloadBase = srv.URL + "/"
		}},
		{name: "wrong program", want: "it is not fleet-node", corrupt: func(t *testing.T, r *fakeRelease, _ string) {
			r.publish(t, "v0.2.0", map[string][]byte{PlaneCmd: newPlane, NodeCmd: newPlane})
		}},
		{name: "other key", want: "does not verify", retry: true, corrupt: func(t *testing.T, _ *fakeRelease, dir string) {
			_, other, _ := ed25519.GenerateKey(rand.Reader)
			manifest := []byte(read(t, filepath.Join(dir, release.ManifestName)))
			os.WriteFile(filepath.Join(dir, release.SigName), release.Sign(other, manifest), 0o644)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFakeRelease(t, "v0.2.0")
			good := fetch.DownloadBase
			dir := r.publish(t, "v0.2.0", map[string][]byte{PlaneCmd: newPlane, NodeCmd: newNode})
			tc.corrupt(t, r, dir)
			current := "v0.1.0"
			if tc.retry {
				current = "v0.2.0"
			}
			target := installed(t, current)
			sibling := filepath.Join(filepath.Dir(target), "fleet-node")
			os.WriteFile(sibling, oldNode, 0o755)
			// Only the plane and its sibling, unchanged by the sibling step.
			intact := func(plane, node []byte) {
				t.Helper()
				if read(t, target) != string(plane) || read(t, sibling) != string(node) {
					t.Errorf("binaries changed:\nplane %q\nnode %q", read(t, target), read(t, sibling))
				}
				entries, _ := os.ReadDir(filepath.Dir(target))
				if len(entries) != 2 {
					t.Errorf("install directory holds %v", entries)
				}
			}

			s, err := Prepare(ctx, Options{Target: target, Current: current})
			if err != nil || s.UpToDate != tc.retry {
				t.Fatalf("prepare: %+v, %v", s, err)
			}
			if err := s.Install(); err != nil {
				t.Fatal(err)
			}
			plane := []byte(read(t, target))
			if _, err := s.UpdateSibling(ctx); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("sibling update: %v; want %q", err, tc.want)
			}
			s.Close()
			intact(plane, oldNode)

			fetch.DownloadBase = good
			r.publish(t, "v0.2.0", map[string][]byte{PlaneCmd: newPlane, NodeCmd: newNode})
			s, err = Prepare(ctx, Options{Target: target, Current: "v0.2.0"})
			if err != nil || !s.UpToDate {
				t.Fatalf("retry: %+v, %v", s, err)
			}
			if _, err := s.UpdateSibling(ctx); err != nil {
				t.Errorf("retry: %v", err)
			}
			s.Close()
			intact(newPlane, newNode)
		})
	}
}
