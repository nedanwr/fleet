package plane

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/tools"
	"github.com/nedanwr/fleet/internal/version"
)

// This file is the agent-facing side of the plane: the MCP tools. Tools that
// describe nodes answer from the plane's cached profiles; the rest are
// forwarded to the node's worker, and their output is trimmed here.

// Instructions are sent to agents when they connect.
const Instructions = `Fleet gives you hands on the user's other machines (nodes). You stay on this machine; every node is reached through these tools.

- Start with fleet_machines to see the nodes, their OS, shell and notes. Each node's FLEET.md note is written by the user: read and follow it before acting on that node.
- Batch: fleet_exec takes a list of commands or a whole script and returns per-step results in one call; prefer that to many small calls. Between non-elevated steps cd and export carry over; for anything else use script.
- Long work (builds, test suites, installs): pass background=true, keep working, and collect the result with fleet_job. A foreground call that runs past wait_seconds also turns into a job instead of failing.
- Several nodes at once: fleet_exec_many runs the same command everywhere in parallel.
- Large output is trimmed to head and tail with a handle; fetch more with fleet_output (line ranges or grep) rather than rerunning the command.
- fleet_snapshot gives a one-call health overview (load, memory, disk, failed services, ports, OOM kills, recent errors): use it first when diagnosing a machine.
- Cross-platform work: fleet_sync pushes a local project to nodes (honouring .gitignore, sending only changed files), so edit locally, sync, then build and test with fleet_exec or fleet_exec_many. fleet_download pulls results back, and fleet_copy copies files from one node to another.
- Secrets: never ask for or paste credentials. fleet_secrets_list shows the secret names a node may use; pass them as env values like {"PGPASSWORD": "secret://prod-db"}. Values are filled in on the node and redacted from output.
- Commands run as an unprivileged user. For admin work pass elevate=true (or start the command with sudo); never type a password. The node's elevation setting may refuse or require approval.
- Windows nodes run PowerShell, so use PowerShell syntax there.`

type viaKey struct{}

// WithVia records how an agent reached the plane ("local", "token:<name>"),
// for the audit log.
func WithVia(ctx context.Context, via string) context.Context {
	return context.WithValue(ctx, viaKey{}, via)
}

func viaOf(ctx context.Context) string {
	if v, _ := ctx.Value(viaKey{}).(string); v != "" {
		return v
	}
	return "unknown"
}

// audit is the audit record a tool call fills in as it learns details.
type audit struct {
	store.AuditEntry
	extra []store.AuditEntry // per-node records (exec_many); replace the main one
}

func (a *audit) node(t *target) {
	a.NodeID, a.Hostname, a.Identity = t.ID, t.Hostname, t.Profile.RunAs
}

func (a *audit) exit(code int) { a.ExitCode = &code }

type handler func(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error)

// MCP returns the MCP server exposing Fleet's tools.
func (p *Plane) MCP() *mcp.Server {
	ro, no, yes := mcp.Annotations{ReadOnlyHint: new(true)}, new(false), new(true)
	mutating := mcp.Annotations{ReadOnlyHint: no, DestructiveHint: yes, OpenWorldHint: yes}
	defs := []struct {
		name   string
		schema json.RawMessage
		desc   string
		ann    mcp.Annotations
		h      handler
	}{
		{tools.Machines, schema(machinesArgs{}), descMachines, ro, p.toolMachines},
		{tools.Context, schema(nodeArg{}), descContext, ro, p.toolContext},
		{tools.Snapshot, schema(snapshotArgs{}), descSnapshot, ro, p.toolSnapshot},
		{tools.Metrics, schema(metricsArgs{}), descMetrics, ro, p.toolMetrics},
		{tools.Storage, schema(storageArgs{}), descStorage, ro, p.toolStorage},
		{tools.Exec, schema(execArgs{}), descExec, mutating, p.toolExec},
		{tools.ExecMany, schema(execManyArgs{}), descExecMany, mutating, p.toolExecMany},
		{tools.Job, schema(jobArgs{}), descJob, mutating, p.toolJob},
		{tools.Output, schema(outputQuery{}), descOutput, ro, p.toolOutput},
		{tools.Shell, schema(shellArgs{}), descShell, mutating, p.toolShell},
		{tools.Read, schema(readArgs{}), descRead, ro, p.toolRead},
		{tools.Write, schema(writeArgs{}), descWrite, mcp.Annotations{ReadOnlyHint: no, DestructiveHint: yes}, p.toolWrite},
		{tools.Ls, schema(lsArgs{}), descLs, ro, p.toolLs},
		{tools.Sync, schema(syncArgs{}), descSync, mcp.Annotations{ReadOnlyHint: no, DestructiveHint: yes}, p.toolSync},
		{tools.Download, schema(downloadArgs{}), descDownload, mcp.Annotations{ReadOnlyHint: no, DestructiveHint: yes}, p.toolDownload},
		{tools.Copy, schema(copyArgs{}), descCopy, mcp.Annotations{ReadOnlyHint: no, DestructiveHint: yes}, p.toolCopy},
		{tools.SecretsList, schema(secretsListArgs{}), descSecretsList, ro, p.toolSecretsList},
	}
	var list []mcp.Tool
	for _, d := range defs {
		ann := d.ann
		list = append(list, mcp.Tool{
			Name: tools.MCPName(d.name), Description: d.desc, InputSchema: d.schema,
			Annotations: &ann, Handler: p.audited(d.name, d.h),
		})
	}
	s := mcp.NewServer("fleet", version.Version, Instructions, list)
	s.Logger = p.log
	return s
}

