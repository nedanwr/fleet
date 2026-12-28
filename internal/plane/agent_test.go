package plane_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/runner"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/tools"
)

// TestMain lets the test binary stand in for the node binary's hidden
// env-dump and storage-scan commands, which the runner calls.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == runner.EnvDumpCommand {
		os.Exit(runner.EnvDump(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == runner.StorageScanCommand {
		os.Exit(runner.StorageScan(os.Args[2:]))
	}
	os.Exit(m.Run())
}

// startNode pairs a node that serves the runner's tools, waits until the
// plane has its profile, and returns the node's workspace.
func (h *harness) startNode(hostname string) string { return h.startNodeWith(hostname, nil) }

// startNodeWith is startNode with tweak, if set, applied to the node's
// client before it runs.
func (h *harness) startNodeWith(hostname string, tweak func(*node.Client)) string {
	h.t.Helper()
	st, cfg := h.pair()
	r := runner.New(runner.Options{Workspace: h.t.TempDir(), Logger: quietLogger(), HeadCap: h.streamCap, TailCap: h.streamCap})
	c := h.client(st)
	c.Handler = r.Handle
	c.Profile = func() gateway.Profile {
		p := gateway.Profile{Hostname: hostname, OS: runtime.GOOS, Arch: runtime.GOARCH, RunAs: "tester",
			Toolchains: map[string]string{"go": "1.27.4"}}
		r.Decorate(&p)
		return p
	}
	if tweak != nil {
		tweak(c)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	h.t.Cleanup(func() { cancel(); <-done })
	waitFor(h.t, hostname+" online with profile", func() bool {
		ns, _ := h.p.Nodes(context.Background())
		for _, n := range ns {
			if n.ID == cfg.NodeID && n.Online && n.Hostname == hostname {
				return true
			}
		}
		return false
	})
	return r.Workspace()
}

type toolResult struct {
	text    string
	isError bool
}

func (h *harness) tool(name string, args any) toolResult {
	h.t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := h.p.MCP().Handle(plane.WithVia(ctx, "local"), b)
	var res struct {
		Result struct {
			Content []struct{ Text string } `json:"content"`
			IsError bool                    `json:"isError"`
		} `json:"result"`
		Error *struct{ Message string } `json:"error"`
	}
	if err := json.Unmarshal(out, &res); err != nil || res.Error != nil || len(res.Result.Content) != 1 {
		h.t.Fatalf("%s: bad response %s", name, out)
	}
	return toolResult{res.Result.Content[0].Text, res.Result.IsError}
}

func (h *harness) mustTool(name string, args any, want ...string) string {
	h.t.Helper()
	r := h.tool(name, args)
	if r.isError {
		h.t.Fatalf("%s failed:\n%s", name, r.text)
	}
	for _, w := range want {
		if !strings.Contains(r.text, w) {
			h.t.Fatalf("%s: missing %q in:\n%s", name, w, r.text)
		}
	}
	return r.text
}

func posixOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell syntax")
	}
}

var (
	handleRE  = regexp.MustCompile(`handle="(o-[a-z0-9]+)"`)
	jobRE     = regexp.MustCompile(`job (j-[0-9a-f]+)`)
	sessionRE = regexp.MustCompile(`session (s-[0-9a-f]+)`)
)

func match(t *testing.T, re *regexp.Regexp, s string) string {
	t.Helper()
	m := re.FindStringSubmatch(s)
	if m == nil {
		t.Fatalf("no %s in:\n%s", re, s)
	}
	return m[1]
}

