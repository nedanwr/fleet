package plane_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/runner"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/tools"
	"github.com/nedanwr/fleet/internal/xfer"
	"modernc.org/sqlite"
)

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func TestSyncAndDownload(t *testing.T) {
	h := newHarness(t)
	ws := h.startNode("node-a")

	src := filepath.Join(t.TempDir(), "proj")
	writeFile(t, src, ".gitignore", "build/\n*.log\n")
	writeFile(t, src, "main.go", "package main\n")
	writeFile(t, src, "pkg/a.go", "package pkg\n")
	writeFile(t, src, "build/out", "local build output")
	writeFile(t, src, "debug.log", "noise")
	writeFile(t, src, ".git/HEAD", "ref: refs/heads/main\n")
	writeFile(t, src, ".FLEET-SYNC", "not the marker, in any case")

	out := h.mustTool("fleet_sync", map[string]any{"source": src, "node": "node-a"},
		"node-a: synced", "3 file(s) sent")
	dest := filepath.Join(ws, "proj")
	if !strings.Contains(out, dest) {
		t.Fatalf("default destination not %s:\n%s", dest, out)
	}
	for _, rel := range []string{".gitignore", "main.go", "pkg/a.go"} {
		if !exists(filepath.Join(dest, rel)) {
			t.Fatalf("%s not synced", rel)
		}
	}
	for _, rel := range []string{"build", "debug.log", ".git"} {
		if exists(filepath.Join(dest, rel)) {
			t.Fatalf("%s should not be synced", rel)
		}
	}

	// The node builds (ignored output) and something strays in.
	writeFile(t, dest, "build/artifact", "node build output")
	writeFile(t, dest, "stray.txt", "not in the source")
	// Edit one file and delete another locally.
	writeFile(t, src, "main.go", "package main\n\nfunc main() {}\n")
	os.Remove(filepath.Join(src, "pkg", "a.go"))

	h.mustTool("fleet_sync", map[string]any{"source": src, "node": "node-a", "dry_run": true},
		"would sync", "1 file(s) to send", "1 to delete")
	if !exists(filepath.Join(dest, "stray.txt")) {
		t.Fatal("dry run changed the destination")
	}
	h.mustTool("fleet_sync", map[string]any{"source": src, "node": "node-a"},
		"1 file(s) sent", "1 deleted", "sent: main.go", "1 file(s) on the node", "fleet_sync did not write them")
	if b, _ := os.ReadFile(filepath.Join(dest, "main.go")); !strings.Contains(string(b), "func main") {
		t.Fatalf("main.go not updated: %q", b)
	}
	if exists(filepath.Join(dest, "pkg")) || !exists(filepath.Join(dest, "stray.txt")) {
		t.Fatal("a file the source dropped survived, or one made on the node was deleted")
	}
	if !exists(filepath.Join(dest, "build", "artifact")) {
		t.Fatal("ignored build output on the node was deleted")
	}
	h.mustTool("fleet_sync", map[string]any{"source": src, "node": "node-a"}, "up to date")

	// A destination fleet_sync did not create is never pruned.
	other := filepath.Join(ws, "existing")
	writeFile(t, other, "mine.txt", "keep me")
	writeFile(t, other, ".fleet-sync", "my own notes")
	h.mustTool("fleet_sync", map[string]any{"source": src, "node": "node-a", "dest": "existing"},
		"left in place", "not created by fleet_sync")
	notes, _ := os.ReadFile(filepath.Join(other, ".fleet-sync"))
	if !exists(filepath.Join(other, "mine.txt")) || !exists(filepath.Join(other, "main.go")) || string(notes) != "my own notes" {
		t.Fatal("unmanaged destination mishandled")
	}

	// A marker from an older node lists no files. A file already in place,
	// even one the source has, is never taken as written by sync.
	src2 := t.TempDir()
	writeFile(t, src2, "a.txt", "a")
	writeFile(t, src2, "b.txt", "b")
	if runtime.GOOS != "windows" { // a name can't end in "\r" there
		writeFile(t, src2, "a.txt\r", "listed as itself, not as a.txt")
	}
	writeFile(t, ws, "legacy/.fleet-sync", "This directory is kept in sync by fleet_sync. Files the source does not have are deleted on sync.\n")
	writeFile(t, ws, "legacy/a.txt", "a")
	writeFile(t, ws, "legacy/old.txt", "from an older sync")
	h.mustTool("fleet_sync", map[string]any{"source": src2, "node": "node-a", "dest": "legacy"}, "0 deleted", "an older fleet-node")
	os.Remove(filepath.Join(src2, "a.txt"))
	os.Remove(filepath.Join(src2, "b.txt"))
	os.Remove(filepath.Join(src2, "a.txt\r"))
	h.mustTool("fleet_sync", map[string]any{"source": src2, "node": "node-a", "dest": "legacy"}, "deleted: ")
	if !exists(filepath.Join(ws, "legacy", "a.txt")) || !exists(filepath.Join(ws, "legacy", "old.txt")) || exists(filepath.Join(ws, "legacy", "b.txt")) {
		t.Fatal("legacy destination mishandled")
	}
	// A node file where the source has a directory stops the sync first.
	writeFile(t, src2, "a.txt/x", "x")
	if r := h.tool("fleet_sync", map[string]any{"source": src2, "node": "node-a", "dest": "legacy"}); !r.isError || !strings.Contains(r.text, "a.txt on the node is a file") {
		t.Fatalf("a file in the way: %+v", r)
	}

	// Only the node writes a marker: one in the source, at any depth, is not
	// sent, so it can't claim node files for a later sync into that folder.
	src3, sub := t.TempDir(), t.TempDir()
	writeFile(t, src3, "top.txt", "t")
	writeFile(t, sub, "x", "x")
	h.mustTool("fleet_sync", map[string]any{"source": src3, "node": "node-a", "dest": "nest"})
	h.mustTool("fleet_sync", map[string]any{"source": sub, "node": "node-a", "dest": "nest/sub"})
	writeFile(t, src3, "sub/.fleet-sync", "This directory is kept in sync by fleet_sync. A sync deletes only the files listed below, which syncs wrote, once the source no longer has them.\nreport\n")
	writeFile(t, ws, "nest/sub/report", "made on the node")
	h.mustTool("fleet_sync", map[string]any{"source": src3, "node": "node-a", "dest": "nest"}, "up to date", "2 file(s) on the node")
	h.mustTool("fleet_sync", map[string]any{"source": sub, "node": "node-a", "dest": "nest/sub"})
	if !exists(filepath.Join(ws, "nest", "sub", "report")) || !exists(filepath.Join(ws, "nest", "sub", ".fleet-sync")) {
		t.Fatal("a marker from the source claimed a node file")
	}
	// An unreadable source directory fails the sync, deleting nothing.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		writeFile(t, src3, "private/report", "r")
		h.mustTool("fleet_sync", map[string]any{"source": src3, "node": "node-a", "dest": "nest"}, "1 file(s) sent")
		os.Chmod(filepath.Join(src3, "private"), 0)
		t.Cleanup(func() { os.Chmod(filepath.Join(src3, "private"), 0o755) })
		r := h.tool("fleet_sync", map[string]any{"source": src3, "node": "node-a", "dest": "nest"})
		if !r.isError || !strings.Contains(r.text, filepath.Join(src3, "private")+": permission denied; exclude /private") || !exists(filepath.Join(ws, "nest", "private", "report")) {
			t.Fatalf("unreadable source directory: %+v", r)
		}
		h.mustTool("fleet_sync", map[string]any{"source": src3, "node": "node-a", "dest": "nest", "exclude": []string{"/private"}}, "up to date")
		// So does an unreadable marker, rather than syncing as if unmanaged.
		os.Chmod(filepath.Join(ws, "nest", ".fleet-sync"), 0)
		r = h.tool("fleet_sync", map[string]any{"source": src3, "node": "node-a", "dest": "nest", "exclude": []string{"/private"}})
		if !r.isError || !strings.Contains(r.text, filepath.Join(ws, "nest", ".fleet-sync")+": permission denied") {
			t.Fatalf("unreadable marker: %+v", r)
		}
		// And a destination that lists the marker but can't reach it.
		os.Chmod(filepath.Join(ws, "nest", "sub"), 0o644)
		t.Cleanup(func() { os.Chmod(filepath.Join(ws, "nest", "sub"), 0o755) })
		r = h.tool("fleet_sync", map[string]any{"source": t.TempDir(), "node": "node-a", "dest": "nest/sub"})
		if !r.isError || !strings.Contains(r.text, filepath.Join(ws, "nest", "sub", ".fleet-sync")+": permission denied") {
			t.Fatalf("unsearchable destination: %+v", r)
		}
	}

	// Download a directory and a single file back; a skipped link is not counted.
	os.Symlink("/etc/hosts", filepath.Join(dest, "build", "abs"))
	local := t.TempDir()
	h.mustTool("fleet_download", map[string]any{"node": "node-a", "path": "proj/build", "dest": filepath.Join(local, "build")},
		"Downloaded node-a:", "1 file(s)")
	if b, _ := os.ReadFile(filepath.Join(local, "build", "artifact")); string(b) != "node build output" {
		t.Fatalf("downloaded %q", b)
	}
	h.mustTool("fleet_download", map[string]any{"node": "node-a", "path": "proj/main.go", "dest": local})
	if b, _ := os.ReadFile(filepath.Join(local, "main.go")); !strings.Contains(string(b), "func main") {
		t.Fatalf("downloaded file %q", b)
	}
	h.mustTool("fleet_download", map[string]any{"node": "node-a", "path": "proj/main.go", "dest": filepath.Join(local, "renamed.go")})
	if !exists(filepath.Join(local, "renamed.go")) {
		t.Fatal("file not written to the named destination")
	}
	if r := h.tool("fleet_download", map[string]any{"node": "node-a", "path": "proj", "dest": filepath.Join(local, "big"), "max_mb": 0.00001}); !r.isError {
		t.Fatalf("size limit not enforced:\n%s", r.text)
	}
	if r := h.tool("fleet_sync", map[string]any{"source": "relative/dir", "node": "node-a"}); !r.isError {
		t.Fatal("relative source accepted")
	}

	// Only callers known to be local can reach the plane machine's files.
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "fleet_sync", "arguments": map[string]any{"source": src, "node": "node-a"}}})
	for _, ctx := range []context.Context{plane.WithVia(context.Background(), "token:laptop"), context.Background()} {
		if res := string(h.p.MCP().Handle(ctx, b)); !strings.Contains(res, "only available to local agents") {
			t.Fatalf("restricted caller allowed to sync: %s", res)
		}
	}
}