// audited wraps a tool so every call lands in the audit log.
func (p *Plane) audited(name string, h handler) func(context.Context, json.RawMessage) (*mcp.Result, error) {
	return func(ctx context.Context, args json.RawMessage) (*mcp.Result, error) {
		start := p.now()
		a := &audit{AuditEntry: store.AuditEntry{At: start, Via: viaOf(ctx), Tool: name}}
		res, err := h(ctx, a, args)
		a.Duration = p.now().Sub(start).Milliseconds()
		// Last line of defence for the secrets vault: nothing an agent
		// receives, and nothing logged, carries a secret value.
		if res != nil {
			res.Text = p.scrubString(ctx, res.Text)
		}
		if err != nil {
			s := err.Error()
			if clean := p.scrubString(ctx, s); clean != s {
				err = errors.New(clean)
			}
		}
		switch {
		case err != nil:
			a.Error = firstLine(err.Error())
		case res != nil && res.IsError && a.ExitCode == nil:
			a.Error = firstLine(res.Text) // a failed command is recorded by its exit code
		}
		entries := a.extra
		if len(entries) == 0 {
			entries = []store.AuditEntry{a.AuditEntry}
		}
		for _, e := range entries {
			e.At, e.Via, e.Tool = start, a.Via, name
			e.Command, e.Error = auditCommand(p.scrubString(ctx, e.Command)), p.scrubString(ctx, e.Error)
			if e.Duration == 0 {
				e.Duration = a.Duration
			}
			if err := p.store.AddAudit(context.WithoutCancel(ctx), e); err != nil {
				p.log.Error("writing audit log", "tool", name, "err", err)
			}
		}
		p.log.Info("tool call", "tool", name, "node", a.Hostname, "via", a.Via, "elevated", a.Elevated,
			"duration_ms", a.Duration, "err", a.Error)
		return res, err
	}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// target is a resolved node.
type target struct {
	NodeStatus
	Profile gateway.Profile
}

func toTarget(n NodeStatus) *target {
	t := &target{NodeStatus: n}
	json.Unmarshal(n.Profile, &t.Profile) //nolint:errcheck // a missing profile leaves zero values
	return t
}

// resolve finds a node by ID or hostname (case-insensitive), or by a unique
// hostname prefix.
func (p *Plane) resolve(ctx context.Context, ref string) (*target, error) {
	nodes, err := p.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	t, err := match(nodes, ref)
	if err == nil {
		err = p.refuseLocal(ctx, t.ID, t.TailscaleID, t.Hostname)
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

// refuseLocal refuses the plane's own machine to any caller but a local
// agent, the CLI or the dashboard: from there the unauthenticated localhost
// dashboard, and with the plane's user the admin socket and state folder,
// are in reach. That is the local node, and any other node the plane judges
// to run there: by its connection's tailnet address or by its hostname.
func (p *Plane) refuseLocal(ctx context.Context, id, tailscaleID, hostname string) error {
	if localCaller(ctx) {
		return nil
	}
	if strings.HasPrefix(tailscaleID, "local:") {
		return fmt.Errorf("%s is the plane's own machine, which remote MCP tokens cannot use; name other nodes", hostname)
	}
	p.mu.Lock()
	on, known := p.onMachine[id]
	p.mu.Unlock()
	own, _ := os.Hostname()
	switch {
	case !known:
		return fmt.Errorf("%s has not connected since the plane started, so it may run on the plane's own machine, "+
			"which remote MCP tokens cannot use; name other nodes, or try again once it is online", hostname)
	case on || sameHost(hostname, own):
		return fmt.Errorf("%s runs on the plane's own machine, which remote MCP tokens cannot use; name other nodes", hostname)
	}
	return nil
}

// ownAddress reports whether any of addrs is an address of this machine. If
// addrs is empty or the machine's addresses cannot be read, it says yes.
func ownAddress(addrs []netip.Addr) bool {
	ifs, err := net.InterfaceAddrs()
	if err != nil || len(addrs) == 0 {
		return true
	}
	for _, ia := range ifs {
		if n, ok := ia.(*net.IPNet); ok {
			a, _ := netip.AddrFromSlice(n.IP)
			if slices.ContainsFunc(addrs, func(b netip.Addr) bool { return b.Unmap() == a.Unmap() }) {
				return true
			}
		}
	}
	return false
}

// sameHost compares hostnames up to their first dot, so "box" and
// "Box.local" match.
func sameHost(a, b string) bool {
	a, _, _ = strings.Cut(a, ".")
	b, _, _ = strings.Cut(b, ".")
	return a != "" && strings.EqualFold(a, b)
}

func localCaller(ctx context.Context) bool {
	via := viaOf(ctx)
	return via == "local" || via == "cli" || via == "dashboard" || strings.HasPrefix(via, "dashboard:")
}

// match is resolve over an already loaded node list.
func match(nodes []NodeStatus, ref string) (*target, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("node is required; call fleet_machines to list nodes")
	}
	var exact, prefix []NodeStatus
	for _, n := range nodes {
		switch {
		case n.ID == ref:
			return toTarget(n), nil
		case strings.EqualFold(n.Hostname, ref):
			exact = append(exact, n)
		case strings.HasPrefix(strings.ToLower(n.Hostname), strings.ToLower(ref)):
			prefix = append(prefix, n)
		}
	}
	// Nodes report their own hostnames, so two may share one.
	if len(exact) > 1 {
		ids := make([]string, len(exact))
		for i, n := range exact {
			ids[i] = n.ID
		}
		return nil, fmt.Errorf("%q matches several nodes; use a node ID: %s", ref, strings.Join(ids, ", "))
	}
	if len(exact) == 1 {
		return toTarget(exact[0]), nil
	}
	if len(prefix) == 1 {
		return toTarget(prefix[0]), nil
	}
	names := make([]string, 0, len(nodes))
	for _, n := range nodes {
		names = append(names, n.Hostname)
	}
	if len(prefix) > 1 {
		return nil, fmt.Errorf("%q matches several nodes; use one of: %s", ref, strings.Join(names, ", "))
	}
	if len(names) == 0 {
		return nil, errors.New("no nodes are paired with this plane yet")
	}
	return nil, fmt.Errorf("no node %q; known nodes: %s", ref, strings.Join(names, ", "))
}

// online resolves a node and checks that it is connected.
func (p *Plane) online(ctx context.Context, a *audit, ref string) (*target, error) {
	t, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	a.node(t)
	if !t.Online {
		seen := "never connected"
		if !t.LastSeen.IsZero() {
			seen = "last seen " + Ago(p.now().Sub(t.LastSeen)) + " ago"
		}
		return nil, fmt.Errorf("node %s is offline (%s)", t.Hostname, seen)
	}
	return t, nil
}

// Ago formats d briefly: 42s, 5m, 30h, 3d.
func Ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func decode(args json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid arguments: %v", err)
	}
	return nil
}

// schema derives a tool's JSON Schema from its arguments struct v: the json
// names in field order (embedded structs inlined), plus the desc, enum
// (comma-separated) and req (required) tags.
func schema(v any) json.RawMessage {
	var props, req []string
	var walk func(reflect.Type)
	walk = func(t reflect.Type) {
		for f := range t.Fields() {
			if f.Anonymous {
				walk(f.Type)
				continue
			}
			name := f.Tag.Get("json")
			prop := `"` + name + `":{"type":` + jsonType(f.Type)
			if e, ok := f.Tag.Lookup("enum"); ok {
				prop += `,"enum":` + quote(strings.Split(e, ","))
			}
			if d, ok := f.Tag.Lookup("desc"); ok {
				prop += `,"description":` + quote(d)
			}
			props = append(props, prop+"}")
			if _, ok := f.Tag.Lookup("req"); ok {
				req = append(req, name)
			}
		}
	}
	walk(reflect.TypeOf(v))
	s := `{"type":"object","properties":{` + strings.Join(props, ",") + "}"
	if req != nil {
		s += `,"required":` + quote(req)
	}
	return json.RawMessage(s + `,"additionalProperties":false}`)
}

func jsonType(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Pointer:
		return jsonType(t.Elem())
	case reflect.String:
		return `"string"`
	case reflect.Bool:
		return `"boolean"`
	case reflect.Float64:
		return `"number"`
	case reflect.Slice:
		return `"array","items":{"type":` + jsonType(t.Elem()) + "}"
	case reflect.Map:
		return `"object","additionalProperties":{"type":` + jsonType(t.Elem()) + "}"
	}
	return `"integer"`
}