func TestAgentTools(t *testing.T) {
	posixOnly(t)
	h := newHarness(t)
	h.startNode("node-a")

	// Notes and tags through the admin API, read back by agents.
	admin := httptest.NewServer(h.p.AdminHandler())
	defer admin.Close()
	put := func(path, body string) {
		req, _ := http.NewRequest(http.MethodPut, admin.URL+path, strings.NewReader(body))
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("PUT %s: %v %v", path, err, res.Status)
		}
		res.Body.Close()
	}
	put("/admin/nodes/node-a/note", `{"note":"build box; never touch /data"}`)
	put("/admin/nodes/node-a/tags", `{"tags":["Linux-ish","ci"]}`)

	h.mustTool("fleet_machines", map[string]any{}, "node-a", "online", "runs as tester", "never touch /data",
		"tags: linux-ish, ci", "go 1.27.4")
	h.mustTool("fleet_machines", map[string]any{"tag": "nope"}, "No nodes match")
	h.mustTool("fleet_context", map[string]any{"node": "node"}, "FLEET.md", "workspace:")

	// One command, then a batch whose cd carries over and whose failure
	// skips the rest.
	h.mustTool("fleet_exec", map[string]any{"node": "node-a", "command": "echo hello; echo oops >&2"},
		"hello", "[stderr]\noops", "exit 0")
	r := h.tool("fleet_exec", map[string]any{"node": "node-a",
		"commands": []string{"mkdir -p sub && cd sub", "pwd", "export X=1; false", "echo never"}})
	if !r.isError || !strings.Contains(r.text, "/sub\n") || !strings.Contains(r.text, "exit 1") ||
		!strings.Contains(r.text, "skipped") || strings.Contains(r.text, "\nnever\n") {
		t.Fatalf("batch:\n%s", r.text)
	}

	// Big output is trimmed, stored and searchable.
	out := h.mustTool("fleet_exec", map[string]any{"node": "node-a", "command": "seq 1 20000"}, "bytes omitted", "20000")
	if len(out) > 12<<10 {
		t.Fatalf("trimmed result is %d bytes", len(out))
	}
	handle := match(t, handleRE, out)
	h.mustTool("fleet_output", map[string]any{"handle": handle, "grep": "^1234[0-9]$"}, "[10 matching lines", "12345: 12345")
	h.mustTool("fleet_output", map[string]any{"handle": handle, "start_line": -2}, "[lines 19999-20000 of 20000]", "19999\n20000")
	h.mustTool("fleet_output", map[string]any{"handle": handle, "start_line": 10, "end_line": 11}, "10\n11\n")
	if r := h.tool("fleet_output", map[string]any{"handle": "o-missing"}); !r.isError {
		t.Fatal("missing handle accepted")
	}

	// Background jobs, and a foreground call that outlives its wait.
	out = h.mustTool("fleet_exec", map[string]any{"node": "node-a", "command": "sleep 0.3; echo bg-done", "background": true}, "started in the background")
	id := match(t, jobRE, out)
	h.mustTool("fleet_job", map[string]any{"node": "node-a", "action": "list"}, id)
	h.mustTool("fleet_job", map[string]any{"node": "node-a", "action": "wait", "id": id}, "bg-done", "finished")
	out = h.mustTool("fleet_exec", map[string]any{"node": "node-a", "command": "echo early; sleep 0.5; echo late", "wait_seconds": 0.1},
		"still running", "early")
	id = match(t, jobRE, out)
	h.mustTool("fleet_job", map[string]any{"node": "node-a", "action": "wait", "id": id}, "late")
	out = h.mustTool("fleet_exec", map[string]any{"node": "node-a", "command": "sleep 30", "background": true})
	id = match(t, jobRE, out)
	h.mustTool("fleet_job", map[string]any{"node": "node-a", "action": "cancel", "id": id}, "cancelled")
	// A job on a node from before v0.1.0-beta.2 can be cancelled, output unseen.
	out = h.mustTool("fleet_exec", map[string]any{"node": "node-a", "command": "echo leak; sleep 30", "background": true})
	id = match(t, jobRE, out)
	waitFor(t, "the job's output", func() bool {
		return strings.Contains(h.tool("fleet_job", map[string]any{"node": "node-a", "action": "status", "id": id}).text, "\nleak\n")
	})
	restore := h.p.DropFeatures(mustNodeID(t, h, "node-a"))
	if r := h.tool("fleet_job", map[string]any{"node": "node-a", "action": "status", "id": id}); !r.isError {
		t.Errorf("old node's job status: %+v", r)
	}
	if out = h.mustTool("fleet_job", map[string]any{"node": "node-a", "action": "cancel", "id": id}, "withheld"); strings.Contains(out, "leak") {
		t.Errorf("old node's job cancel shows output: %s", out)
	}
	restore()
	h.mustTool("fleet_job", map[string]any{"node": "node-a", "action": "status", "id": id}, "cancelled", "leak")

	// A shell session keeps cwd and exported variables.
	out = h.mustTool("fleet_shell", map[string]any{"node": "node-a", "command": "mkdir -p deep/er && cd deep/er && export FOO=bar"})
	sid := match(t, sessionRE, out)
	h.mustTool("fleet_shell", map[string]any{"node": "node-a", "session": sid, "command": "echo $FOO; pwd"}, "bar\n", "/deep/er\n")
	h.mustTool("fleet_shell", map[string]any{"node": "node-a", "action": "list"}, sid)
	h.mustTool("fleet_shell", map[string]any{"node": "node-a", "action": "close", "session": sid}, "closed")

	// Files: write (streamed in chunks), read, list.
	big := strings.Repeat("0123456789abcdef", 40000) // 640 KB
	h.mustTool("fleet_write", map[string]any{"node": "node-a", "path": "dir/big.txt", "content": big, "mkdirs": true}, "640,000 bytes")
	h.mustTool("fleet_exec", map[string]any{"node": "node-a", "command": "wc -c < dir/big.txt"}, "640000")
	h.mustTool("fleet_write", map[string]any{"node": "node-a", "path": "dir/a.txt", "content": "hi\n"}, "Created")
	h.mustTool("fleet_write", map[string]any{"node": "node-a", "path": "dir/a.txt", "content": "there\n", "mode": "append"}, "Appended")
	if r := h.tool("fleet_write", map[string]any{"node": "node-a", "path": "dir/a.txt", "content": "x", "mode": "create"}); !r.isError {
		t.Fatal("create over an existing file succeeded")
	}
	if r := h.tool("fleet_write", map[string]any{"node": "node-a", "path": "dir/a.txt/sub/x", "content": "x", "mkdirs": true}); !strings.Contains(r.text, "a file is in the way: ") {
		t.Fatalf("write below a file: %s", r.text)
	}
	h.mustTool("fleet_read", map[string]any{"node": "node-a", "path": "dir/a.txt"}, "hi\nthere\n")
	h.mustTool("fleet_read", map[string]any{"node": "node-a", "path": "dir/big.txt", "offset": 16, "length": 16},
		"showing bytes 16-32", "0123456789abcdef")
	h.mustTool("fleet_write", map[string]any{"node": "node-a", "path": "bin.dat", "content": "AAEC", "encoding": "base64"})
	h.mustTool("fleet_read", map[string]any{"node": "node-a", "path": "bin.dat"}, "binary content")
	h.mustTool("fleet_read", map[string]any{"node": "node-a", "path": "bin.dat", "encoding": "base64"}, "AAEC")
	h.mustTool("fleet_ls", map[string]any{"node": "node-a"}, "dir/", "bin.dat")
	h.mustTool("fleet_ls", map[string]any{"node": "node-a", "path": "dir"}, "a.txt", "big.txt", "625.0K")

	// A listing too big for a response body comes back on the result channel.
	h.mustTool("fleet_exec", map[string]any{"node": "node-a",
		"command": "mkdir many && cd many && i=0; while [ $i -lt 1200 ]; do : > file-with-a-long-name-$i.txt; i=$((i+1)); done"})
	h.mustTool("fleet_ls", map[string]any{"node": "node-a", "path": "many", "limit": 2000}, "(1200 entries)")

	// Fan-out, unknown and offline nodes.
	h.mustTool("fleet_exec_many", map[string]any{"nodes": []string{"all"}, "command": "echo many"},
		"1 node(s), 1 succeeded", "=== node-a ===", "many")
	if r := h.tool("fleet_exec", map[string]any{"node": "nope", "command": "true"}); !r.isError || !strings.Contains(r.text, "node-a") {
		t.Fatalf("unknown node: %+v", r)
	}
	if r := h.tool("fleet_exec", map[string]any{"node": "node-a"}); !r.isError || !strings.Contains(r.text, "exactly one") {
		t.Fatalf("no command: %+v", r)
	}
	if r := h.tool("fleet_exec", map[string]any{"node": "node-a", "command": "true", "bogus": 1}); !r.isError {
		t.Fatal("unknown argument accepted")
	}

	// Every call is audited.
	entries, err := h.st.Audit(context.Background(), store.AuditQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var sawExec, sawFail bool
	for _, e := range entries {
		if e.Via != "local" {
			t.Fatalf("via %q", e.Via)
		}
		if e.Tool == "fleet.exec" && e.Command == "seq 1 20000" && e.ExitCode != nil && *e.ExitCode == 0 &&
			e.Hostname == "node-a" && e.Identity == "tester" {
			sawExec = true
		}
		if e.Tool == "fleet.exec" && e.Error != "" {
			sawFail = true
		}
	}
	if !sawExec || !sawFail {
		t.Fatalf("audit log incomplete (exec %v, failure %v): %+v", sawExec, sawFail, entries[:min(5, len(entries))])
	}
}

