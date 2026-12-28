package plane_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/release/fetch"
	"github.com/nedanwr/fleet/internal/store"
)

func newHarnessWith(t *testing.T, extra plane.Config) *harness { return startHarness(t, extra, true) }

func get(t *testing.T, url string) (int, string, http.Header) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

func TestInstallEndpoints(t *testing.T) {
	bins := t.TempDir()
	os.WriteFile(filepath.Join(bins, "fleet-node_linux_arm64"), []byte("linux-arm64-binary"), 0o755)
	os.MkdirAll(filepath.Join(bins, "windows_amd64"), 0o755)
	os.WriteFile(filepath.Join(bins, "windows_amd64", "fleet-node.exe"), []byte("windows-binary"), 0o755)
	h := newHarnessWith(t, plane.Config{Binaries: plane.Binaries{Dirs: []string{bins}}})

	code, body, _ := get(t, h.url()+"/install")
	if code != 200 || !strings.Contains(body, "PLANE='"+h.url()+"'") || !strings.Contains(body, `install --plane "$PLANE" "$@"`) {
		t.Fatalf("install script: %d\n%s", code, body)
	}
	code, body, _ = get(t, h.url()+"/install.ps1")
	if code != 200 || !strings.Contains(body, "$Plane = '"+h.url()+"'") || !strings.Contains(body, "[string]$Token") {
		t.Fatalf("PowerShell script: %d\n%s", code, body)
	}
	if code, body, _ = get(t, h.url()+"/dl/fleet-node/linux/arm64"); code != 200 || body != "linux-arm64-binary" {
		t.Fatalf("linux download: %d %q", code, body)
	}
	code, body, hdr := get(t, h.url()+"/dl/fleet-node/windows/amd64")
	if code != 200 || body != "windows-binary" || !strings.Contains(hdr.Get("Content-Disposition"), "fleet-node.exe") {
		t.Fatalf("windows download: %d %q %v", code, body, hdr)
	}
	if code, _, _ = get(t, h.url()+"/dl/fleet-node/darwin/amd64"); code != 404 {
		t.Fatalf("missing binary: %d", code)
	}
	if code, _, _ = get(t, h.url()+"/dl/fleet-node/plan9/386"); code != 404 {
		t.Fatalf("unsupported platform: %d", code)
	}

	// A join token comes with both install commands.
	srv := httptest.NewServer(h.p.AdminHandler())
	defer srv.Close()
	res, err := http.Post(srv.URL+"/admin/tokens", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var tok plane.TokenResponse
	json.NewDecoder(res.Body).Decode(&tok)
	res.Body.Close()
	if tok.Install == nil || tok.Install.Shell != fmt.Sprintf("curl -fsSL %s/install | sh -s -- --token %s", h.url(), tok.Token) ||
		!strings.Contains(tok.Install.PowerShell, "install.ps1))) -Token "+tok.Token) {
		t.Fatalf("install commands: %+v", tok.Install)
	}
}

// fakeSSH plays a Linux machine reached over SSH: it answers uname, accepts
// the binary, and for the install command pairs and starts a node the way
// 'fleet-node install' would.
type fakeSSH struct {
	h        *harness
	uname    string
	mu       sync.Mutex
	copied   []string
	commands []string
	stop     []func()
}

var tokenRE = regexp.MustCompile(`fleet_jt_[a-z0-9]+`)

func (f *fakeSSH) Run(ctx context.Context, target, command string, out io.Writer) error {
	f.mu.Lock()
	f.commands = append(f.commands, command)
	f.mu.Unlock()
	switch {
	case target == "unreachable":
		fmt.Fprintln(out, "ssh: connect to host unreachable port 22: Connection refused")
		return errors.New("exit status 255")
	case command == "uname -sm":
		fmt.Fprintln(out, f.uname)
		return nil
	case strings.Contains(command, "install"):
		tok := tokenRE.FindString(command)
		fmt.Fprintf(out, "==> Pairing (token %s)\n", tok)
		st := newState(f.h.t)
		if _, err := node.Pair(ctx, st, f.h.url(), tok, nil); err != nil {
			fmt.Fprintln(out, err)
			return errors.New("exit status 1")
		}
		c := f.h.client(st)
		c.Profile = func() gateway.Profile { return gateway.Profile{Hostname: target, OS: "linux", Arch: "amd64"} }
		cctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { c.Run(cctx); close(done) }()
		f.mu.Lock()
		f.stop = append(f.stop, func() { cancel(); <-done })
		f.mu.Unlock()
		return nil
	}
	return fmt.Errorf("unexpected command %q", command)
}

func (f *fakeSSH) Copy(_ context.Context, target, local, remote string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.copied = append(f.copied, target+":"+remote+" <- "+filepath.Base(local))
	return nil
}

func (f *fakeSSH) close() {
	for _, s := range f.stop {
		s()
	}
}

func waitInstall(t *testing.T, p *plane.Plane, id string) plane.InstallJob {
	t.Helper()
	var job plane.InstallJob
	waitFor(t, "install "+id, func() bool {
		job, _ = p.Install(id)
		return job.State != plane.InstallRunning
	})
	return job
}

func TestPushInstall(t *testing.T) {
	bins := t.TempDir()
	os.WriteFile(filepath.Join(bins, "fleet-node_linux_amd64"), []byte("bin"), 0o755)
	ssh := &fakeSSH{uname: "Linux x86_64"}
	h := newHarnessWith(t, plane.Config{Binaries: plane.Binaries{Dirs: []string{bins}}, SSH: ssh})
	ssh.h = h
	defer ssh.close()

	job, err := h.p.StartInstall(plane.InstallRequest{Target: "root@vps1", RunAs: "builder", Elevation: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitInstall(t, h.p, job.ID)
	if job.State != plane.InstallDone || job.NodeID == "" || job.OS != "linux" || job.Arch != "amd64" {
		t.Fatalf("job: %+v", job)
	}
	if !h.p.Online(job.NodeID) {
		t.Fatal("installed node is not online")
	}
	if tokenRE.MatchString(job.Log) {
		t.Fatalf("join token shown in the log:\n%s", job.Log)
	}
	if len(ssh.copied) != 1 || ssh.copied[0] != "root@vps1:.fleet-node-install <- fleet-node_linux_amd64" {
		t.Fatalf("copied: %v", ssh.copied)
	}
	cmd := ssh.commands[len(ssh.commands)-1]
	for _, want := range []string{"sh -c ", "sudo -n", "--run-as", "builder", "--elevation", "approve", "--yes", h.url()} {
		if !strings.Contains(cmd, want) {
			t.Errorf("install command lacks %q:\n%s", want, cmd)
		}
	}
	if list := h.p.Installs(); len(list) != 1 || list[0].ID != job.ID || list[0].Log != "" {
		t.Fatalf("Installs: %+v", list)
	}

	// Failures are reported, not hung on.
	job, _ = h.p.StartInstall(plane.InstallRequest{Target: "unreachable"})
	if job = waitInstall(t, h.p, job.ID); job.State != plane.InstallFailed || !strings.Contains(job.Error, "cannot reach") {
		t.Fatalf("unreachable: %+v", job)
	}
	ssh.uname = "Linux riscv64"
	job, _ = h.p.StartInstall(plane.InstallRequest{Target: "board"})
	if job = waitInstall(t, h.p, job.ID); job.State != plane.InstallFailed || !strings.Contains(job.Error, "unsupported") {
		t.Fatalf("unsupported arch: %+v", job)
	}
	for _, bad := range []plane.InstallRequest{{Target: "-oProxyCommand=x"}, {Target: "a b"}, {Target: "ok", RunAs: "a;b"}, {Target: "ok", Elevation: "maybe"}} {
		if _, err := h.p.StartInstall(bad); err == nil {
			t.Errorf("StartInstall(%+v) accepted", bad)
		}
	}
}

func TestLocalNode(t *testing.T) {
	h := newHarnessWith(t, plane.Config{})
	dir := filepath.Join(t.TempDir(), "local-node")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.p.StartLocalNode(ctx, dir); err != nil {
		t.Fatal(err)
	}
	id := h.p.LocalNodeID()
	if id == "" {
		t.Fatal("no local node ID")
	}
	waitFor(t, "local node online", func() bool { return h.p.Online(id) })
	host, _ := os.Hostname()
	nodes, _ := h.p.Nodes(ctx)
	if len(nodes) != 1 || !strings.HasPrefix(nodes[0].TailscaleID, "local:") || nodes[0].Hostname != host {
		t.Fatalf("nodes: %+v", nodes)
	}
	// Agents can use it like any node.
	if host == "" {
		t.Skip("this machine has no hostname")
	}
	// The other nodes' names start with this machine's but differ from it;
	// namesake differs only in case and suffix.
	name, _, _ := strings.Cut(host, ".")
	other, twin, namesake := name+"-other", name+"-twin", strings.ToUpper(name)+"."+host
	long := "echo 'hi from local'; seq 1 20000" // trimmed, so it gets a handle
	if runtime.GOOS == "windows" {
		long = "echo 'hi from local'; 1..20000"
	}
	got := h.mustTool("fleet_exec", map[string]any{"node": id, "command": long})
	if !strings.Contains(got, "hi from local") {
		t.Fatalf("exec on the local node: %s", got)
	}
	handle := match(t, handleRE, got)
	// A remote token may use other nodes, but not this one, not even in "all".
	h.startNode(other)
	// The local node has the built-in tag "plane". The dashboard sends it back
	// unstored; one stored on another node (an old database) is ignored,
	// except by secret scopes, which keep matching stored tags.
	if h.st.SetTags(ctx, mustNodeID(t, h, other), []string{"plane"}) != nil || h.p.SetSecret(ctx, "old", []byte("tagged-value"), []string{"tag:plane"}) != nil {
		t.Fatal("storing tag plane")
	}
	h.mustTool("fleet_secrets_list", map[string]any{"node": other}, "secret://old")
	h.mustTool("fleet_secrets_list", map[string]any{"node": id}, "No secrets")
	rec := httptest.NewRecorder()
	h.p.AdminHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/nodes/"+id+"/tags", strings.NewReader(`{"tags":["plane","gpu"]}`)))
	if n, _ := h.st.Node(ctx, id); rec.Code != 200 || strings.Join(n.Tags, ",") != "gpu" {
		t.Fatalf("saving the local node's tags: %d %s, stored %v", rec.Code, rec.Body, n.Tags)
	}
	if got := h.mustTool("fleet_machines", map[string]any{"tag": "plane"}, "tags: plane, gpu"); strings.Contains(got, other) {
		t.Fatalf("tag plane lists another node: %s", got)
	}
	h.mustTool("fleet_exec_many", map[string]any{"nodes": []string{"tag:plane"}, "command": "echo hi"}, "1 node(s)", "=== "+host)
	remote := func(name string, args any) string {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args}})
		return string(h.p.MCP().Handle(plane.WithVia(ctx, "token:laptop"), b))
	}
	for _, args := range []map[string]any{{"node": id}, {"node": host}, {"nodes": []string{"all"}}, {"nodes": []string{"tag:plane"}}} {
		args["command"] = "echo hi from local"
		tool := map[bool]string{true: "fleet_exec_many", false: "fleet_exec"}[args["nodes"] != nil]
		if got := remote(tool, args); !strings.Contains(got, "remote MCP tokens cannot use") {
			t.Fatalf("remote %s %v: %s", tool, args, got)
		}
	}
	for _, args := range []map[string]any{{"from": id, "to": other}, {"from": other, "to": host}} {
		args["path"], args["dest"] = "f", "f"
		if got := remote("fleet_copy", args); !strings.Contains(got, "remote MCP tokens cannot use") {
			t.Fatalf("remote fleet_copy %v: %s", args, got)
		}
	}
	if got := remote("fleet_exec", map[string]any{"node": other, "command": "echo 'hi from other'"}); !strings.Contains(got, "hi from other") {
		t.Fatalf("remote exec on another node: %s", got)
	}
	if got := remote("fleet_storage", map[string]any{}); !strings.Contains(got, other) || strings.Contains(strings.ReplaceAll(got, other, ""), host) {
		t.Fatalf("remote fleet storage shows the plane's machine: %s", got)
	}
	// Nor one the plane judges to run on its machine, by tailnet address
	// (none counts as ours) or hostname, or cannot judge yet; a local agent may.
	var own netip.Addr
	ifs, _ := net.InterfaceAddrs()
	for _, ia := range ifs {
		if n, ok := ia.(*net.IPNet); ok && n.IP.To4() != nil {
			own, _ = netip.AddrFromSlice(n.IP.To4())
		}
	}
	for n, addrs := range map[string][]netip.Addr{twin: {own}, twin + "-mapped": {netip.AddrFrom16(own.As16())}, twin + "-silent": {}} {
		h.dev.set("ts-" + n)
		h.dev.addrs.Store(addrs)
		h.startNode(n)
	}
	h.dev.addrs.Store(elsewhere)
	h.dev.set("ts-namesake")
	h.startNode(namesake)
	h.dev.set("ts-unseen")
	_, unseen := h.pair() // it reports this machine's hostname, like the local node
	if got := h.tool("fleet_context", map[string]any{"node": host}).text; !strings.Contains(got, "use a node ID: ") || !strings.Contains(got, id) || !strings.Contains(got, unseen.NodeID) {
		t.Fatalf("shared hostname: %s", got)
	}
	for ref, want := range map[string]string{twin: "runs on the plane's own", twin + "-mapped": "runs on the plane's own",
		twin + "-silent": "runs on the plane's own", namesake: "runs on the plane's own", unseen.NodeID: "has not connected"} {
		if got := remote("fleet_context", map[string]any{"node": ref}); !strings.Contains(got, want) {
			t.Fatalf("remote context on %s: %s", ref, got)
		}
		if ref != unseen.NodeID {
			h.mustTool("fleet_exec", map[string]any{"node": ref, "command": "echo hi"}, "hi")
		}
	}
	if got := remote("fleet_output", map[string]any{"handle": handle}); !strings.Contains(got, "cannot use") {
		t.Fatalf("remote output of the local node: %s", got)
	}

	// Revoked, it stops and stays gone on the next start.
	if err := h.p.Revoke(ctx, id); err != nil {
		t.Fatal(err)
	}
	if h.p.LocalNodeID() != "" {
		t.Fatal("local node still running after revoke")
	}
	if err := h.p.StartLocalNode(ctx, dir); err != nil || h.p.LocalNodeID() != "" {
		t.Fatalf("revoked local node restarted: %v", err)
	}
	// Its output stays the local agent's alone once it is revoked.
	if got := remote("fleet_output", map[string]any{"handle": handle}); !strings.Contains(got, "cannot read") {
		t.Fatalf("remote output of the revoked local node: %s", got)
	}
	h.mustTool("fleet_output", map[string]any{"handle": handle}, "hi from local")
}

