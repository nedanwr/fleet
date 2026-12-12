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
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/runner"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/tools"
)

// TestMain lets the test binary stand in for the node binary's hidden
// env-dump command, which the runner's shell wrapper calls.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == runner.EnvDumpCommand {
		os.Exit(runner.EnvDump(os.Args[2:]))
	}
	os.Exit(m.Run())
}

// startNode pairs a node that serves the runner's tools, waits until the
// plane has its profile, and returns the node's workspace.
func (h *harness) startNode(hostname string) string {
	h.t.Helper()
	st, cfg := h.pair()
	r := runner.New(runner.Options{Workspace: h.t.TempDir(), Logger: quietLogger()})
	c := h.client(st)
	c.Handler = r.Handle
	c.Profile = func() gateway.Profile {
		p := gateway.Profile{Hostname: hostname, OS: runtime.GOOS, Arch: runtime.GOARCH, RunAs: "tester",
			Toolchains: map[string]string{"go": "1.27.4"}}
		r.Decorate(&p)
		return p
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
	out := h.p.MCP().Handle(plane.WithVia(ctx, "test"), b)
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
	out = h.mustTool("fleet_exec", map[string]any{"node": "node-a", "command": "sleep 0.3; echo bg-done", "background": true}, "still running")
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
		if e.Via != "test" {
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

func TestMCPBridge(t *testing.T) {
	h := newHarness(t)
	sock := shortSocket(t)
	ln, err := plane.ListenAdmin(sock)
	if err != nil {
		t.Skipf("unix sockets unavailable: %v", err)
	}
	srv := &http.Server{Handler: h.p.AdminHandler()}
	go srv.Serve(ln)
	defer srv.Close()

	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n")
	var out bytes.Buffer
	if err := mcpRelay(context.Background(), in, &out, plane.MCPBridge(sock)); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(out.String(), `"fleet_exec"`) || !strings.Contains(out.String(), `"protocolVersion"`) {
		t.Fatalf("bridge output:\n%s", out.String())
	}

	// With no plane listening, requests get a JSON-RPC error, not silence.
	out.Reset()
	in = strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"ping"}` + "\n")
	mcpRelay(context.Background(), in, &out, plane.MCPBridge(sock+".gone"))
	if !strings.Contains(out.String(), `"id":7`) || !strings.Contains(out.String(), "fleet plane serve") {
		t.Fatalf("unreachable plane: %s", out.String())
	}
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