func TestSyncSeveralNodes(t *testing.T) {
	h := newHarness(t)
	wsA := h.startNode("node-a")
	h.dev.set("ts-2")
	wsB := h.startNode("node-b")
	src := t.TempDir()
	writeFile(t, src, "f.txt", "x")
	writeFile(t, src, "sub/g.txt", "y")
	h.mustTool("fleet_sync", map[string]any{"source": src, "nodes": []string{"all"}}, "node-a: synced", "node-b: synced")

	// Copy between nodes: into an existing directory, files in the way are
	// overwritten and others kept, as fleet_download does.
	src = filepath.Base(src)
	writeFile(t, wsA, src+"/f.txt", "from a")
	writeFile(t, wsB, "copy/f.txt", "old")
	writeFile(t, wsB, "copy/mine.txt", "keep me")
	h.mustTool("fleet_copy", map[string]any{"from": "node-a", "path": src, "to": "node-b", "dest": "copy"},
		"Copied node-a:", "-> node-b:"+filepath.Join(wsB, "copy"), "2 file(s)")
	for rel, want := range map[string]string{"f.txt": "from a", "sub/g.txt": "y", "mine.txt": "keep me"} {
		if b, _ := os.ReadFile(filepath.Join(wsB, "copy", filepath.FromSlash(rel))); string(b) != want {
			t.Fatalf("copy/%s = %q, want %q", rel, b, want)
		}
	}
	entries, _ := h.st.Audit(context.Background(), store.AuditQuery{Limit: 2})
	if len(entries) != 2 || entries[0].Tool != tools.Copy || entries[1].Hostname == entries[0].Hostname ||
		entries[0].Command != entries[1].Command || !strings.Contains(entries[0].Command, "node-a:"+src+" -> node-b:copy") {
		t.Fatalf("audit: %+v", entries)
	}
	// A file into an existing directory, then to a new name.
	h.mustTool("fleet_copy", map[string]any{"from": "node-b", "path": "copy/mine.txt", "to": "node-a", "dest": src + "/sub"})
	h.mustTool("fleet_copy", map[string]any{"from": "node-a", "path": src + "/sub/mine.txt", "to": "node-b", "dest": "renamed.txt"})
	if b, _ := os.ReadFile(filepath.Join(wsB, "renamed.txt")); string(b) != "keep me" {
		t.Fatalf("renamed.txt = %q", b)
	}
	// A destination that fails ends the copy with its error.
	if r := h.tool("fleet_copy", map[string]any{"from": "node-a", "path": src, "to": "node-b", "dest": "copy/f.txt"}); !r.isError || !strings.Contains(r.text, "node-b: a file is in the way: "+filepath.Join(wsB, "copy", "f.txt")) {
		t.Fatalf("copy onto a file: %s", r.text)
	}
	// Refused: a file in the way of a directory, an empty dest, a copy within
	// one node, an empty directory onto a file.
	writeFile(t, wsB, "other/sub", "a file")
	os.MkdirAll(filepath.Join(wsA, "empty"), 0o755)
	for _, c := range []struct{ from, path, to, dest, want string }{
		{"node-a", src, "node-b", "other", "refusing to replace"},
		{"node-a", src, "node-b", "", "dest is required"},
		{"node-a", src + "/f.txt", "node-a", "same.txt", "node-a is both the source and the destination"},
		{"node-a", "empty", "node-b", "copy/f.txt", "node-b:"},
		{"node-a", src, "node-b", "copy/f.txt/sub", "node-b: a file is in the way: "},
		{"node-a", src + "/f.txt", "node-b", "copy/f.txt/new", "node-b: a file is in the way: "},
	} {
		r := h.tool("fleet_copy", map[string]any{"from": c.from, "path": c.path, "to": c.to, "dest": c.dest})
		if !r.isError || !strings.Contains(r.text, c.want) {
			t.Fatalf("copy %v: %s", c, r.text)
		}
	}
	// A sync below a file fails too; only on Windows does it get to the mkdir.
	if r := h.tool("fleet_sync", map[string]any{"source": wsA, "node": "node-b", "dest": "copy/f.txt/sub"}); !strings.Contains(r.text, "node-b: error: ") ||
		runtime.GOOS == "windows" && !strings.Contains(r.text, "a file is in the way: "+filepath.Join(wsB, "copy", "f.txt")) {
		t.Fatalf("sync below a file: %s", r.text)
	}
	for rel, want := range map[string]string{"copy/f.txt": "from a", "other/sub": "a file"} {
		if b, _ := os.ReadFile(filepath.Join(wsB, filepath.FromSlash(rel))); string(b) != want {
			t.Fatalf("failed copy changed %s to %q", rel, b)
		}
	}
	if exists(filepath.Join(wsA, "same.txt")) {
		t.Fatal("refused copy within one node wrote its destination")
	}
	if h.mustTool("fleet_copy", map[string]any{"from": "node-a", "path": "empty", "to": "node-b", "dest": "new"}); !exists(filepath.Join(wsB, "new")) {
		t.Fatal("empty directory not created")
	}
}

