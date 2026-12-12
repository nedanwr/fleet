package plane

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
- Batch: fleet_exec takes a list of commands or a whole script and returns per-step results in one call; prefer that to many small calls. Steps share one shell, so cd and export carry over.
- Long work (builds, test suites, installs): pass background=true, keep working, and collect the result with fleet_job. A foreground call that runs past wait_seconds also turns into a job instead of failing.
- Several nodes at once: fleet_exec_many runs the same command everywhere in parallel.
- Large output is trimmed to head and tail with a handle; fetch more with fleet_output (line ranges or grep) rather than rerunning the command.
- fleet_snapshot gives a one-call health overview (load, memory, disk, failed services, ports, OOM kills, recent errors): use it first when diagnosing a machine.
- Cross-platform work: fleet_sync pushes a local project to nodes (honouring .gitignore, sending only changed files), so edit locally, sync, then build and test with fleet_exec or fleet_exec_many. fleet_download pulls results back.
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
	ro, no, yes := mcp.Annotations{ReadOnlyHint: ptr(true)}, ptr(false), ptr(true)
	mutating := mcp.Annotations{ReadOnlyHint: no, DestructiveHint: yes, OpenWorldHint: yes}
	defs := []struct {
		name   string
		schema string
		desc   string
		ann    mcp.Annotations
		h      handler
	}{
		{tools.Machines, schemaMachines, descMachines, ro, p.toolMachines},
		{tools.Context, schemaContext, descContext, ro, p.toolContext},
		{tools.Snapshot, schemaSnapshot, descSnapshot, ro, p.toolSnapshot},
		{tools.Exec, schemaExec, descExec, mutating, p.toolExec},
		{tools.ExecMany, schemaExecMany, descExecMany, mutating, p.toolExecMany},
		{tools.Job, schemaJob, descJob, mutating, p.toolJob},
		{tools.Output, schemaOutput, descOutput, ro, p.toolOutput},
		{tools.Shell, schemaShell, descShell, mutating, p.toolShell},
		{tools.Read, schemaRead, descRead, ro, p.toolRead},
		{tools.Write, schemaWrite, descWrite, mcp.Annotations{ReadOnlyHint: no, DestructiveHint: yes}, p.toolWrite},
		{tools.Ls, schemaLs, descLs, ro, p.toolLs},
		{tools.Sync, schemaSync, descSync, mcp.Annotations{ReadOnlyHint: no, DestructiveHint: yes}, p.toolSync},
		{tools.Download, schemaDownload, descDownload, mcp.Annotations{ReadOnlyHint: no, DestructiveHint: yes}, p.toolDownload},
		{tools.SecretsList, schemaSecretsList, descSecretsList, ro, p.toolSecretsList},
	}
	var list []mcp.Tool
	for _, d := range defs {
		ann := d.ann
		list = append(list, mcp.Tool{
			Name: tools.MCPName(d.name), Description: d.desc, InputSchema: json.RawMessage(d.schema),
			Annotations: &ann, Handler: p.audited(d.name, d.h),
		})
	}
	s := mcp.NewServer("fleet", version.Version, Instructions, list)
	s.Logger = p.log
	return s
}

func ptr[T any](v T) *T { return &v }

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
			if s := err.Error(); p.scrubString(ctx, s) != s {
				err = errors.New(p.scrubString(ctx, s))
			}
		}
		a.Command = p.scrubString(ctx, a.Command)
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
			e.Command, e.Error = p.scrubString(ctx, e.Command), p.scrubString(ctx, e.Error)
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
	return match(nodes, ref)
}

// match is resolve over an already loaded node list.
func match(nodes []NodeStatus, ref string) (*target, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("node is required; call fleet_machines to list nodes")
	}
	var prefix []NodeStatus
	for _, n := range nodes {
		if n.ID == ref || strings.EqualFold(n.Hostname, ref) {
			return toTarget(n), nil
		}
		if strings.HasPrefix(strings.ToLower(n.Hostname), strings.ToLower(ref)) {
			prefix = append(prefix, n)
		}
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
			seen = "last seen " + ago(p.now().Sub(t.LastSeen)) + " ago"
		}
		return nil, fmt.Errorf("node %s is offline (%s)", t.Hostname, seen)
	}
	return t, nil
}