func TestAgentSnapshot(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the real snapshot probes")
	}
	posixOnly(t)
	h := newHarness(t)
	h.startNode("node-s")
	h.mustTool("fleet_snapshot", map[string]any{"node": "node-s"}, "node-s snapshot", "== disk ==", "== listening ports ==")
}

func TestAgentOffline(t *testing.T) {
	h := newHarness(t)
	h.pair()
	ns, _ := h.p.Nodes(context.Background())
	r := h.tool("fleet_exec", map[string]any{"node": ns[0].Hostname, "command": "true"})
	if !r.isError || !strings.Contains(r.text, "offline") {
		t.Fatalf("offline node: %+v", r)
	}
	h.mustTool("fleet_machines", map[string]any{}, "offline")
}

// A node sends metrics, which fleet_metrics and the admin API read back;
// a node that sends none (older than beta.6) is reported as such, also once
// the plane pruned its samples at start.
func TestAgentMetrics(t *testing.T) {
	h := newHarness(t)
	_, old := h.pair()
	if err := h.st.PutMetrics(context.Background(), old.NodeID, time.Now().Add(-40*24*time.Hour), gateway.Metrics{}); err != nil {
		t.Fatal(err)
	}
	h.stop()
	h.start()
	waitFor(t, "the old sample pruned", func() bool {
		return strings.Contains(h.tool("fleet_metrics", map[string]any{"node": old.NodeID}).text, "has sent no metrics yet")
	})
	h.dev.set("ts-2")
	h.startNodeWith("node-m", func(c *node.Client) { c.MetricsInterval = 20 * time.Millisecond })
	waitFor(t, "a sample", func() bool {
		return !strings.Contains(h.tool("fleet_metrics", map[string]any{"node": "node-m"}).text, "no metrics")
	})
	h.mustTool("fleet_metrics", map[string]any{"node": "node-m", "window": "7d"}, "node-m, sampled", "memory", "Last 7d, averaged per 2h50m")
	if r := h.tool("fleet_metrics", map[string]any{"node": "node-m"}); !regexp.MustCompile(`\n  \d\d-\d\d \d\d:\d\d:\d\d `).MatchString(r.text) {
		t.Fatalf("history times without seconds: %s", r.text)
	}
	if r := h.tool("fleet_metrics", map[string]any{"node": "node-m", "window": "40d"}); !r.isError {
		t.Fatalf("40d window: %+v", r)
	}

	admin := httptest.NewServer(h.p.AdminHandler())
	defer admin.Close()
	get := func(path string, want int) *http.Response {
		res, err := http.Get(admin.URL + path)
		if err != nil || res.StatusCode != want {
			t.Fatalf("GET %s: %v %+v", path, err, res)
		}
		return res
	}
	res := get("/admin/nodes/node-m/metrics?window=24h&points=10", 200)
	defer res.Body.Close()
	var nm plane.NodeMetrics
	if err := json.NewDecoder(res.Body).Decode(&nm); err != nil || nm.Latest == nil || nm.Latest.MemTotal == 0 ||
		len(nm.History) == 0 || nm.Step != 8640 {
		t.Fatalf("admin metrics %+v %v", nm, err)
	}
	// Past a day, a point holds whole 5-minute averages: two samples in an
	// odd one (so not on a 120 s step) come back as one point at its start.
	bucket := time.Now().Add(-25 * time.Hour).Truncate(10 * time.Minute).Add(5 * time.Minute)
	for i, cpu := range []float64{0, 100} {
		h.st.PutMetrics(context.Background(), nm.ID, bucket.Add(time.Duration(60+210*i)*time.Second), gateway.Metrics{CPU: &cpu})
	}
	res = get("/admin/nodes/node-m/metrics?window=30h&points=900", 200)
	defer res.Body.Close()
	if err := json.NewDecoder(res.Body).Decode(&nm); err != nil || nm.Step != 300 || !nm.History[0].At.Equal(bucket) || *nm.History[0].CPU != 50 {
		t.Fatalf("history across 5-minute averages %+v %v", nm, err)
	}
	for _, q := range []string{"window=soon", "window=-213474d", "points=abc", "points=0"} {
		get("/admin/nodes/node-m/metrics?"+q, 400).Body.Close()
	}
	get("/admin/nodes/nope/metrics", 404).Body.Close()
}