// A slow reader must block the built-in node's writer, not grow its queue.
func TestBufConnBackpressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		far, near := net.Pipe()
		c := plane.NewBufConn(near)
		defer c.Close()
		var sent atomic.Int64
		done := make(chan error, 1)
		go func() {
			for range 64 { // 4 MiB, well past the limit
				if _, err := c.Write(make([]byte, 64<<10)); err != nil {
					done <- err
					return
				}
				sent.Add(64 << 10)
			}
			done <- nil
		}()
		synctest.Wait()
		before := sent.Load()
		if before < 1<<20 || before > 2<<20 {
			t.Fatalf("queued %d bytes with no reader", before)
		}
		io.ReadFull(far, make([]byte, 512<<10))
		synctest.Wait()
		if sent.Load() <= before {
			t.Fatal("writer did not resume after a read")
		}
		if c.Close(); <-done == nil {
			t.Fatal("blocked write survived Close")
		}
	})
}

func TestLocalNodeIdentityNotReachableFromTailnet(t *testing.T) {
	// A tailnet peer cannot claim the local node's identity: only the
	// in-memory connection carries it.
	h := newHarnessWith(t, plane.Config{})
	h.dev.set("")
	_, err := node.Pair(context.Background(), newState(t), h.url(), h.token(), nil)
	if err == nil || !strings.Contains(err.Error(), "not a tailnet peer") {
		t.Fatalf("pairing from outside the tailnet: %v", err)
	}
}