func ago(d time.Duration) string {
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

// callErr turns a node error into a message for the agent.
func callErr(t *target, err error) error {
	var pe *proto.Error
	if errors.As(err, &pe) {
		switch pe.Code {
		case proto.CodeUnavailable:
			return fmt.Errorf("%s: %s", t.Hostname, pe.Message)
		case proto.CodeUnsupported:
			return fmt.Errorf("%s: %s (the node may run an older fleet-node; update it)", t.Hostname, pe.Message)
		}
		return fmt.Errorf("%s: %s", t.Hostname, pe.Message)
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("cancelled")
	}
	return fmt.Errorf("%s: %v", t.Hostname, err)
}

// --- fleet_machines and fleet_context ---

const descMachines = `List the machines (nodes) in the fleet: online status, OS and version, arch, shell, run identity, toolchains, tags and each node's FLEET.md note from the user. Answered from cached profiles, so it is instant. Call this first, and read the notes before acting on a node.`

const schemaMachines = `{"type":"object","properties":{
"tag":{"type":"string","description":"Only nodes with this tag"},
"online_only":{"type":"boolean","description":"Only nodes that are connected now"}
},"additionalProperties":false}`

func (p *Plane) toolMachines(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req struct {
		Tag        string `json:"tag"`
		OnlineOnly bool   `json:"online_only"`
	}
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
		status = "offline, last seen " + ago(p.now().Sub(t.LastSeen)) + " ago"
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
			who += " (elevation " + pr.Elevation + ")"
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

const descContext = `Return one node's full profile (OS, kernel, CPUs, shell, workspace, run identity and elevation setting, package managers, toolchains, running services) and its complete FLEET.md note. Answered from the plane's cache.`

const schemaContext = `{"type":"object","properties":{
"node":{"type":"string","description":"Node hostname or ID"}
},"required":["node"],"additionalProperties":false}`

func (p *Plane) toolContext(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req struct {
		Node string `json:"node"`
	}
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
	field("elevation", pr.Elevation)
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

const schemaSnapshot = `{"type":"object","properties":{
"node":{"type":"string","description":"Node hostname or ID"},
"elevate":{"type":"boolean","description":"Run the probes as root/SYSTEM for complete results"}
},"required":["node"],"additionalProperties":false}`

func (p *Plane) toolSnapshot(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req struct {
		Node    string `json:"node"`
		Elevate bool   `json:"elevate"`
	}
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	t, err := p.online(ctx, a, req.Node)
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
	p.renderStreamLimit(ctx, &w, t.ID, "", out.get(proto.StepChannel(proto.ChannelStdout, 0)), true, 3*p.limit)
	p.renderStreamLimit(ctx, &w, t.ID, "stderr", out.get(proto.StepChannel(proto.ChannelStderr, 0)), true, p.limit)
	return mcp.Text(w.String()), nil
}

// --- fleet_exec and fleet_exec_many ---

const execArgs = `
"command":{"type":"string","description":"One command line"},
"commands":{"type":"array","items":{"type":"string"},"description":"Commands run in order in one shell (cd and export carry over); results per step"},
"script":{"type":"string","description":"A multi-line script run as one step"},
"shell":{"type":"string","enum":["bash","zsh","sh","dash","powershell","pwsh"],"description":"Default: bash (else sh) on Unix, pwsh (else Windows PowerShell) on Windows"},
"cwd":{"type":"string","description":"Working directory; relative paths are under the node's workspace (the default)"},
"env":{"type":"object","additionalProperties":{"type":"string"},"description":"Extra environment variables"},
"stop_on_error":{"type":"boolean","description":"Stop a command list at the first failing step (default true)"},
"background":{"type":"boolean","description":"Return a job ID at once; collect the result later with fleet_job"},
"wait_seconds":{"type":"number","description":"Foreground only: how long to wait before handing back a job ID (default 50, max 600). The command keeps running either way."},
"timeout_seconds":{"type":"number","description":"Kill the command after this long (default 1800, max 86400)"},
"elevate":{"type":"boolean","description":"Run as root/SYSTEM through the node supervisor; no password needed. A step starting with sudo is elevated on its own."},
"reason":{"type":"string","description":"Why elevation is needed, shown if the node requires approval"}`

const descExec = `Run a command, a list of commands, or a script on one node, and get exit codes and output per step. Batch related commands into one call (commands list or script) instead of calling repeatedly. Steps share a shell, so cd and export carry over; with stop_on_error (default) a failing step skips the rest. Output over 8 KB per stream is trimmed to head and tail with a handle for fleet_output. For builds, tests and anything slow, pass background=true and use fleet_job; a foreground call still running after wait_seconds returns a job ID instead of failing. Runs as the node's unprivileged user in its workspace unless elevate=true.`

const schemaExec = `{"type":"object","properties":{
"node":{"type":"string","description":"Node hostname or ID"},` + execArgs + `
},"required":["node"],"additionalProperties":false}`

type execArgsJSON struct {
	Command     string            `json:"command"`
	Commands    []string          `json:"commands"`
	Script      string            `json:"script"`
	Shell       string            `json:"shell"`
	Cwd         string            `json:"cwd"`
	Env         map[string]string `json:"env"`
	StopOnError *bool             `json:"stop_on_error"`
	Background  bool              `json:"background"`
	Wait        float64           `json:"wait_seconds"`
	Timeout     float64           `json:"timeout_seconds"`
	Elevate     bool              `json:"elevate"`
	Reason      string            `json:"reason"`
}

func (e execArgsJSON) request() tools.ExecRequest {
	return tools.ExecRequest{
		Command: e.Command, Commands: e.Commands, Script: e.Script, Shell: e.Shell, Cwd: e.Cwd, Env: e.Env,
		StopOnError: e.StopOnError, Background: e.Background,
		WaitMS: int64(e.Wait * 1000), TimeoutMS: int64(e.Timeout * 1000),
		Elevate: e.Elevate, Reason: e.Reason,
	}
}

func (e execArgsJSON) summary() string {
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
	var req struct {
		Node string `json:"node"`
		execArgsJSON
	}
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	t, err := p.online(ctx, a, req.Node)
	if err != nil {
		return nil, err
	}
	a.Command, a.Elevated = auditCommand(req.summary()), req.Elevate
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

const schemaExecMany = `{"type":"object","properties":{
"nodes":{"type":"array","items":{"type":"string"},"description":"Hostnames or IDs, \"all\", \"tag:<tag>\" or \"os:<os>\""},` + execArgs + `
},"required":["nodes"],"additionalProperties":false}`

func (p *Plane) toolExecMany(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req struct {
		Nodes []string `json:"nodes"`
		execArgsJSON
	}
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	targets, err := p.selectNodes(ctx, req.Nodes)
	if err != nil {
		return nil, err
	}
	a.Command, a.Elevated = auditCommand(req.summary()), req.Elevate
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
			if err := p.Call(ctx, t.ID, tools.Exec, req.request(), nil, o.out.add, o.res); err != nil {
				o.err = callErr(t, err)
			}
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
			e.Error = firstLine(o.err.Error())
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
	return out, nil
}

// --- fleet_job ---

const descJob = `Manage background jobs on a node (from fleet_exec with background=true, or a foreground call that outlived wait_seconds). Actions: "list" running and recent jobs; "status" (output so far, or the full result once finished); "wait" until it finishes or wait_seconds pass; "tail" the last lines of output; "cancel" (kills it). Finished output is trimmed like fleet_exec, with handles for fleet_output.`

const schemaJob = `{"type":"object","properties":{
"node":{"type":"string","description":"Node hostname or ID"},
"action":{"type":"string","enum":["list","status","wait","tail","cancel"]},
"id":{"type":"string","description":"Job ID, e.g. j-1a2b3c4d (all actions but list)"},
"wait_seconds":{"type":"number","description":"wait: how long to wait (default 50, max 600)"},
"lines":{"type":"integer","description":"tail: how many lines per stream (default 50)"}
},"required":["node","action"],"additionalProperties":false}`

func (p *Plane) toolJob(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req struct {
		Node   string  `json:"node"`
		Action string  `json:"action"`
		ID     string  `json:"id"`
		Wait   float64 `json:"wait_seconds"`
		Lines  int     `json:"lines"`
	}
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	t, err := p.online(ctx, a, req.Node)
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
				ago(p.now().Sub(j.Started)), el, commandLine(j.Command))
		}
		return mcp.Text(w.String()), nil
	}
	out := streams{}
	var res tools.ExecResult
	if err := p.Call(ctx, t.ID, tools.Job, wire, nil, out.add, &res); err != nil {
		return nil, callErr(t, err)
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

const schemaOutput = `{"type":"object","properties":{
"handle":{"type":"string","description":"Handle from a trimmed result, e.g. o-abc123"},
"start_line":{"type":"integer","description":"First line to return (1-based; negative counts from the end, so -100 is the last 100 lines)"},
"end_line":{"type":"integer","description":"Last line to return (inclusive)"},
"offset":{"type":"integer","description":"Byte offset (instead of lines)"},
"length":{"type":"integer","description":"Bytes to return from offset"},
"grep":{"type":"string","description":"Regular expression (RE2); returns matching lines with line numbers"},
"context":{"type":"integer","description":"grep: lines of context around each match (default 0, max 10)"},
"max_matches":{"type":"integer","description":"grep: stop after this many matches (default 100)"}
},"required":["handle"],"additionalProperties":false}`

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
	if n, err := p.store.Node(ctx, o.NodeID); err == nil {
		a.Hostname = n.Hostname
	}
	text, err := req.apply(clean(o.Data), p.limit*8)
	if err != nil {
		return nil, err
	}
	return mcp.Text(text), nil
}

// --- fleet_shell ---

const descShell = `Run a command in a persistent shell session on a node, which keeps its working directory and exported environment between calls (useful for toolchain activation such as a virtualenv). Omit session to open a new one; the result gives its ID. Each command runs in a fresh process, so shell functions, aliases and unexported variables do not carry over, and commands must not wait for input. Actions: run (default), list, close. Default timeout 50 seconds; use fleet_exec with background=true for long tasks.`

const schemaShell = `{"type":"object","properties":{
"node":{"type":"string","description":"Node hostname or ID"},
"action":{"type":"string","enum":["run","list","close"],"description":"Default run"},
"session":{"type":"string","description":"Session ID from an earlier call; omit to open a new session"},
"command":{"type":"string","description":"Command to run"},
"cwd":{"type":"string","description":"New sessions: starting directory (default: the workspace)"},
"shell":{"type":"string","enum":["bash","zsh","sh","dash","powershell","pwsh"],"description":"New sessions: which shell"},
"env":{"type":"object","additionalProperties":{"type":"string"},"description":"Variables to set in the session before running"},
"timeout_seconds":{"type":"number","description":"Kill the command after this long (default 50, max 3600)"},
"elevate":{"type":"boolean","description":"Run this command as root/SYSTEM (it does not change the session's state)"},
"reason":{"type":"string","description":"Why elevation is needed"}
},"required":["node"],"additionalProperties":false}`

func (p *Plane) toolShell(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req struct {
		Node    string            `json:"node"`
		Action  string            `json:"action"`
		Session string            `json:"session"`
		Command string            `json:"command"`
		Cwd     string            `json:"cwd"`
		Shell   string            `json:"shell"`
		Env     map[string]string `json:"env"`
		Timeout float64           `json:"timeout_seconds"`
		Elevate bool              `json:"elevate"`
		Reason  string            `json:"reason"`
	}
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	t, err := p.online(ctx, a, req.Node)
	if err != nil {
		return nil, err
	}
	a.Command, a.Elevated = auditCommand(req.Command), req.Elevate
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
			fmt.Fprintf(&w, "%s  %s · %s · used %s ago\n", s.ID, s.Shell, s.Cwd, ago(p.now().Sub(s.LastUsed)))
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

const schemaRead = `{"type":"object","properties":{
"node":{"type":"string","description":"Node hostname or ID"},
"path":{"type":"string"},
"offset":{"type":"integer","description":"Byte offset to start at"},
"length":{"type":"integer","description":"Bytes to read (default 65536, max 4194304)"},
"encoding":{"type":"string","enum":["text","base64"],"description":"Default text"}
},"required":["node","path"],"additionalProperties":false}`

func (p *Plane) toolRead(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req struct {
		Node     string `json:"node"`
		Path     string `json:"path"`
		Offset   int64  `json:"offset"`
		Length   int64  `json:"length"`
		Encoding string `json:"encoding"`
	}
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	t, err := p.online(ctx, a, req.Node)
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
	data := p.scrub(ctx, out.get(proto.ChannelData))
	var w strings.Builder
	end := res.Offset + res.Length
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

const schemaWrite = `{"type":"object","properties":{
"node":{"type":"string","description":"Node hostname or ID"},
"path":{"type":"string"},
"content":{"type":"string"},
"encoding":{"type":"string","enum":["text","base64"],"description":"Encoding of content (default text)"},
"mode":{"type":"string","enum":["overwrite","append","create"],"description":"Default overwrite"},
"mkdirs":{"type":"boolean","description":"Create missing parent directories"},
"perm":{"type":"string","description":"Octal permissions for a new file, e.g. 0755 (default 0644)"}
},"required":["node","path","content"],"additionalProperties":false}`

func (p *Plane) toolWrite(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req struct {
		Node     string `json:"node"`
		Path     string `json:"path"`
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		Mode     string `json:"mode"`
		Mkdirs   bool   `json:"mkdirs"`
		Perm     string `json:"perm"`
	}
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
	a.Command = fmt.Sprintf("write %s (%d bytes, %s)", req.Path, len(data), cmpOr(req.Mode, tools.WriteOverwrite))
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

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

const descLs = `List a directory on a node (default the workspace): type, size, modification time and name, optionally recursive. Relative paths are under the node's workspace.`

const schemaLs = `{"type":"object","properties":{
"node":{"type":"string","description":"Node hostname or ID"},
"path":{"type":"string","description":"Directory (default: the workspace)"},
"depth":{"type":"integer","description":"Levels to descend (default 1, max 6)"},
"all":{"type":"boolean","description":"Include dotfiles"},
"limit":{"type":"integer","description":"Maximum entries (default 500, max 5000)"}
},"required":["node"],"additionalProperties":false}`

func (p *Plane) toolLs(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req struct {
		Node  string `json:"node"`
		Path  string `json:"path"`
		Depth int    `json:"depth"`
		All   bool   `json:"all"`
		Limit int    `json:"limit"`
	}
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	t, err := p.online(ctx, a, req.Node)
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