func quote(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// nodeArg is the node argument of single-node tools.
type nodeArg struct {
	Node string `json:"node" req:"" desc:"Node hostname or ID"`
}

// nodeArgs decodes a single-node tool's arguments into req and resolves the
// node they name (node points into req), which must be online.
func (p *Plane) nodeArgs(ctx context.Context, a *audit, args json.RawMessage, req any, node *string) (*target, error) {
	if err := decode(args, req); err != nil {
		return nil, err
	}
	return p.online(ctx, a, *node)
}

// callErr turns a node error (nil included) into a message for the agent.
func callErr(t *target, err error) error {
	var pe *proto.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &pe) && pe.Code == proto.CodeUnsupported:
		return fmt.Errorf("%s: %s (the node may run an older fleet-node; update it)", t.Hostname, pe.Message)
	case pe != nil:
		return fmt.Errorf("%s: %s", t.Hostname, pe.Message)
	case errors.Is(err, context.Canceled):
		return errors.New("cancelled")
	}
	return fmt.Errorf("%s: %v", t.Hostname, err)
}

// --- fleet_machines and fleet_context ---

const descMachines = `List the machines (nodes) in the fleet: online status, OS and version, arch, shell, run identity, toolchains, tags (the plane's own machine has the built-in tag "plane") and each node's FLEET.md note from the user. Answered from cached profiles, so it is instant. Call this first, and read the notes before acting on a node.`

type machinesArgs struct {
	Tag        string `json:"tag" desc:"Only nodes with this tag"`
	OnlineOnly bool   `json:"online_only" desc:"Only nodes that are connected now"`
}

func (p *Plane) toolMachines(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req machinesArgs
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	nodes, err := p.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	var w strings.Builder
	shown := 0
	for _, n := range nodes {
		if (req.OnlineOnly && !n.Online) || (req.Tag != "" && !slices.Contains(n.Tags, req.Tag)) {
			continue
		}
		if shown > 0 {
			w.WriteByte('\n')
		}
		shown++
		t := toTarget(n)
		w.WriteString(p.summary(t))
		if len(t.Profile.Toolchains) > 0 {
			fmt.Fprintf(&w, "  toolchains: %s\n", toolchainList(t.Profile.Toolchains))
		}
		if n.Note != "" {
			fmt.Fprintf(&w, "  FLEET.md:\n%s", indent(n.Note, "    "))
		}
	}
	if shown == 0 {
		if len(nodes) == 0 {
			return mcp.Text("No nodes are paired yet. The user adds one from the dashboard's Add machine page, or with 'fleet plane install <ssh-host>'."), nil
		}
		return mcp.Text("No nodes match."), nil
	}
	return mcp.Text(w.String()), nil
}