// fleet_storage shows every node's disks, a node without a sample too, and
// sizes a directory's entries; an odd path reaches the scan as data only.
func TestAgentStorage(t *testing.T) {
	h := newHarness(t)
	_, old := h.pair()
	h.dev.set("ts-2")
	h.startNode("node-s")
	if r := h.tool("fleet_storage", map[string]any{"node": "node-s"}); !strings.Contains(r.text, "no disk sample yet; pass a path") {
		t.Fatalf("no sample: %+v", r)
	}
	root := t.TempDir()
	ns, _ := h.p.Nodes(context.Background())
	for _, n := range ns {
		if n.Hostname == "node-s" {
			h.st.PutMetrics(context.Background(), n.ID, time.Now(), gateway.Metrics{Disks: []gateway.Disk{{Path: root, Total: 4 << 30, Used: 1 << 30}}})
		}
	}
	h.mustTool("fleet_storage", map[string]any{}, "node-s (sampled ", "1.0GB used, 3.0GB free of 4.0GB (25%)", "no metrics yet")

	odd := filepath.Join(root, "-a b; $(touch pwned) 'q'")
	os.Mkdir(odd, 0o755)
	os.WriteFile(filepath.Join(odd, "f"), make([]byte, 3<<20), 0o644)
	os.WriteFile(filepath.Join(odd, "one"), []byte("1"), 0o644)
	os.WriteFile(filepath.Join(root, "small"), make([]byte, 1<<20), 0o644)
	out := h.mustTool("fleet_storage", map[string]any{"node": "node-s"}, "node-s (sampled ", "in all; largest entries:") // the disk's root
	if i, j := strings.Index(out, odd[len(root)+1:]), strings.Index(out, "small"); i < 0 || j < i {
		t.Fatalf("entries not largest first:\n%s", out)
	}
	if r := h.tool("fleet_storage", map[string]any{"node": "node-s", "path": filepath.Join(root, "nope")}); !r.isError {
		t.Fatalf("missing directory: %+v", r)
	}

	admin := httptest.NewServer(h.p.AdminHandler())
	defer admin.Close()
	get := func(method, path, body string, want int, v any) {
		t.Helper()
		req, _ := http.NewRequest(method, admin.URL+path, strings.NewReader(body))
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != want {
			t.Fatalf("%s %s: %v %+v", method, path, err, res)
		}
		defer res.Body.Close()
		json.NewDecoder(res.Body).Decode(v)
	}
	var du plane.DirUsage
	b, _ := json.Marshal(map[string]string{"path": odd})
	get("POST", "/admin/nodes/node-s/storage", string(b), 200, &du)
	if len(du.Entries) != 2 || du.Entries[0].Name != "f" || du.Entries[1].Name != "one" || du.Total < 3<<20+1 || du.Partial {
		t.Fatalf("admin storage %+v", du)
	}
	if _, err := os.Stat(filepath.Join(odd, "pwned")); err == nil {
		t.Fatal("the path ran as a command")
	}
	var nodes []plane.NodeDisks
	get("GET", "/admin/storage", "", 200, &nodes)
	if len(nodes) != 2 || len(nodes[0].Disks) == 0 || nodes[0].Stale || nodes[1].ID != old.NodeID || !nodes[1].Stale || len(nodes[1].Disks) != 0 {
		t.Fatalf("admin fleet storage %+v", nodes)
	}
	get("POST", "/admin/nodes/node-s/storage", `{"path":"secret://x"}`, 400, &du)
	get("POST", "/admin/nodes/node-s/storage", `{"path":"`+strings.Repeat("a", 4097)+`"}`, 400, &du)
	get("POST", "/admin/nodes/"+old.NodeID+"/storage", `{}`, 503, &du)

	// A node older than beta.6 does not know the call: the answer and the
	// audit log say to update it.
	h.dev.set("ts-3")
	h.startNodeWith("node-old", func(c *node.Client) {
		c.Handler = func(context.Context, *node.Call) (any, error) {
			return nil, proto.Errorf(proto.CodeUnsupported, "unknown")
		}
	})
	get("POST", "/admin/nodes/node-old/storage", `{"path":"/"}`, 501, &du)
	if es, _ := h.st.Audit(context.Background(), store.AuditQuery{Limit: 1}); len(es) != 1 || !strings.Contains(es[0].Error, "needs fleet-node v0.1.0-beta.6") {
		t.Fatalf("audit %+v", es)
	}
}