// A node that asks for a path the manifest does not list gets nothing.
func TestSyncRefusesUnlistedNeed(t *testing.T) {
	h := newHarness(t)
	var extra atomic.Pointer[string]
	var applied atomic.Bool
	h.startNodeWith("node-a", func(c *node.Client) {
		inner := c.Handler
		c.Handler = func(ctx context.Context, call *node.Call) (any, error) {
			var req tools.SyncRequest
			if call.Method == tools.Sync && call.Decode(&req) == nil && req.Action == tools.SyncApply {
				applied.Store(true)
			}
			v, err := inner(ctx, call)
			if plan, ok := v.(*tools.SyncPlanResult); ok {
				plan.Need = append(plan.Need, *extra.Load())
			}
			return v, err
		}
	})
	dir := t.TempDir()
	writeFile(t, dir, "secret.txt", "outside")
	src := filepath.Join(dir, "a", "proj")
	writeFile(t, src, ".gitignore", ".env\n")
	writeFile(t, src, ".env", "TOKEN=x")
	for _, rel := range []string{"../../secret.txt", ".env"} {
		extra.Store(&rel)
		if r := h.tool("fleet_sync", map[string]any{"source": src, "node": "node-a"}); !r.isError || !strings.Contains(r.text, "not in the source") || applied.Load() {
			t.Fatalf("%s: node got an unlisted path (applied %v):\n%s", rel, applied.Load(), r.text)
		}
	}
}