// summary is a node's one-line description plus tags.
func (p *Plane) summary(t *target) string {
	pr := t.Profile
	status := "offline"
	switch {
	case t.Online:
		status = "online"
	case !t.LastSeen.IsZero():
		status = "offline, last seen " + Ago(p.now().Sub(t.LastSeen)) + " ago"
	}
	parts := []string{status, pr.OS + "/" + pr.Arch}
	if pr.OSVersion != "" {
		parts = append(parts, pr.OSVersion)
	}
	if pr.Shell != "" {
		parts = append(parts, "shell "+pr.Shell)
	}
	if pr.RunAs != "" {
		who := "runs as " + pr.RunAs
		if pr.Elevation != "" {
			who += " (elevation " + elevationText(pr.Elevation) + ")"
		} else {
			who += " (no supervisor: cannot elevate)"
		}
		parts = append(parts, who)
	}
	line := fmt.Sprintf("%s (%s): %s\n", t.Hostname, t.ID, strings.Join(parts, " · "))
	if len(t.Tags) > 0 {
		line += "  tags: " + strings.Join(t.Tags, ", ") + "\n"
	}
	return line
}

func toolchainList(m map[string]string) string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	slices.Sort(names)
	for i, k := range names {
		names[i] = k + " " + m[k]
	}
	return strings.Join(names, ", ")
}

func indent(s, pre string) string {
	var b strings.Builder
	for line := range strings.Lines(strings.TrimRight(s, "\n") + "\n") {
		b.WriteString(pre + line)
	}
	return b.String()
}

// elevationText says what a node's elevation setting means for a command:
// nothing runs elevated unless the call asks for it.
func elevationText(e string) string {
	switch e {
	case "always":
		return "on request, without approval"
	case "approve":
		return "on request, with approval"
	}
	return e
}

const descContext = `Return one node's full profile (OS, kernel, CPUs, shell, workspace, run identity and elevation setting, package managers, toolchains, running services) and its complete FLEET.md note. Answered from the plane's cache.`

func (p *Plane) toolContext(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req nodeArg
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	t, err := p.resolve(ctx, req.Node)
	if err != nil {
		return nil, err
	}
	a.node(t)
	pr := t.Profile
	var w strings.Builder
	w.WriteString(p.summary(t))
	field := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&w, "  %s: %s\n", k, v)
		}
	}
	osLine := pr.OS + "/" + pr.Arch
	if pr.OSVersion != "" {
		osLine = pr.OSVersion + " (" + osLine + ")"
	}
	field("os", osLine)
	field("kernel", pr.Kernel)
	if pr.CPUs > 0 {
		field("cpus", fmt.Sprint(pr.CPUs))
	}
	field("shell", pr.Shell)
	field("workspace", pr.Workspace)
	field("run as", pr.RunAs)
	field("elevation", elevationText(pr.Elevation))
	field("fleet-node", pr.Software)
	field("package managers", strings.Join(pr.PackageManagers, ", "))
	if len(pr.Toolchains) > 0 {
		field("toolchains", toolchainList(pr.Toolchains))
	}
	if len(pr.Services) > 0 {
		field("running services", strings.Join(pr.Services, ", "))
	}
	if t.Note != "" {
		fmt.Fprintf(&w, "\nFLEET.md:\n%s", indent(t.Note, "  "))
	} else {
		w.WriteString("\nFLEET.md: (none)\n")
	}
	return mcp.Text(w.String()), nil
}

// --- fleet_snapshot ---

const descSnapshot = `One-call health overview of a node: uptime and load, memory, disk and inodes, top processes, failed services, listening ports, recent OOM kills and the last error log lines. Start here when diagnosing a machine. Some sections (the system journal, other users' processes) need elevate=true to be complete.`

type snapshotArgs struct {
	nodeArg
	Elevate bool `json:"elevate" desc:"Run the probes as root/SYSTEM for complete results"`
}

func (p *Plane) toolSnapshot(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req snapshotArgs
	t, err := p.nodeArgs(ctx, a, args, &req, &req.Node)
	if err != nil {
		return nil, err
	}
	a.Command, a.Elevated = "snapshot", req.Elevate
	out := streams{}
	var res tools.ExecResult
	if err := p.Call(ctx, t.ID, tools.Snapshot, tools.SnapshotRequest{Elevate: req.Elevate}, nil, out.add, &res); err != nil {
		return nil, callErr(t, err)
	}
	a.exit(res.ExitCode())
	var w strings.Builder
	fmt.Fprintf(&w, "%s snapshot", t.Hostname)
	if req.Elevate {
		w.WriteString(" (elevated)")
	}
	w.WriteString("\n\n")
	if len(res.Steps) == 1 && res.Steps[0].Error != "" {
		return &mcp.Result{Text: w.String() + "could not run: " + res.Steps[0].Error, IsError: true}, nil
	}
	// The overview is meant to be read whole, so it gets a larger budget.
	cut, step := execCut(&res), tools.StepResult{}
	if len(res.Steps) > 0 {
		step = res.Steps[0]
	}
	p.renderStreamLimit(ctx, &w, t.ID, "", out.get(proto.StepChannel(proto.ChannelStdout, 0)), true, 3*p.limit, cut, step.StdoutGap)
	p.renderStreamLimit(ctx, &w, t.ID, "stderr", out.get(proto.StepChannel(proto.ChannelStderr, 0)), true, p.limit, cut, step.StderrGap)
	if step.TimedOut {
		return &mcp.Result{Text: w.String() + "\ntimed out; the output above is incomplete", IsError: true}, nil
	}
	return mcp.Text(w.String()), nil
}