func TestSetElevationUnsupervised(t *testing.T) {
	h := newHarness(t)
	h.startNode("plain")
	_, err := h.p.SetElevation(plane.WithVia(context.Background(), "cli"), "plain", "off")
	if err == nil || !strings.Contains(err.Error(), "without a supervisor") {
		t.Fatalf("SetElevation on an unsupervised node: %v", err)
	}
	if _, err := h.p.SetElevation(context.Background(), "plain", "sometimes"); err == nil {
		t.Fatal("bad setting accepted")
	}
	entries, _ := h.st.Audit(context.Background(), store.AuditQuery{})
	if len(entries) == 0 || entries[0].Tool != "settings.elevation" || entries[0].Via != "cli" ||
		entries[0].Command != "elevation off" || entries[0].Error != err.Error() {
		t.Fatalf("audit: %+v", entries)
	}
}

func TestDashboard(t *testing.T) {
	// The update check reads releases from a local fixture, not GitHub.
	var lists atomic.Int32
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lists.Add(1)
		io.WriteString(w, "[]")
	}))
	defer gh.Close()
	api, base := fetch.ReleasesAPI, fetch.DownloadBase
	t.Cleanup(func() { fetch.ReleasesAPI, fetch.DownloadBase = api, base })
	fetch.ReleasesAPI, fetch.DownloadBase = gh.URL+"/releases", gh.URL+"/dl/"
	h := newHarness(t)
	ui := fstest.MapFS{
		"index.html":       {Data: []byte("<!doctype html><title>Fleet</title>")},
		"assets/app-1.js":  {Data: []byte("console.log(1)")},
		"assets/app-1.css": {Data: []byte("body{}")},
	}
	srv := httptest.NewServer(h.p.UIHandler(ui))
	defer srv.Close()
	do := func(method, path, host, origin string, uiHeader bool, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if host != "" {
			req.Host = host
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if uiHeader {
			req.Header.Set(plane.UIHeader, "1")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := do("GET", "/", "", "", false, ""); code != 200 || !strings.Contains(body, "<title>Fleet") {
		t.Fatalf("index: %d %s", code, body)
	}
	if code, body := do("GET", "/machines/n-abc", "", "", false, ""); code != 200 || !strings.Contains(body, "<title>Fleet") {
		t.Fatalf("client route: %d %s", code, body)
	}
	if code, _ := do("GET", "/assets/app-1.js", "", "", false, ""); code != 200 {
		t.Fatalf("asset: %d", code)
	}
	if code, _ := do("GET", "/assets/missing.js", "", "", false, ""); code != 404 {
		t.Fatalf("missing asset: %d", code)
	}
	if code, body := do("GET", "/admin/plane", "", "", false, ""); code != 200 || !strings.Contains(body, h.p.ID()) {
		t.Fatalf("plane info: %d %s", code, body)
	}
	// DNS rebinding: a page on evil.example resolving to 127.0.0.1.
	if code, _ := do("GET", "/admin/nodes", "evil.example:7700", "", false, ""); code != 403 {
		t.Fatalf("foreign Host header: %d", code)
	}
	// Cross-site request forgery.
	if code, _ := do("POST", "/admin/tokens", "", "", false, ""); code != 403 {
		t.Fatalf("POST without the UI header: %d", code)
	}
	if code, _ := do("POST", "/admin/tokens", "", "http://evil.example", true, ""); code != 403 {
		t.Fatalf("POST from another origin: %d", code)
	}
	if code, body := do("POST", "/admin/tokens", "", "http://"+strings.TrimPrefix(srv.URL, "http://"), true, ""); code != 200 || !strings.Contains(body, "fleet_jt_") {
		t.Fatalf("POST from the dashboard: %d %s", code, body)
	}
	// A refreshed update check calls GitHub, so it is guarded too; a plain
	// one is not.
	if code, _ := do("GET", "/admin/plane/update?refresh=1", "", "", false, ""); code != 403 {
		t.Fatalf("refresh without the UI header: %d", code)
	}
	if code, _ := do("GET", "/admin/plane/update?refresh=1", "", "http://evil.example", true, ""); code != 403 {
		t.Fatalf("refresh from another origin: %d", code)
	}
	if code, _ := do("GET", "/admin/plane/update", "", "", false, ""); code != 200 || lists.Load() == 0 {
		t.Fatalf("update check: %d, %d fixture lookups", code, lists.Load())
	}
	if code, _ := do("POST", "/mcp", "", "", true, "{}"); code != 404 {
		t.Fatalf("MCP on the dashboard: %d", code)
	}
}

func TestTailnetDashboard(t *testing.T) {
	h := newHarness(t)
	h.dev.set("ts-node")
	h.startNode("plain")
	h.dev.set("ts-laptop")
	const host = "fleet.example.ts.net"
	srv := httptest.NewServer(h.p.TailnetHandler(fstest.MapFS{"index.html": {Data: []byte("<title>Fleet")}}, host))
	defer srv.Close()
	local := httptest.NewServer(h.p.UIHandler(nil))
	defer local.Close()
	socket := httptest.NewServer(h.p.SocketHandler())
	defer socket.Close()
	do := func(method, url, host, origin, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		req.Host = host
		req.Header.Set(plane.UIHeader, "1")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}

	// Unknown: refused everything, told how to allow it.
	if code, body := do("GET", srv.URL+"/", host, "", ""); code != 403 || !strings.Contains(body, "fleet plane dashboard allow ts-laptop") {
		t.Fatalf("unapproved index: %d %s", code, body)
	}
	if code, body := do("GET", srv.URL+"/admin/nodes", host, "", ""); code != 403 || strings.Contains(body, "plain") {
		t.Fatalf("unapproved admin API: %d %s", code, body)
	}
	// The dashboard on localhost lists it as waiting and allows it.
	if code, body := do("GET", local.URL+"/admin/dashboard/pending", "", "", ""); code != 200 || !strings.Contains(body, `"tailscale_id":"ts-laptop"`) {
		t.Fatalf("pending: %d %s", code, body)
	}
	// Not if it signed in as someone else since the owner looked.
	if code, body := do("POST", local.URL+"/admin/dashboard/devices/ts-laptop", "", "", `{"login":"tag:server"}`); code != 409 || !strings.Contains(body, "now signs in as owner@example.com") {
		t.Fatalf("allow under a stale login: %d %s", code, body)
	}
	if _, body := do("GET", local.URL+"/admin/dashboard/devices", "", "", ""); strings.Contains(body, "ts-laptop") {
		t.Fatalf("stale allow granted: %s", body)
	}
	if code, body := do("POST", local.URL+"/admin/dashboard/devices/ts-laptop", "", "", `{"login":"owner@example.com"}`); code != 200 || !strings.Contains(body, "owner@example.com") {
		t.Fatalf("allow: %d %s", code, body)
	}
	if a, _ := h.st.Audit(context.Background(), store.AuditQuery{}); len(a) == 0 || a[0].Via != "dashboard" || a[0].Command != "dashboard allow ts-laptop (dev-ts-laptop)" {
		t.Fatalf("allow audit: %+v", a)
	}
	for _, c := range []struct {
		method, url, host, origin string
		want                      int
	}{
		{"GET", srv.URL + "/", host, "", 200},
		{"GET", srv.URL + "/admin/nodes", "100.64.0.1", "", 403},
		{"GET", srv.URL + "/admin/nodes", "localhost", "", 403},
		{"POST", srv.URL + "/admin/tokens", host, "http://" + host, 403},
		{"POST", srv.URL + "/admin/tokens", host, "https://" + host, 200},
		// Node endpoints answer as before, never with the dashboard.
		{"GET", srv.URL + "/v1/pair", host, "", 405},
		{"POST", srv.URL + "/v1/parts/x/1/0", host, "", 405},
		{"GET", srv.URL + "/dl/fleet-node/%2e%2e/amd64", host, "", 404},
		{"GET", srv.URL + "/dl/fleet-node", host, "", 404},
		{"POST", srv.URL + "/mcp", host, "", 401},
		// A tailnet device may not admit or remove devices, create agent
		// tokens, switch HTTPS, or forge the CLI's audit entries.
		{"POST", srv.URL + "/admin/mcp-tokens", host, "https://" + host, 403},
		{"GET", srv.URL + "/admin/dashboard/devices", host, "", 200},
		{"GET", srv.URL + "/admin/dashboard/pending", host, "", 200},
		{"POST", srv.URL + "/admin/dashboard/devices/ts-other", host, "https://" + host, 403},
		{"DELETE", srv.URL + "/admin/dashboard/devices/ts-laptop", host, "https://" + host, 403},
		{"PUT", srv.URL + "/admin/plane/https", host, "https://" + host, 403},
		{"POST", srv.URL + "/admin/plane/update/audit", host, "https://" + host, 404},
		{"POST", local.URL + "/admin/plane/update/audit", "", "", 404},
		{"GET", socket.URL + "/admin/dashboard/devices", "", "", 200},
	} {
		if code, body := do(c.method, c.url, c.host, c.origin, "{}"); code != c.want {
			t.Errorf("%s %s Host %s Origin %q: %d %s", c.method, c.url, c.host, c.origin, code, body)
		}
	}
	// Actions are audited with who did them.
	do("PUT", srv.URL+"/admin/nodes/plain/elevation", host, "https://"+host, `{"elevation":"off"}`)
	if a, _ := h.st.Audit(context.Background(), store.AuditQuery{}); len(a) == 0 || a[0].Via != "dashboard:owner@example.com/ts-laptop" {
		t.Fatalf("audit: %+v", a)
	}

	// So are agent tokens, without the token; a device may still revoke one.
	var tok plane.MCPTokenResponse
	_, body := do("POST", local.URL+"/admin/mcp-tokens", "", "", `{"name":"laptop"}`)
	json.Unmarshal([]byte(body), &tok)
	if code, body := do("DELETE", srv.URL+"/admin/mcp-tokens/"+tok.ID, host, "https://"+host, ""); code != 204 {
		t.Fatalf("revoke token: %d %s", code, body)
	}
	do("DELETE", srv.URL+"/admin/mcp-tokens/"+tok.ID, host, "https://"+host, "") // gone: no second entry
	if a, _ := h.st.Audit(context.Background(), store.AuditQuery{}); tok.Token == "" ||
		a[0].Via != "dashboard:owner@example.com/ts-laptop" || a[0].Command != "mcp-token revoke "+tok.ID ||
		a[1].Via != "dashboard" || a[1].Command != "mcp-token create laptop ("+tok.ID+")" {
		t.Fatalf("token audit: %+v", a)
	}

	// The approval is the device's alone, and only while it keeps its user.
	h.dev.set("ts-phone")
	if code, _ := do("GET", srv.URL+"/", host, "", ""); code != 403 {
		t.Fatalf("another device of the same user: %d", code)
	}
	h.dev.set("") // WhoIs fails
	if code, _ := do("GET", srv.URL+"/", host, "", ""); code != 403 {
		t.Fatalf("unknown identity: %d", code)
	}
	h.dev.set("ts-laptop")
	h.dev.login.Store("tag:server")
	if code, _ := do("GET", srv.URL+"/", host, "", ""); code != 403 {
		t.Fatalf("retagged device: %d", code)
	}
	// Its old grant stays listed, to revoke; it waits under its new tags.
	_, devices := do("GET", local.URL+"/admin/dashboard/devices", "", "", "")
	_, pending := do("GET", local.URL+"/admin/dashboard/pending", "", "", "")
	if !strings.Contains(devices, `"login":"owner@example.com"`) || !strings.Contains(pending, `"tailscale_id":"ts-laptop","login":"tag:server"`) {
		t.Fatalf("retagged device: devices %s, pending %s", devices, pending)
	}
	// Allowed as it is now (by a racing allow, say): no longer waiting.
	h.st.AllowDashboard(context.Background(), store.DashboardDevice{TailscaleID: "ts-laptop", Login: "tag:server"})
	if _, pending := do("GET", local.URL+"/admin/dashboard/pending", "", "", ""); strings.Contains(pending, "ts-laptop") {
		t.Fatalf("allowed device still pending: %s", pending)
	}
	h.dev.login.Store("")
	// Pairing ends it for good: revoking the node does not restore it.
	h.startNode("laptop")
	if code, body := do("GET", srv.URL+"/admin/plane", host, "", ""); code != 403 || !strings.Contains(body, "is a Fleet node") {
		t.Fatalf("paired device: %d %s", code, body)
	}
	ns, _ := h.p.Nodes(context.Background())
	for _, n := range ns {
		if n.Hostname == "laptop" {
			h.p.Revoke(context.Background(), n.ID)
		}
	}
	if code, body := do("GET", srv.URL+"/", host, "", ""); code != 403 || !strings.Contains(body, "dashboard allow ts-laptop") {
		t.Fatalf("revoked node: %d %s", code, body)
	}

	// The plane's own machine never gets in, even if allowed before: virtual
	// machines and containers there reach the plane as that device.
	var own netip.Addr
	ifs, err := net.InterfaceAddrs()
	for _, ia := range ifs {
		if n, ok := ia.(*net.IPNet); ok && !own.IsValid() {
			own, _ = netip.AddrFromSlice(n.IP)
		}
	}
	if err != nil || !own.IsValid() {
		t.Fatalf("this machine's addresses: %v %v", ifs, err)
	}
	h.dev.set("ts-host")
	h.dev.addrs.Store([]netip.Addr{own})
	h.st.AllowDashboard(context.Background(), store.DashboardDevice{TailscaleID: "ts-host", Login: "owner@example.com"})
	if code, body := do("GET", srv.URL+"/", host, "", ""); code != 403 || !strings.Contains(body, "plane's own machine") {
		t.Fatalf("own machine: %d %s", code, body)
	}
	if _, body := do("GET", local.URL+"/admin/dashboard/pending", "", "", ""); strings.Contains(body, "ts-host") || !strings.Contains(body, "ts-phone") {
		t.Fatalf("pending: %s", body)
	}
	if code, body := do("POST", socket.URL+"/admin/dashboard/devices/ts-host", "", "", ""); code != 403 || !strings.Contains(body, "plane's own machine") {
		t.Fatalf("allow own machine: %d %s", code, body)
	}
}

func TestBinariesFind(t *testing.T) {
	dir := t.TempDir()
	own := "fleet-node"
	if runtime.GOOS == "windows" {
		own += ".exe"
	}
	os.WriteFile(filepath.Join(dir, own), []byte("x"), 0o755)
	b := plane.Binaries{Dirs: []string{filepath.Join(dir, "missing"), dir}}
	if p, err := b.Find(runtime.GOOS, runtime.GOARCH); err != nil || p != filepath.Join(dir, own) {
		t.Fatalf("own platform: %q %v", p, err)
	}
	if _, err := b.Find("linux", "s390x"); err == nil {
		t.Fatal("unsupported platform found")
	}
}

func TestAdminErrors(t *testing.T) {
	h := newHarness(t)
	h.startNode("plain")
	srv := httptest.NewServer(h.p.AdminHandler())
	defer srv.Close()
	do := func(method, path, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	for _, c := range []struct{ method, path, body string }{
		{"DELETE", "/admin/mcp-tokens/nope", `{"error":"no such token"}` + "\n"},
		{"DELETE", "/admin/secrets/NOPE", `{"error":"no such secret"}` + "\n"},
		{"DELETE", "/admin/nodes/nope", `{"error":"no such node"}` + "\n"},
	} {
		if code, body := do(c.method, c.path, ""); code != 404 || body != c.body {
			t.Errorf("%s %s: %d %q", c.method, c.path, code, body)
		}
	}
	if code, body := do("PUT", "/admin/secrets/KEY", `{"value":"value","scope":["*"]}`); code != 204 || body != "" {
		t.Fatalf("set secret: %d %q", code, body)
	}
	if code, body := do("DELETE", "/admin/secrets/KEY", ""); code != 204 || body != "" {
		t.Fatalf("delete secret: %d %q", code, body)
	}
	// Protocol failures carry the message without the code prefix.
	if code, body := do("PUT", "/admin/nodes/plain/elevation", `{"elevation":"off"}`); code != 501 ||
		body != `{"error":"plain runs without a supervisor, so it cannot elevate"}`+"\n" {
		t.Fatalf("elevation: %d %q", code, body)
	}
	if code, body := do("POST", "/admin/nodes/nope/update", ""); code != 404 || strings.Contains(body, "not_found") {
		t.Fatalf("update: %d %q", code, body)
	}
	if code, body := do("PUT", "/admin/nodes/plain/tags", `{`); code != 400 || body != `{"error":"bad request body"}`+"\n" {
		t.Fatalf("tags: %d %q", code, body)
	}
}