// A single file goes into the destination, leaving what else is there, and
// a file cut off earlier continues from what the node kept.
func TestSyncFileResume(t *testing.T) {
	h := newHarness(t)
	ws := h.startNode("node-a")
	src, content := t.TempDir(), strings.Repeat("fleet ", 200_000)
	name := "big [1].bin" // the exclude rules sent for it must escape this
	sum := sha256.Sum256([]byte(content))
	keep := func(dest, start string) {
		os.MkdirAll(filepath.Join(dest, xfer.Parts), 0o700)
		part := xfer.PartPath(dest, name, xfer.HashString(sum[:]))
		writeFile(t, filepath.Dir(part), filepath.Base(part), start)
	}
	file := map[string]any{"source": filepath.Join(src, name), "node": "node-a"}
	writeFile(t, src, name, content)
	// Planning leaves a directory of that name as it was.
	parts := filepath.Join(ws, xfer.Parts)
	os.Mkdir(parts, 0o755)
	before, _ := os.Stat(parts)
	h.mustTool("fleet_sync", map[string]any{"source": file["source"], "node": "node-a", "dry_run": true}, "would sync")
	if after, err := os.Stat(parts); err != nil || after.Mode() != before.Mode() {
		t.Fatalf("dry run changed %v: %v", before.Mode(), err)
	}
	os.Remove(parts)
	keep(ws, content[:1_000_000])
	h.mustTool("fleet_sync", file, "-> "+ws, "1 file(s) sent (195.3KB)", "resumed: "+name)
	if b, _ := os.ReadFile(filepath.Join(ws, name)); string(b) != content || exists(filepath.Join(ws, xfer.Parts)) {
		t.Fatalf("resumed to %d bytes, or a partial file is left", len(b))
	}
	h.mustTool("fleet_sync", file, "up to date")

	// In a directory the resumed file goes last, for the node to reread
	// with nothing waiting. An ordinary file is never taken for a partial one.
	odd := "." + name + ".fleet-part-" + strings.Repeat("a", 32)
	writeFile(t, src, odd, "mine")
	writeFile(t, src, "z/child", "z")
	dir := map[string]any{"source": src, "node": "node-a", "dest": "proj"}
	h.mustTool("fleet_sync", dir, "3 file(s) sent")
	for _, rel := range []string{odd, name, "z/child"} {
		os.Remove(filepath.Join(ws, "proj", rel))
	}
	keep(filepath.Join(ws, "proj"), content[:1_000_000])
	h.mustTool("fleet_sync", dir, "sent: "+odd+", z/child, "+name, "resumed: "+name)
	h.mustTool("fleet_sync", dir, "up to date", "3 file(s) unchanged")

	// A file does not replace the directory an earlier sync wrote, which
	// stays listed for a later sync to delete.
	writeFile(t, src, "other/z", "a file")
	z := map[string]any{"source": filepath.Join(src, "other", "z"), "node": "node-a", "dest": "proj", "delete": true}
	if r := h.tool("fleet_sync", z); !r.isError || !strings.Contains(r.text, "a directory is in the way") || !exists(filepath.Join(ws, "proj", "z", "child")) {
		t.Fatalf("file onto a directory: %s", r.text)
	}
	os.RemoveAll(filepath.Join(src, "z"))
	h.mustTool("fleet_sync", dir, "deleted: z/child")

	writeFile(t, src, "other/.GIT", "gitdir: elsewhere")
	if r := h.tool("fleet_sync", map[string]any{"source": filepath.Join(src, "other", ".GIT"), "node": "node-a"}); !r.isError {
		t.Fatalf(".GIT sent: %s", r.text)
	}

	// New content behind an unchanged size and time fails one sync, not all.
	fi, _ := os.Stat(filepath.Join(src, name))
	writeFile(t, src, name, strings.ToUpper(content))
	os.Chtimes(filepath.Join(src, name), fi.ModTime(), fi.ModTime())
	os.Remove(filepath.Join(ws, name))
	if r := h.tool("fleet_sync", file); !r.isError || !strings.Contains(r.text, "does not match") {
		t.Fatalf("stale hash: %s", r.text)
	}
	h.mustTool("fleet_sync", file, "1 file(s) sent")
}