// --- fleet_exec and fleet_exec_many ---

const descExec = `Run a command, a list of commands, or a script on one node, and get exit codes and output per step. Batch related commands into one call (commands list or script) instead of calling repeatedly. Only cd and export (PowerShell: $env:) carry over, and only between non-elevated steps; for anything else use script. With stop_on_error (default) a failing step skips the rest. Output over 8 KB per stream is trimmed to head and tail with a handle for fleet_output. For builds, tests and anything slow, pass background=true and use fleet_job; a foreground call still running after wait_seconds returns a job ID instead of failing. Runs as the node's unprivileged user in its workspace unless elevate=true.`

// execOpts are the options fleet_exec and fleet_exec_many share.
type execOpts struct {
	Command     string            `json:"command" desc:"One command line"`
	Commands    []string          `json:"commands" desc:"Commands run in order (only cd and export/$env: carry over, not if elevated); results per step"`
	Script      string            `json:"script" desc:"A multi-line script run as one step"`
	Shell       string            `json:"shell" enum:"bash,zsh,sh,dash,powershell,pwsh" desc:"Default: bash (else sh) on Unix, pwsh (else Windows PowerShell) on Windows"`
	Cwd         string            `json:"cwd" desc:"Working directory; relative paths are under the node's workspace (the default)"`
	Env         map[string]string `json:"env" desc:"Extra environment variables"`
	StopOnError *bool             `json:"stop_on_error" desc:"Stop a command list at the first failing step (default true)"`
	Background  bool              `json:"background" desc:"Return a job ID at once; collect the result later with fleet_job"`
	Wait        float64           `json:"wait_seconds" desc:"Foreground only: how long to wait before handing back a job ID (default 50, max 600). The command keeps running either way."`
	Timeout     float64           `json:"timeout_seconds" desc:"Kill the command after this long (default 1800, max 86400)"`
	Elevate     bool              `json:"elevate" desc:"Run as root/SYSTEM through the node supervisor; no password needed. A step starting with sudo is elevated on its own."`
	Reason      string            `json:"reason" desc:"Why elevation is needed, shown if the node requires approval"`
}

type execArgs struct {
	nodeArg
	execOpts
}

func (e execOpts) request() tools.ExecRequest {
	return tools.ExecRequest{
		Command: e.Command, Commands: e.Commands, Script: e.Script, Shell: e.Shell, Cwd: e.Cwd, Env: e.Env,
		StopOnError: e.StopOnError, Background: e.Background,
		WaitMS: int64(e.Wait * 1000), TimeoutMS: int64(e.Timeout * 1000),
		Elevate: e.Elevate, Reason: e.Reason,
	}
}

func (e execOpts) summary() string {
	switch {
	case e.Command != "":
		return e.Command
	case e.Script != "":
		return "script:\n" + e.Script
	}
	return strings.Join(e.Commands, "\n")
}

// maxAuditCommand bounds the command text kept in the audit log.
const maxAuditCommand = 4096

func auditCommand(s string) string {
	if len(s) > maxAuditCommand {
		return s[:maxAuditCommand] + "…"
	}
	return s
}

func elevated(res *tools.ExecResult) bool {
	for _, s := range res.Steps {
		if s.Elevated {
			return true
		}
	}
	return false
}

func (p *Plane) toolExec(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req execArgs
	t, err := p.nodeArgs(ctx, a, args, &req, &req.Node)
	if err != nil {
		return nil, err
	}
	a.Command, a.Elevated = req.summary(), req.Elevate
	out := streams{}
	var res tools.ExecResult
	if err := p.Call(ctx, t.ID, tools.Exec, req.request(), nil, out.add, &res); err != nil {
		return nil, callErr(t, err)
	}
	a.Elevated = a.Elevated || elevated(&res)
	if res.State != tools.JobRunning {
		a.exit(res.ExitCode())
	}
	var w strings.Builder
	p.renderExec(ctx, &w, t.ID, &res, out)
	return &mcp.Result{Text: w.String(), IsError: res.State != tools.JobRunning && res.Failed()}, nil
}

const descExecMany = `Run the same command (or command list, or script) on several nodes in parallel and get one combined result, waiting once for all of them. Target nodes by hostname or ID, "all", "tag:<tag>" or "os:<linux|darwin|windows>". Same options as fleet_exec.`

type execManyArgs struct {
	Nodes []string `json:"nodes" req:"" desc:"Hostnames or IDs, \"all\", \"tag:<tag>\" or \"os:<os>\""`
	execOpts
}