// Automatic scans, once switched on, scan each disk of an online node and
// again at the set interval, retry one an on-demand scan displaced, and end at
// the switch, which keeps the interval.
func TestAutoScan(t *testing.T) {
	plane.SetAutoScanTick(t, 10*time.Millisecond)
	var skew atomic.Int64
	now := func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	file := filepath.Join(t.TempDir(), "auto-scan.json")
	h := startHarness(t, plane.Config{Now: now, AutoScanPath: file}, false)
	var calls, stopped atomic.Int32
	resume := make(chan struct{})
	h.startNodeWith("node-s", func(c *node.Client) {
		c.Handler = func(ctx context.Context, call *node.Call) (any, error) {
			var req tools.StorageRequest
			if call.Decode(&req); !req.Auto || req.Elevate {
				t.Errorf("request %+v", req)
			}
			switch calls.Add(1) {
			case 2:
				return nil, proto.Errorf(proto.CodeUnavailable, "displaced")
			case 4, 5:
				select {
				case <-resume:
				case <-ctx.Done():
				}
			case 6:
				<-ctx.Done()
				stopped.Add(1)
			}
			return tools.StorageResult{Path: "/real" + req.Path, Total: 7}, nil
		}
	})
	id := mustNodeID(t, h, "node-s")
	a, b := gateway.Disk{Path: "/a", Total: 4, Used: 2}, gateway.Disk{Path: "/b", Total: 4, Used: 1}
	sampled := func(ds ...gateway.Disk) {
		h.st.PutMetrics(context.Background(), id, now(), gateway.Metrics{Disks: ds})
	}
	sampled(a, b)
	admin := h.p.AdminHandler()
	do := func(method, path, body string, code int, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		admin.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
	}
	do("GET", "/admin/nodes/node-s/storage", "", 200, "[]")
	do("PUT", "/admin/storage/auto", `{"enabled":true,"every_minutes":5}`, 400, "30, 60, 360 or 1440")
	do("PUT", "/admin/storage/auto", `{}`, 400, "30, 60, 360 or 1440")
	do("GET", "/admin/plane", "", 200, `"auto_scan":{"enabled":false,"every_minutes":60}`)
	do("PUT", "/admin/storage/auto", `{"enabled":true,"every_minutes":60}`, 200, `{"enabled":true,"every_minutes":60}`)
	do("PUT", "/admin/storage/auto", `{"enabled":true,"every_minutes":60}`, 200, "")
	var scans []plane.AutoScan
	results := func() []plane.AutoScan {
		w := httptest.NewRecorder()
		admin.ServeHTTP(w, httptest.NewRequest("GET", "/admin/nodes/node-s/storage", nil))
		scans = nil
		json.Unmarshal(w.Body.Bytes(), &scans)
		return scans
	}
	waitFor(t, "both disks", func() bool { return len(results()) == 2 })
	if scans[0].Disk != "/a" || scans[1].Path != "/real/b" || scans[1].Entries == nil || calls.Load() != 3 {
		t.Fatalf("%d calls, results %+v", calls.Load(), scans)
	}

	stays := func(n int32) {
		t.Helper()
		time.Sleep(50 * time.Millisecond) // a few ticks
		if got := calls.Load(); got != n {
			t.Fatalf("%d calls, want %d", got, n)
		}
	}
	skew.Store(int64(59 * time.Minute))
	sampled(a, b)
	stays(3)
	do("PUT", "/admin/storage/auto", `{"every_minutes":30}`, 200, `{"enabled":true,"every_minutes":30}`)
	waitFor(t, "a scan at the shorter interval", func() bool { return calls.Load() == 4 })
	// Raised during the first disk's scan, the interval holds for the second.
	do("PUT", "/admin/storage/auto", `{"enabled":true,"every_minutes":60}`, 200, "")
	resume <- struct{}{}
	stays(4)
	// A disk unmounted during the scan of the other is not scanned.
	skew.Store(int64(2 * time.Hour))
	sampled(a, b)
	waitFor(t, "a scan an hour later", func() bool { return calls.Load() == 5 })
	sampled(b)
	resume <- struct{}{}
	stays(5)
	sampled(a, b)
	waitFor(t, "the remounted disk's scan", func() bool { return calls.Load() == 6 })
	do("PUT", "/admin/storage/auto", `{"every_minutes":30}`, 200, "")
	do("PUT", "/admin/storage/auto", `{"enabled":false}`, 200, `{"enabled":false,"every_minutes":30}`)
	waitFor(t, "the running scan to stop", func() bool { return stopped.Load() == 1 })
	if len(results()) != 2 || !scans[1].At.After(scans[0].At) {
		t.Fatalf("results after switching off %+v", scans)
	}
	if es, _ := h.st.Audit(context.Background(), store.AuditQuery{}); len(es) != 5 || es[0].Command != "automatic storage scans off, every 30 minutes" {
		t.Fatalf("audit %+v", es)
	}
	if err := h.p.Revoke(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	do("GET", "/admin/nodes/node-s/storage", "", 404, "")

	for _, on := range []bool{false, true} {
		h.stop()
		h.start()
		if got := h.p.Info().AutoScan; got != (plane.AutoScanSetting{Enabled: on, EveryMinutes: 30}) {
			t.Fatalf("after a restart %+v", got)
		}
		admin = h.p.AdminHandler()
		do("PUT", "/admin/storage/auto", `{"enabled":true,"every_minutes":30}`, 200, "")
	}
}

func TestMCPOverHTTP(t *testing.T) {
	h := newHarness(t)
	srv := httptest.NewServer(h.p.Handler())
	defer srv.Close()
	post := func(token string) (*http.Response, string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+plane.MCPPath,
			bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fleet_machines","arguments":{}}}`))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, string(b)
	}
	if res, _ := post(""); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d", res.StatusCode)
	}
	if res, _ := post("fleet_mt_wrong"); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", res.StatusCode)
	}
	tok, err := h.p.IssueMCPToken(context.Background(), "codex")
	if err != nil {
		t.Fatal(err)
	}
	res, body := post(tok.Token)
	if res.StatusCode != 200 || !strings.Contains(body, "No nodes are paired") {
		t.Fatalf("with token: %d %s", res.StatusCode, body)
	}
	entries, _ := h.st.Audit(context.Background(), store.AuditQuery{})
	if len(entries) != 1 || entries[0].Via != "token:codex" || entries[0].Tool != "fleet.machines" {
		t.Fatalf("audit: %+v", entries)
	}
	if err := h.st.DeleteMCPToken(context.Background(), tok.ID); err != nil {
		t.Fatal(err)
	}
	if res, _ := post(tok.Token); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token: %d", res.StatusCode)
	}
}