// TestSyncSpeed checks that re-syncing a one-file change in a
// mid-size repository takes well under two seconds.
func TestSyncSpeed(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	h := newHarness(t)
	h.startNode("node-a")
	src := t.TempDir()
	writeFile(t, src, ".gitignore", "node_modules/\n")
	for i := range 5000 {
		writeFile(t, src, fmt.Sprintf("pkg%02d/sub%d/file%d.go", i%50, i%7, i), strings.Repeat(fmt.Sprintf("// line %d\n", i), 200))
	}
	for i := range 2000 {
		writeFile(t, src, fmt.Sprintf("node_modules/dep%d/index.js", i), "module.exports = 1\n")
	}
	h.mustTool("fleet_sync", map[string]any{"source": src, "node": "node-a"}, "5,001 file(s) sent")

	writeFile(t, src, "pkg07/sub0/file7.go", "package changed\n")
	start := time.Now()
	h.mustTool("fleet_sync", map[string]any{"source": src, "node": "node-a"}, "1 file(s) sent", "5,000 unchanged")
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("one-file re-sync took %s", d)
	} else {
		t.Logf("one-file re-sync of 5,001 files: %s", d)
	}
}

func TestSecrets(t *testing.T) {
	posixOnly(t)
	h := newHarness(t)
	h.startNode("node-a")
	h.dev.set("ts-2")
	h.startNode("node-b")
	ctx := context.Background()
	const value = "hunter2-very-secret"
	if err := h.p.SetSecret(ctx, "api", []byte(value), []string{"node-a"}); err != nil {
		t.Fatal(err)
	}
	if err := h.p.SetSecret(ctx, "x", []byte("abc"), []string{"*"}); err == nil {
		t.Fatal("short secret accepted")
	}
	if err := h.p.SetSecret(ctx, "nobody", []byte("value"), nil); err == nil {
		t.Fatal("secret without scope accepted")
	}

	h.mustTool("fleet_secrets_list", map[string]any{"node": "node-a"}, "secret://api")
	if out := h.mustTool("fleet_secrets_list", map[string]any{"node": "node-b"}); strings.Contains(out, "api") {
		t.Fatalf("node-b sees a secret out of scope:\n%s", out)
	}
	h.mustTool("fleet_secrets_list", map[string]any{}, "secret://api", "node-a")

	// The command gets the value; the agent sees it redacted.
	out := h.mustTool("fleet_exec", map[string]any{"node": "node-a", "env": map[string]string{"TOKEN": "secret://api"},
		"command": `test "$TOKEN" = "` + value + `" && echo "token is $TOKEN"`}, "token is [redacted secret://api]")
	if strings.Contains(out, value) {
		t.Fatalf("value leaked:\n%s", out)
	}
	// Large output is trimmed and stored; neither copy holds the value.
	out = h.mustTool("fleet_exec", map[string]any{"node": "node-a", "env": map[string]string{"TOKEN": "secret://api"},
		"command": `for i in $(seq 1 2000); do echo "line $i $TOKEN"; done`}, "fleet_output")
	handle := match(t, handleRE, out)
	full := h.mustTool("fleet_output", map[string]any{"handle": handle, "grep": "line 1000 "}, "[redacted secret://api]")
	if strings.Contains(out+full, value) {
		t.Fatal("value leaked through trimmed output")
	}
	o, err := h.st.Output(ctx, handle, time.Now())
	if err != nil || strings.Contains(string(o.Data), value) {
		t.Fatalf("stored output holds the value (%v)", err)
	}
	// Shell sessions resolve too; reading a file holding the value is redacted.
	h.mustTool("fleet_shell", map[string]any{"node": "node-a", "env": map[string]string{"TOKEN": "secret://api"},
		"command": `printf '%s' "$TOKEN" > token.txt; echo ok`}, "ok")
	h.mustTool("fleet_read", map[string]any{"node": "node-a", "path": "token.txt"}, "[redacted secret://api]")
	if r := h.tool("fleet_read", map[string]any{"node": "node-a", "path": "token.txt", "encoding": "base64"}); strings.Contains(r.text, "aHVudGVy") {
		t.Fatal("base64 read leaked the value")
	}

	// Out of scope, or unknown: refused, nothing runs.
	r := h.tool("fleet_exec", map[string]any{"node": "node-b", "env": map[string]string{"TOKEN": "secret://api"}, "command": "echo ran"})
	if !r.isError || !strings.Contains(r.text, "not available on this node") || strings.Contains(r.text, "ran") {
		t.Fatalf("out-of-scope secret: %+v", r)
	}
	// Tags widen the scope.
	h.p.SetSecret(ctx, "shared", []byte("tagged-value"), []string{"tag:ci"})
	if r := h.tool("fleet_exec", map[string]any{"node": "node-b", "env": map[string]string{"S": "secret://shared"}, "command": "echo $S"}); !r.isError {
		t.Fatal("tag scope matched an untagged node")
	}
	h.st.SetTags(ctx, mustNodeID(t, h, "node-b"), []string{"ci"})
	h.mustTool("fleet_exec", map[string]any{"node": "node-b", "env": map[string]string{"S": "secret://shared"}, "command": "echo $S"},
		"[redacted secret://shared]")

	// Values too big for one reply fail the command instead of hanging it.
	big := strings.Repeat("v", 40<<10)
	h.p.SetSecret(ctx, "big1", []byte(big), []string{"*"})
	h.p.SetSecret(ctx, "big2", []byte(big), []string{"*"})
	r = h.tool("fleet_exec", map[string]any{"node": "node-a", "env": map[string]string{"A": "secret://big1", "B": "secret://big2"}, "command": "echo ran"})
	if !r.isError || !strings.Contains(r.text, "byte limit") {
		t.Fatalf("oversized secrets: %+v", r)
	}

	// The audit log never holds a value.
	entries, err := h.st.Audit(ctx, store.AuditQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Command+e.Error, value) {
			t.Fatalf("audit entry holds the value: %+v", e)
		}
	}
	// Values are sealed at rest.
	sec, err := h.st.Secret(ctx, "api")
	if err != nil || strings.Contains(string(sec.Sealed), value) {
		t.Fatalf("secret stored in the clear (%v)", err)
	}
	if err := h.p.DeleteSecret(ctx, "api"); err != nil {
		t.Fatal(err)
	}
	if r := h.tool("fleet_exec", map[string]any{"node": "node-a", "env": map[string]string{"T": "secret://api"}, "command": "true"}); !r.isError {
		t.Fatal("deleted secret still resolves")
	}
}