func (p *Plane) toolExecMany(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req execManyArgs
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	targets, err := p.selectNodes(ctx, req.Nodes)
	if err != nil {
		return nil, err
	}
	a.Command, a.Elevated = req.summary(), req.Elevate
	type outcome struct {
		res *tools.ExecResult
		out streams
		err error
		dur int64
	}
	results := make([]outcome, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Go(func() {
			start := p.now()
			if !t.Online {
				results[i].err = errors.New("offline")
				return
			}
			o := outcome{out: streams{}, res: &tools.ExecResult{}}
			o.err = callErr(t, p.Call(ctx, t.ID, tools.Exec, req.request(), nil, o.out.add, o.res))
			o.dur = p.now().Sub(start).Milliseconds()
			results[i] = o
		})
	}
	wg.Wait()

	var w strings.Builder
	failed := 0
	for i, t := range targets {
		o := results[i]
		e := store.AuditEntry{NodeID: t.ID, Hostname: t.Hostname, Identity: t.Profile.RunAs,
			Command: a.Command, Elevated: req.Elevate, Duration: o.dur}
		if i > 0 {
			w.WriteByte('\n')
		}
		fmt.Fprintf(&w, "=== %s ===\n", t.Hostname)
		if o.err != nil {
			failed++
			e.Error = firstLine(p.scrubString(ctx, o.err.Error()))
			fmt.Fprintf(&w, "error: %v\n", o.err)
		} else {
			e.Elevated = e.Elevated || elevated(o.res)
			if o.res.State != tools.JobRunning {
				code := o.res.ExitCode()
				e.ExitCode = &code
				if o.res.Failed() {
					failed++
				}
			}
			p.renderExec(ctx, &w, t.ID, o.res, o.out)
		}
		a.extra = append(a.extra, e)
	}
	head := fmt.Sprintf("%d node(s), %d succeeded, %d failed\n\n", len(targets), len(targets)-failed, failed)
	return &mcp.Result{Text: head + w.String(), IsError: failed == len(targets)}, nil
}