// TestMCPBridge starts the bridge before the plane opens its socket, as an
// agent started at login may.
func TestMCPBridge(t *testing.T) {
	h := newHarness(t)
	sock := shortSocket(t)
	const list = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	const call = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"fleet_machines"}}`
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" + list + "\n")
	var out bytes.Buffer
	done := make(chan error, 1)
	bridge := plane.MCPBridge(sock)
	go func() { done <- mcpRelay(context.Background(), in, &out, bridge) }()
	if err := recv(t, done); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if want := string(h.p.MCP().Handle(context.Background(), []byte(list))); len(lines) != 2 ||
		!slices.Contains(lines, want) || !strings.Contains(out.String(), `"protocolVersion"`) {
		t.Fatalf("bridge output:\n%s", out.String())
	}

	// A tool call waits for the plane.
	called := make(chan string, 1)
	go func() {
		res, err := bridge(context.Background(), []byte(call))
		called <- fmt.Sprintf("%s %v", res, err)
	}()
	time.Sleep(300 * time.Millisecond)
	ln, err := plane.ListenAdmin(sock)
	if err != nil {
		t.Skipf("unix sockets unavailable: %v", err)
	}
	srv := &http.Server{Handler: h.p.AdminHandler()}
	srv.SetKeepAlivesEnabled(false) // so the probe below dials afresh
	go srv.Serve(ln)
	defer srv.Close()
	if res := recv(t, called); !strings.Contains(res, "No nodes are paired") {
		t.Fatalf("call during start: %s", res)
	}

	// Once reached, a plane that goes away fails at once, without the wait.
	srv.Close()
	start := time.Now()
	if _, err := bridge(context.Background(), []byte(call)); time.Since(start) > 5*time.Second || !strings.Contains(fmt.Sprint(err), "dial unix") {
		t.Fatalf("plane gone after %v: %v", time.Since(start), err)
	}

	// With no plane listening, tool calls get a JSON-RPC error, not silence.
	plane.SetMCPBridgeWait(t, 300*time.Millisecond)
	out.Reset()
	in = strings.NewReader(call + "\n")
	mcpRelay(context.Background(), in, &out, plane.MCPBridge(sock+".gone"))
	if !strings.Contains(out.String(), `"id":3`) || !strings.Contains(out.String(), "fleet plane serve") {
		t.Fatalf("unreachable plane: %s", out.String())
	}
}

// TestExecCancelReachesNode cancels a running fleet_exec from each MCP
// transport. The cancel must reach the node as KindCancel (the call's
// context ends while the session stays up) and kill the command, leaving
// no process, runner job or pending plane call behind. A child touches
// "child" childDelay after it starts and the shell then touches "marker",
// so either file appearing means the command outlived the cancel.
func TestExecCancelReachesNode(t *testing.T) {
	posixOnly(t)
	const childDelay = 2 * time.Second
	const exec = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fleet_exec",` +
		`"arguments":{"node":"node-c","command":"(sleep 2; touch child) & touch started; wait; touch marker"}}}`
	const cancelled = `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`
	httpServer := func(t *testing.T, h *harness) (string, string) {
		srv := httptest.NewServer(h.p.Handler())
		t.Cleanup(srv.Close)
		tok, err := h.p.IssueMCPToken(context.Background(), "t")
		if err != nil {
			t.Fatal(err)
		}
		return srv.URL + plane.MCPPath, tok.Token
	}
	for _, tc := range []struct {
		name string
		// cancel sends exec, calls running once the command has started,
		// then cancels the call.
		cancel func(t *testing.T, h *harness, running func())
	}{
		{"stdio notifications/cancelled", func(t *testing.T, h *harness, running func()) {
			sock := shortSocket(t)
			ln, err := plane.ListenAdmin(sock)
			if err != nil {
				t.Skipf("unix sockets unavailable: %v", err)
			}
			srv := &http.Server{Handler: h.p.AdminHandler()}
			go srv.Serve(ln)
			defer srv.Close()
			in, inW := io.Pipe()
			var out bytes.Buffer
			done := make(chan error, 1)
			go func() { done <- mcpRelay(context.Background(), in, &out, plane.MCPBridge(sock)) }()
			io.WriteString(inW, exec+"\n")
			running()
			io.WriteString(inW, cancelled+"\n")
			inW.Close()
			if err := recv(t, done); err != nil || out.Len() != 0 {
				t.Fatalf("relay: %v, answered %q", err, out.String())
			}
		}},
		{"http disconnect", func(t *testing.T, h *harness, running func()) {
			url, tok := httpServer(t, h)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { _, _, err := mcpPost(ctx, url, tok, "", exec); done <- err }()
			running()
			cancel()
			if err := recv(t, done); !errors.Is(err, context.Canceled) {
				t.Fatalf("aborted POST: %v", err)
			}
		}},
		{"http notifications/cancelled", func(t *testing.T, h *harness, running func()) {
			url, tok := httpServer(t, h)
			ctx := context.Background()
			res, _, err := mcpPost(ctx, url, tok, "", `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{}}`)
			if err != nil {
				t.Fatalf("initialize: %v", err)
			}
			sid := res.Header.Get("Mcp-Session-Id")
			if sid == "" {
				t.Fatal("initialize: no session")
			}
			done := make(chan string, 1)
			go func() { _, body, _ := mcpPost(ctx, url, tok, sid, exec); done <- body }()
			running()
			if res, _, err := mcpPost(ctx, url, tok, sid, cancelled); err != nil || res.StatusCode != http.StatusAccepted {
				t.Fatalf("cancel: %v %v", err, res)
			}
			if body := recv(t, done); !strings.Contains(body, `"text":"cancelled"`) || !strings.Contains(body, `"isError":true`) {
				t.Fatalf("cancelled call answered: %s", body)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			var connects atomic.Int32
			ended := make(chan error, 1)
			ws := h.startNodeWith("node-c", func(c *node.Client) {
				c.OnConnect = func(*node.Session) { connects.Add(1) }
				inner := c.Handler
				c.Handler = func(ctx context.Context, call *node.Call) (any, error) {
					v, err := inner(ctx, call)
					if call.Method == tools.Exec {
						ended <- ctx.Err()
					}
					return v, err
				}
			})
			ns, _ := h.p.Nodes(context.Background())
			pending := h.p.PendingCalls(ns[0].ID)
			var started time.Time // the child was forked before this
			tc.cancel(t, h, func() {
				waitFor(t, "the command to start", func() bool { return exists(filepath.Join(ws, "started")) })
				started = time.Now()
			})
			if err := recv(t, ended); !errors.Is(err, context.Canceled) {
				t.Fatalf("node call ended with %v, want cancelled", err)
			}
			waitFor(t, "no pending plane calls", func() bool { return pending() == 0 })
			h.mustTool("fleet_job", map[string]any{"node": "node-c", "action": "list"}, "No jobs on node-c.")
			if n := connects.Load(); n != 1 {
				t.Fatalf("node connected %d times; the cancel must not drop the session", n)
			}
			time.Sleep(time.Until(started.Add(childDelay + 500*time.Millisecond)))
			for _, f := range []string{"child", "marker"} {
				if exists(filepath.Join(ws, f)) {
					t.Fatalf("%s appeared: the command survived the cancel", f)
				}
			}
		})
	}
}