// stallSecrets starts a plane whose secret vault blocks every read until the
// test ends or release is called, and returns it with a channel that receives
// when a read starts.
func stallSecrets(t *testing.T) (h *harness, entered <-chan struct{}, release func()) {
	enter, gate := make(chan struct{}, 1), make(chan struct{})
	// Registration is process-wide and permanent, so each run takes a new name.
	stall := fmt.Sprintf("test_stall_%d", time.Now().UnixNano())
	sqlite.MustRegisterScalarFunction(stall, 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		select {
		case enter <- struct{}{}:
		default:
		}
		<-gate
		return 1, nil
	})
	h = newHarness(t) // after registering, so its connection has the function
	release = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	if err := h.p.SetSecret(context.Background(), "api", []byte("hunter2-value"), []string{"*"}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(h.dir, "plane.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`ALTER TABLE secrets RENAME TO vault; CREATE VIEW secrets AS SELECT * FROM vault WHERE ` + stall + `()`); err != nil {
		t.Fatal(err)
	}
	return h, enter, release
}

// A secret lookup stuck on the database must not hold up the node's other
// replies, which the same socket reader delivers.
func TestSecretLookupOffReader(t *testing.T) {
	posixOnly(t)
	h, entered, _ := stallSecrets(t)
	h.startNode("node-a")
	id := mustNodeID(t, h, "node-a")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go h.p.Call(ctx, id, tools.Exec, tools.ExecRequest{Command: "true", Env: map[string]string{"T": "secret://api"}}, nil, nil, nil) //nolint:errcheck
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("secret lookup never reached the database")
	}
	var res tools.ExecResult
	if err := h.p.Call(ctx, id, tools.Exec, tools.ExecRequest{Command: "echo hi"}, nil, nil, &res); err != nil || res.ExitCode() != 0 {
		t.Fatalf("unrelated call blocked behind a secret lookup: %v %+v", err, res)
	}
}

// A node's call to the plane ends when its session does, even while the
// plane is still working on it, and so do the plane's calls to the node.
func TestNodeCallEndsWithSession(t *testing.T) {
	h, entered, _ := stallSecrets(t)
	st, cfg := h.pair()
	c := h.client(st)
	c.Handler = muxHandler
	s, err := dial(t, c)
	if err != nil {
		t.Fatal(err)
	}
	req := gateway.SecretsRequest{Names: []string{"api"}}
	errs := make(chan error, 1)
	go func() { errs <- s.Call(context.Background(), gateway.MethodSecrets, req, nil) }()
	recv(t, entered)
	blocked, b := make(chan error, 1), blocking.Load()
	go func() { blocked <- h.p.Call(context.Background(), cfg.NodeID, "block", nil, nil, nil, nil) }()
	waitFor(t, "the plane's call to reach the node", func() bool { return blocking.Load() > b })
	s.Close()
	if err := recv(t, errs); err == nil || !strings.Contains(err.Error(), "session closed") {
		t.Fatalf("call on a closed session: %v", err)
	}
	if err := recv(t, blocked); !unavailable(err) {
		t.Fatalf("plane call on a closed session: %v", err)
	}
	if err := s.Call(context.Background(), gateway.MethodSecrets, req, nil); err == nil || !strings.Contains(err.Error(), "session closed") {
		t.Fatalf("new call on a closed session: %v", err)
	}
}

// A command waiting on its secrets never runs once its session dies: the
// lookup ends with the session instead of handing the command its env late.
func TestSessionDiesDuringSecretLookup(t *testing.T) {
	posixOnly(t)
	h, entered, release := stallSecrets(t)
	st, cfg := h.pair()
	r := runner.New(runner.Options{Workspace: t.TempDir(), Logger: quietLogger()})
	t.Cleanup(r.Close)
	c := h.client(st)
	handled := make(chan struct{}, 1)
	c.Handler = func(ctx context.Context, call *node.Call) (any, error) {
		if call.Method == tools.Exec {
			defer func() { handled <- struct{}{} }()
		}
		return r.Handle(ctx, call)
	}
	s, err := dial(t, c)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the session to register", func() bool { return h.p.Online(cfg.NodeID) })
	errs := make(chan error, 1)
	go func() {
		// Background: a job started in error stays listed after it ends.
		errs <- h.p.Call(context.Background(), cfg.NodeID, tools.Exec, tools.ExecRequest{
			Command: "true", Env: map[string]string{"T": "secret://api"}, Background: true}, nil, nil, nil)
	}()
	recv(t, entered)
	s.Close()
	if err := recv(t, errs); !unavailable(err) {
		t.Fatalf("exec on a closed session: %v", err)
	}
	recv(t, handled)
	// Free the database so the node can reconnect, then ask the runner itself.
	release()
	if _, err := dial(t, c); err != nil {
		t.Fatal(err)
	}
	var jobs tools.JobList
	waitFor(t, "the node to answer again", func() bool {
		return h.p.Call(context.Background(), cfg.NodeID, tools.Job, tools.JobRequest{Action: "list"}, nil, nil, &jobs) == nil
	})
	if len(jobs.Jobs) > 0 {
		t.Fatalf("jobs after the session died: %+v", jobs)
	}
}