// selectNodes expands node selectors.
func (p *Plane) selectNodes(ctx context.Context, refs []string) ([]*target, error) {
	if len(refs) == 0 {
		return nil, errors.New("nodes is required")
	}
	all, err := p.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []*target
	seen := map[string]bool{}
	add := func(n NodeStatus) {
		if !seen[n.ID] {
			seen[n.ID] = true
			out = append(out, toTarget(n))
		}
	}
	for _, ref := range refs {
		switch {
		case ref == "all":
			for _, n := range all {
				add(n)
			}
		case strings.HasPrefix(ref, "tag:"):
			found := false
			for _, n := range all {
				if slices.Contains(n.Tags, ref[4:]) {
					add(n)
					found = true
				}
			}
			if !found {
				return nil, fmt.Errorf("no node has tag %q", ref[4:])
			}
		case strings.HasPrefix(ref, "os:"):
			found := false
			for _, n := range all {
				if t := toTarget(n); strings.EqualFold(t.Profile.OS, ref[3:]) {
					add(n)
					found = true
				}
			}
			if !found {
				return nil, fmt.Errorf("no %s nodes", ref[3:])
			}
		default:
			t, err := match(all, ref)
			if err != nil {
				return nil, err
			}
			add(t.NodeStatus)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no nodes selected")
	}
	// A selector that takes in the local node fails as a whole, so a remote
	// agent never reads "all" as having run there.
	for _, t := range out {
		if err := p.refuseLocal(ctx, t.ID, t.TailscaleID, t.Hostname); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// --- fleet_job ---

const descJob = `Manage background jobs on a node (from fleet_exec with background=true, or a foreground call that outlived wait_seconds). Actions: "list" running and recent jobs; "status" (output so far, or the full result once finished); "wait" until it finishes or wait_seconds pass; "tail" the last lines of output; "cancel" (kills it). Finished output is trimmed like fleet_exec, with handles for fleet_output.`

type jobArgs struct {
	nodeArg
	Action string  `json:"action" req:"" enum:"list,status,wait,tail,cancel"`
	ID     string  `json:"id" desc:"Job ID, e.g. j-1a2b3c4d (all actions but list)"`
	Wait   float64 `json:"wait_seconds" desc:"wait: how long to wait (default 50, max 600)"`
	Lines  int     `json:"lines" desc:"tail: how many lines per stream (default 50)"`
}

func (p *Plane) toolJob(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req jobArgs
	t, err := p.nodeArgs(ctx, a, args, &req, &req.Node)
	if err != nil {
		return nil, err
	}
	a.Command = strings.TrimSpace(req.Action + " " + req.ID)
	wire := tools.JobRequest{Action: req.Action, ID: req.ID, WaitMS: int64(req.Wait * 1000), Lines: req.Lines}
	if req.Action == "list" {
		var list tools.JobList
		if err := p.Call(ctx, t.ID, tools.Job, wire, nil, nil, &list); err != nil {
			return nil, callErr(t, err)
		}
		if len(list.Jobs) == 0 {
			return mcp.Textf("No jobs on %s.", t.Hostname), nil
		}
		var w strings.Builder
		for _, j := range list.Jobs {
			status := j.State
			if j.State != tools.JobRunning && j.ExitCode >= 0 {
				status += fmt.Sprintf(", exit %d", j.ExitCode)
			}
			el := ""
			if j.Elevated {
				el = " · elevated"
			}
			fmt.Fprintf(&w, "%s  %s · %s · started %s ago%s\n  %s\n", j.ID, status, ms(j.DurationMS),
				Ago(p.now().Sub(j.Started)), el, p.commandLine(ctx, j.Command))
		}
		return mcp.Text(w.String()), nil
	}
	out := streams{}
	var res tools.ExecResult
	if err := p.Call(ctx, t.ID, tools.Job, wire, nil, out.add, &res); err != nil {
		return nil, callErr(t, err)
	}
	if res.State == "" { // an old node's cancel: Call withheld the result
		return mcp.Textf("Cancellation requested for %s on %s. Its output is withheld.", req.ID, t.Hostname), nil
	}
	a.Elevated = elevated(&res)
	if res.State != tools.JobRunning {
		a.exit(res.ExitCode())
	}
	var w strings.Builder
	p.renderExec(ctx, &w, t.ID, &res, out)
	return mcp.Text(w.String()), nil
}

// --- fleet_output ---

const descOutput = `Fetch more of a trimmed result's full output by its handle (kept for 24 hours): a line range, a byte range, or the lines matching a regular expression with optional context. Use it instead of rerunning a command.`

func (p *Plane) toolOutput(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req outputQuery
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	o, err := p.store.Output(ctx, req.Handle, p.now())
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("no output %q (outputs are kept for %s)", req.Handle, p.retention)
	} else if err != nil {
		return nil, err
	}
	a.NodeID, a.Command = o.NodeID, "output "+req.Handle
	n, err := p.store.Node(ctx, o.NodeID)
	switch {
	case err == nil:
		a.Hostname = n.Hostname
		err = p.refuseLocal(ctx, n.ID, n.TailscaleID, n.Hostname)
	case localCaller(ctx):
		err = nil // a revoked node's output
	default:
		// It may have been the plane's own machine.
		err = fmt.Errorf("output %s is from a node that is no longer paired or could not be looked up, which remote MCP tokens cannot read", req.Handle)
	}
	if err != nil {
		return nil, err
	}
	text, err := req.apply(clean(o.Data), p.limit*8)
	if err != nil {
		return nil, err
	}
	return mcp.Text(text), nil
}

// --- fleet_shell ---

const descShell = `Run a command in a persistent shell session on a node, which keeps its working directory and exported environment between calls (useful for toolchain activation such as a virtualenv). Omit session to open a new one; the result gives its ID. Each command runs in a fresh process, so shell functions, aliases and unexported variables do not carry over, and commands must not wait for input. Actions: run (default), list, close. Default timeout 50 seconds; use fleet_exec with background=true for long tasks.`

type shellArgs struct {
	nodeArg
	Action  string            `json:"action" enum:"run,list,close" desc:"Default run"`
	Session string            `json:"session" desc:"Session ID from an earlier call; omit to open a new session"`
	Command string            `json:"command" desc:"Command to run"`
	Cwd     string            `json:"cwd" desc:"New sessions: starting directory (default: the workspace)"`
	Shell   string            `json:"shell" enum:"bash,zsh,sh,dash,powershell,pwsh" desc:"New sessions: which shell"`
	Env     map[string]string `json:"env" desc:"Variables to set in the session before running"`
	Timeout float64           `json:"timeout_seconds" desc:"Kill the command after this long (default 50, max 3600)"`
	Elevate bool              `json:"elevate" desc:"Run this command as root/SYSTEM (it does not change the session's state)"`
	Reason  string            `json:"reason" desc:"Why elevation is needed"`
}

func (p *Plane) toolShell(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req shellArgs
	t, err := p.nodeArgs(ctx, a, args, &req, &req.Node)
	if err != nil {
		return nil, err
	}
	a.Command, a.Elevated = req.Command, req.Elevate
	if req.Action != "" && req.Action != "run" {
		a.Command = strings.TrimSpace(req.Action + " " + req.Session)
	}
	wire := tools.ShellRequest{Action: req.Action, Session: req.Session, Command: req.Command, Shell: req.Shell,
		Cwd: req.Cwd, Env: req.Env, TimeoutMS: int64(req.Timeout * 1000), Elevate: req.Elevate, Reason: req.Reason}
	out := streams{}
	var res tools.ShellResult
	if err := p.Call(ctx, t.ID, tools.Shell, wire, nil, out.add, &res); err != nil {
		return nil, callErr(t, err)
	}
	var w strings.Builder
	switch {
	case res.Closed:
		return mcp.Textf("Session %s closed.", res.Session), nil
	case req.Action == "list":
		if len(res.Sessions) == 0 {
			return mcp.Textf("No open shell sessions on %s.", t.Hostname), nil
		}
		for _, s := range res.Sessions {
			fmt.Fprintf(&w, "%s  %s · %s · used %s ago\n", s.ID, s.Shell, s.Cwd, Ago(p.now().Sub(s.LastUsed)))
		}
		return mcp.Text(w.String()), nil
	}
	fmt.Fprintf(&w, "session %s (%s) · cwd %s\n", res.Session, res.Shell, res.Cwd)
	failed := false
	if res.Result != nil {
		a.Elevated = a.Elevated || elevated(res.Result)
		a.exit(res.Result.ExitCode())
		failed = res.Result.Failed()
		p.renderExec(ctx, &w, t.ID, res.Result, out)
	}
	return &mcp.Result{Text: w.String(), IsError: failed}, nil
}

// --- fleet_read, fleet_write, fleet_ls ---

const descRead = `Read a file on a node (default the first 64 KB; use offset and length for more, up to 4 MB per call). Relative paths are under the node's workspace; ~ is the run identity's home. Binary files are refused unless encoding is "base64".`

type readArgs struct {
	nodeArg
	Path     string `json:"path" req:""`
	Offset   int64  `json:"offset" desc:"Byte offset to start at"`
	Length   int64  `json:"length" desc:"Bytes to read (default 65536, max 4194304)"`
	Encoding string `json:"encoding" enum:"text,base64" desc:"Default text"`
}

func (p *Plane) toolRead(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req readArgs
	t, err := p.nodeArgs(ctx, a, args, &req, &req.Node)
	if err != nil {
		return nil, err
	}
	a.Command = "read " + req.Path
	out := streams{}
	var res tools.ReadResult
	if err := p.Call(ctx, t.ID, tools.Read,
		tools.ReadRequest{Path: req.Path, Offset: req.Offset, Length: req.Length}, nil, out.add, &res); err != nil {
		return nil, callErr(t, err)
	}
	end := res.Offset + res.Length
	cut := 0 // a range may start or stop inside a value
	if res.Offset > 0 {
		cut |= cutStart
	}
	if end != res.Size { // a device, pipe, or a file that misreports its size (/proc)
		cut |= cutEnd
	}
	data := p.scrubCut(ctx, out.get(proto.ChannelData), cut)
	var w strings.Builder
	switch {
	case res.Size < 0:
		fmt.Fprintf(&w, "%s (%s, %s bytes read)\n", res.Path, res.Mode, num(res.Length))
	case res.Offset == 0 && end >= res.Size:
		fmt.Fprintf(&w, "%s (%s bytes, %s, modified %s)\n", res.Path, num(res.Size), res.Mode, res.ModTime.Format(time.RFC3339))
	default:
		fmt.Fprintf(&w, "%s (%s bytes; showing bytes %d-%d; read on with offset=%d)\n", res.Path, num(res.Size), res.Offset, end, end)
	}
	if req.Encoding == "base64" {
		w.WriteString(base64.StdEncoding.EncodeToString(data))
		w.WriteByte('\n')
		return mcp.Text(w.String()), nil
	}
	if isBinary(data) {
		fmt.Fprintf(&w, "binary content (%s bytes); pass encoding=\"base64\" to fetch it, or inspect it with fleet_exec (file, xxd, ...)\n", num(len(data)))
		return mcp.Text(w.String()), nil
	}
	w.Write(data)
	if len(data) > 0 && data[len(data)-1] != '\n' {
		w.WriteByte('\n')
	}
	return mcp.Text(w.String()), nil
}

func isBinary(b []byte) bool {
	sample := b[:min(len(b), 8192)]
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	// Allow a rune cut at the end of the sample.
	for i := 0; i < 4 && len(sample) > 0 && !utf8.Valid(sample); i++ {
		sample = sample[:len(sample)-1]
	}
	return !utf8.Valid(sample)
}

const descWrite = `Write a file on a node: overwrite (atomically, keeping the existing permissions), append, or create (fails if the file exists). Relative paths are under the node's workspace. Content is text, or base64 for binary data.`

type writeArgs struct {
	nodeArg
	Path     string `json:"path" req:""`
	Content  string `json:"content" req:""`
	Encoding string `json:"encoding" enum:"text,base64" desc:"Encoding of content (default text)"`
	Mode     string `json:"mode" enum:"overwrite,append,create" desc:"Default overwrite"`
	Mkdirs   bool   `json:"mkdirs" desc:"Create missing parent directories"`
	Perm     string `json:"perm" desc:"Octal permissions for a new file, e.g. 0755 (default 0644)"`
}

func (p *Plane) toolWrite(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req writeArgs
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	data := []byte(req.Content)
	if req.Encoding == "base64" {
		var err error
		if data, err = base64.StdEncoding.DecodeString(req.Content); err != nil {
			return nil, fmt.Errorf("content is not valid base64: %v", err)
		}
	}
	t, err := p.online(ctx, a, req.Node)
	if err != nil {
		return nil, err
	}
	a.Command = fmt.Sprintf("write %s (%d bytes, %s)", req.Path, len(data), cmp.Or(req.Mode, tools.WriteOverwrite))
	var res tools.WriteResult
	wire := tools.WriteRequest{Path: req.Path, Mode: req.Mode, Mkdirs: req.Mkdirs, Perm: req.Perm, Size: int64(len(data))}
	if err := p.Call(ctx, t.ID, tools.Write, wire, bytes.NewReader(data), nil, &res); err != nil {
		return nil, callErr(t, err)
	}
	verb := "Wrote"
	switch {
	case req.Mode == tools.WriteAppend:
		verb = "Appended"
	case res.Created:
		verb = "Created"
	}
	return mcp.Textf("%s %s bytes to %s on %s.", verb, num(res.Bytes), res.Path, t.Hostname), nil
}

const descLs = `List a directory on a node (default the workspace): type, size, modification time and name, optionally recursive. Relative paths are under the node's workspace.`

type lsArgs struct {
	nodeArg
	Path  string `json:"path" desc:"Directory (default: the workspace)"`
	Depth int    `json:"depth" desc:"Levels to descend (default 1, max 6)"`
	All   bool   `json:"all" desc:"Include dotfiles"`
	Limit int    `json:"limit" desc:"Maximum entries (default 500, max 5000)"`
}

func (p *Plane) toolLs(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req lsArgs
	t, err := p.nodeArgs(ctx, a, args, &req, &req.Node)
	if err != nil {
		return nil, err
	}
	a.Command = "ls " + req.Path
	var res tools.LsResult
	if err := p.Call(ctx, t.ID, tools.Ls, tools.LsRequest{Path: req.Path, Depth: req.Depth, All: req.All, Limit: req.Limit},
		nil, nil, &res); err != nil {
		return nil, callErr(t, err)
	}
	var w strings.Builder
	fmt.Fprintf(&w, "%s (%d entries", res.Path, len(res.Entries))
	if res.Truncated {
		w.WriteString(", truncated: raise limit or list a subdirectory")
	}
	w.WriteString(")\n")
	for _, e := range res.Entries {
		size, name := humanSize(e.Size), e.Name
		switch e.Type {
		case "dir":
			size, name = "-", name+"/"
		case "link":
			name += " -> " + e.Target
		}
		fmt.Fprintf(&w, "%s %s %7s  %s  %s\n", e.Type[:1], e.Mode, size, e.ModTime.Format("2006-01-02 15:04"), name)
	}
	return mcp.Text(w.String()), nil
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%c", float64(n)/float64(div), "KMGTPE"[exp])
}