// mcpPost posts one JSON-RPC message to url with the bearer token and,
// if set, the MCP session.
func mcpPost(ctx context.Context, url, tok, sid, msg string) (*http.Response, string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(msg))
	req.Header.Set("Authorization", "Bearer "+tok)
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return res, string(b), err
}

func shortSocket(t *testing.T) string {
	// Unix socket paths are limited to about 100 bytes; t.TempDir is long
	// on macOS.
	dir, err := os.MkdirTemp("", "fp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return fmt.Sprintf("%s/a.sock", dir)
}

var mcpRelay = mcp.Relay

// TestRunnerBadParams sends each runner method a payload that cannot decode,
// and one unknown method: each is refused before the runner does anything.
func TestRunnerBadParams(t *testing.T) {
	h := newHarness(t)
	ws := h.startNode("node-b")
	ns, _ := h.p.Nodes(context.Background())
	for _, m := range []string{tools.Exec, tools.Job, tools.Shell, tools.Snapshot, tools.Read, tools.Write,
		tools.Ls, tools.Sync, tools.Download} {
		err := h.p.Call(context.Background(), ns[0].ID, m, json.RawMessage(`[1]`), nil, nil, nil)
		var pe *proto.Error
		if !errors.As(err, &pe) || pe.Code != proto.CodeBadRequest ||
			!strings.HasPrefix(pe.Message, "bad "+m+" parameters: json: cannot unmarshal array into Go value of type tools.") {
			t.Errorf("%s: %v", m, err)
		}
	}
	err := h.p.Call(context.Background(), ns[0].ID, "nope", nil, nil, nil, nil)
	var pe *proto.Error
	if !errors.As(err, &pe) || pe.Code != proto.CodeUnsupported || pe.Message != `method "nope" not implemented by this node` {
		t.Errorf("unknown method: %v", err)
	}
	if ents, _ := os.ReadDir(ws); len(ents) != 0 {
		t.Errorf("workspace touched: %v", ents)
	}
}

var update = flag.Bool("update", false, "rewrite golden files")

// TestToolsListGolden pins the tools/list output, schemas included, byte for byte.
func TestToolsListGolden(t *testing.T) {
	h := newHarness(t)
	raw := h.p.MCP().Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	var got bytes.Buffer
	if err := json.Indent(&got, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	const golden = "testdata/tools_list.golden.json"
	if *update {
		os.MkdirAll("testdata", 0o755)
		os.WriteFile(golden, got.Bytes(), 0o644)
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("tools/list differs from %s (rerun with -update if intended):\n%s", golden, got.String())
	}
}

// fleet_exec_many writes one audit row per node, and a secret value is
// redacted from the reply and from every row, the offline node's included.
func TestExecManyAuditFanOut(t *testing.T) {
	posixOnly(t)
	h := newHarness(t)
	h.startNode("node-a")
	h.dev.set("ts-2")
	_, off := h.pair() // paired, never connected
	ctx := context.Background()
	ns, _ := h.p.Nodes(ctx)
	offHost := ""
	for _, n := range ns {
		if n.ID == off.NodeID && !n.Online {
			offHost = n.Hostname
		}
	}
	if offHost == "" {
		t.Fatalf("no offline node with a hostname: %+v", ns)
	}
	const value = "hunter2-very-secret"
	if err := h.p.SetSecret(ctx, "api", []byte(value), []string{"*"}); err != nil {
		t.Fatal(err)
	}
	r := h.tool("fleet_exec_many", map[string]any{"nodes": []string{"all"},
		"command": `echo "out ` + value + `"; echo "err ` + value + `" >&2`})
	if r.isError || strings.Contains(r.text, value) ||
		!strings.Contains(r.text, "2 node(s), 1 succeeded, 1 failed") ||
		!strings.Contains(r.text, "out [redacted secret://api]") ||
		!strings.Contains(r.text, "[stderr]\nerr [redacted secret://api]") ||
		!strings.Contains(r.text, "=== node-a ===") ||
		!strings.Contains(r.text, "=== "+offHost+" ===\nerror: offline\n") {
		t.Fatalf("reply:\n%s", r.text)
	}
	entries, err := h.st.Audit(ctx, store.AuditQuery{Limit: 10})
	if err != nil || len(entries) != 2 {
		t.Fatalf("audit %d entries (%v): %+v", len(entries), err, entries)
	}
	rows := map[string]store.AuditEntry{}
	for _, e := range entries {
		if e.Tool != "fleet.exec_many" || strings.Contains(e.Command+e.Error, value) ||
			!strings.Contains(e.Command, "out [redacted secret://api]") {
			t.Fatalf("row: %+v", e)
		}
		rows[e.NodeID] = e
	}
	if a := rows[mustNodeID(t, h, "node-a")]; a.Hostname != "node-a" || a.ExitCode == nil || *a.ExitCode != 0 || a.Error != "" {
		t.Fatalf("online row: %+v", a)
	}
	if o := rows[off.NodeID]; o.Error != "offline" || o.ExitCode != nil || o.Hostname != offHost {
		t.Fatalf("offline row: %+v", o)
	}
}