// Revoking a node cuts its session at once, even while a slow database read
// holds up the record's deletion.
func TestRevokeWhileDatabaseBusy(t *testing.T) {
	h, entered, release := stallSecrets(t)
	st, cfg := h.pair()
	c := h.client(st)
	s, err := dial(t, c)
	if err != nil {
		t.Fatal(err)
	}
	go s.Call(context.Background(), gateway.MethodSecrets, gateway.SecretsRequest{Names: []string{"api"}}, nil) //nolint:errcheck
	recv(t, entered)
	revoked := make(chan error, 1)
	go func() { revoked <- h.p.Revoke(context.Background(), cfg.NodeID) }()
	recv(t, s.Done()) // before the database frees up
	release()
	if err := recv(t, revoked); err != nil {
		t.Fatal(err)
	}
	if _, err := dial(t, c); !errors.Is(err, node.ErrRejected) {
		t.Fatalf("revoked dial: got %v, want ErrRejected", err)
	}
}

// A node is refused a session while any revocation of it is in flight, even
// after an overlapping one has ended.
func TestNoSessionWhileRevoking(t *testing.T) {
	h := newHarness(t)
	st, cfg := h.pair()
	c := h.client(st)
	first, second := h.p.HoldRevoke(cfg.NodeID), h.p.HoldRevoke(cfg.NodeID)
	second()
	if s, err := dial(t, c); err == nil {
		recv(t, s.Done()) // the plane refuses it once the handshake is done
	}
	if h.p.Online(cfg.NodeID) {
		t.Fatal("a node got a session while being revoked")
	}
	first()
	if _, err := dial(t, c); err != nil {
		t.Fatalf("dial after the revocation gave up: %v", err)
	}
}

// Another node's revocation starting while a node registers does not refuse
// it.
func TestRegisterDuringOtherRevoke(t *testing.T) {
	var reads atomic.Int32
	entered, gate := make(chan struct{}), make(chan struct{})
	stall := fmt.Sprintf("test_stall_%d", time.Now().UnixNano())
	sqlite.MustRegisterScalarFunction(stall, 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		if reads.Add(1) == 2 { // the handshake's read is the first
			close(entered)
			<-gate
		}
		return int64(1), nil
	})
	h := newHarness(t)
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	_, a := h.pair()
	h.dev.set("ts-2")
	st, b := h.pair()
	db, err := sql.Open("sqlite", filepath.Join(h.dir, "plane.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`ALTER TABLE profiles RENAME TO profiles_t; CREATE VIEW profiles AS SELECT * FROM profiles_t
		WHERE CASE node_id WHEN '` + b.NodeID + `' THEN ` + stall + `() ELSE 1 END`); err != nil {
		t.Fatal(err)
	}
	go dial(t, h.client(st)) //nolint:errcheck // B is checked by Online
	recv(t, entered)
	defer h.p.HoldRevoke(a.NodeID)()
	release()
	waitFor(t, "the node to register", func() bool { return h.p.Online(b.NodeID) })
}

// A revocation that overlaps another still disconnects the node before it
// returns, though the first one took the session.
func TestOverlappingRevokeDisconnects(t *testing.T) {
	h := newHarness(t)
	st, cfg := h.pair()
	s, err := dial(t, h.client(st))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the session to register", func() bool { return h.p.Online(cfg.NodeID) })
	defer h.p.HoldRevoke(cfg.NodeID)()
	if err := h.p.Revoke(context.Background(), cfg.NodeID); err != nil {
		t.Fatal(err)
	}
	recv(t, s.Done())
}

func mustNodeID(t *testing.T, h *harness, hostname string) string {
	t.Helper()
	ns, _ := h.p.Nodes(context.Background())
	for _, n := range ns {
		if n.Hostname == hostname {
			return n.ID
		}
	}
	t.Fatalf("no node %s", hostname)
	return ""
}

// Secrets stay redacted on every path output takes off a real node: failed
// commands' stderr, background jobs, values split across stream frames or
// cut where the node drops the middle of a huge stream, output that stops
// or starts partway through a value (running, cancelled, tailed, byte
// ranges), and commands truncated for display or the audit log.
func TestSecretRedactionEdges(t *testing.T) {
	posixOnly(t)
	h := newHarness(t)
	h.streamCap = 320 << 10
	h.startNode("node-a")
	ctx := context.Background()
	const value, pem, ml = "Zq9-secret-Xv7-tok", "-----KEY-----\nline-two-BBBB\nline-three-CCCC\n-----END-----", "ABCD1234\nEFGH5678"
	h.p.SetSecret(ctx, "api", []byte(value), []string{"*"})
	h.p.SetSecret(ctx, "pem", []byte(pem), []string{"*"})
	h.p.SetSecret(ctx, "ml", []byte(ml), []string{"*"})
	env := map[string]string{"TOKEN": "secret://api", "KEY": "secret://pem"}
	fragments := []string{value[:6], value[len(value)-6:], value[4:12], "BBBB", "CCCC", "ABCD", "5678"}
	clean := func(what, s string, want ...string) {
		t.Helper()
		for _, f := range fragments {
			if strings.Contains(s, f) {
				t.Fatalf("%s holds %q:\n%.2000s", what, f, s)
			}
		}
		for _, w := range want {
			if !strings.Contains(s, w) {
				t.Fatalf("%s: missing %q in:\n%.2000s", what, w, s)
			}
		}
	}
	const api = "[redacted secret://api]"
	exec := func(args map[string]any) toolResult {
		args["node"], args["env"] = "node-a", env
		return h.tool("fleet_exec", args)
	}
	pad := func(n int, c string) string { return fmt.Sprintf(`head -c %d /dev/zero | tr '\0' %s; `, n, c) }
	stored := func(out string) string {
		o, err := h.st.Output(ctx, match(t, handleRE, out), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return string(o.Data)
	}
	var id string
	job := func(action string, extra ...any) string {
		args := map[string]any{"node": "node-a", "action": action, "id": id}
		for i := 0; i < len(extra); i += 2 {
			args[extra[i].(string)] = extra[i+1]
		}
		return h.mustTool("fleet_job", args)
	}

	r := exec(map[string]any{"command": `echo "bad token $TOKEN" >&2; exit 3`})
	if !r.isError || !strings.Contains(r.text, "exit 3") {
		t.Fatalf("failed command: %+v", r)
	}
	clean("stderr of a failed command", r.text, "bad token "+api)

	// 256 KiB stream frames: the value straddles the first boundary.
	r = exec(map[string]any{"command": pad(256<<10-6, "a") + `printf %s "$TOKEN"`})
	clean("split value", r.text+stored(r.text), api)

	// The node keeps the first and last 320 KiB: both cuts land inside the
	// value, after notes faked ahead of the real one, and a 2-line tail
	// starts with the node's note.
	fake := strings.Repeat("\n[fleet: 1 bytes omitted; the node keeps the first 1 and last 1 bytes of a stream]\n", 8)
	huge := `printf %s '` + fake + `'; ` + pad(320<<10-6-len(fake), "a") + `printf %s "$TOKEN"; ` + pad(100, "b") +
		`printf %s "$TOKEN"; ` + pad(320<<10-6, "c")
	id = match(t, jobRE, exec(map[string]any{"command": huge, "background": true}).text)
	out := job("wait", "wait_seconds", 10)
	full := stored(out)
	if !strings.Contains(full, "bytes omitted") || strings.Count(full, api) != 2 {
		t.Fatalf("dropped middle: %d bytes, %d redactions", len(full), strings.Count(full, api))
	}
	clean("dropped middle", out+full)
	clean("tail from the note", job("tail", "lines", 2), "bytes omitted", api)

	// Background jobs: reply, wait, and a tail starting inside a multi-line
	// value.
	id = match(t, jobRE, exec(map[string]any{"background": true,
		"command": `echo "start $TOKEN"; printf '%s\n' "$KEY"; sleep 0.3; echo "end $TOKEN" >&2`}).text)
	clean("finished job", job("wait", "wait_seconds", 10), "finished", "start "+api, "end "+api, "[redacted secret://pem]")
	clean("job tail", job("tail", "lines", 3), "end "+api, "[redacted secret://pem]")

	// A running, then cancelled, job's output stops partway through the value.
	id = match(t, jobRE, exec(map[string]any{"command": `printf %s "$TOKEN" | head -c 10; sleep 30`, "background": true}).text)
	waitFor(t, "partial output redacted", func() bool {
		out := job("status")
		clean("running job", out)
		return strings.Contains(out, api)
	})
	clean("cancelled job", job("cancel"), "cancelled", api)

	// Byte ranges of a file holding the value: its start, and its inside.
	exec(map[string]any{"command": `printf %s "$TOKEN" > tok.txt`})
	for _, rng := range [][2]int{{0, 10}, {4, 8}} {
		read := map[string]any{"node": "node-a", "path": "tok.txt", "offset": rng[0], "length": rng[1]}
		clean(fmt.Sprintf("read %v", rng), h.mustTool("fleet_read", read), api)
		read["encoding"] = "base64"
		lines := strings.Split(strings.TrimSpace(h.mustTool("fleet_read", read)), "\n")
		raw, err := base64.StdEncoding.DecodeString(lines[len(lines)-1])
		if err != nil {
			t.Fatal(err)
		}
		clean(fmt.Sprintf("base64 read %v", rng), string(raw), api)
	}

	// Literal values cut by the 4096-byte audit and 300-byte display limits,
	// or split by a preview's first line.
	for _, n := range []int{4096, 300} {
		clean(fmt.Sprintf("command cut at %d", n), exec(map[string]any{"command": "echo " + strings.Repeat("a", n-11) + value}).text, api)
	}
	for _, k := range []string{"command", "script"} {
		clean(k+" preview", exec(map[string]any{k: "echo '" + ml + "'\necho done"}).text, "[redacted secret://ml]")
	}
	// A node error quoting a multi-line literal value, cut to its first line
	// for the audit log.
	h.tool("fleet_exec_many", map[string]any{"nodes": []string{"node-a"}, "command": "true", "cwd": "/nonexistent/" + ml})
	entries, err := h.st.Audit(ctx, store.AuditQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		clean("audit entry", e.Command+e.Error)
	}
	if !strings.Contains(entries[0].Error, "[redacted secret://ml]") {
		t.Fatalf("exec_many error not redacted: %q", entries[0].Error)
	}
}
