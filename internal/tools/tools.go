// Package tools is the catalog of Fleet's agent-facing tools and the wire
// types for the ones a node runs. The plane's MCP server exposes them to
// agents; the node's runner implements the ones that run remotely. Keeping the catalog in one place lets the plane, node and docs
// agree on names and on what ships in each release.
package tools

// Runs says where a tool is answered.
type Runs int

const (
	OnPlane Runs = iota // answered from plane state (cached profiles, stored output)
	OnNode              // forwarded to a node worker
)

// Tool describes one agent-facing tool.
type Tool struct {
	Name    string // method name on the wire, e.g. "fleet.exec"
	Summary string
	Runs    Runs
	Beta1   bool // ships in beta.1
}

// Tool names. These are also the wire method names between plane and node.
const (
	Machines    = "fleet.machines"
	Context     = "fleet.context"
	Snapshot    = "fleet.snapshot"
	Metrics     = "fleet.metrics"
	Storage     = "fleet.storage"
	Exec        = "fleet.exec"
	ExecMany    = "fleet.exec_many"
	Job         = "fleet.job"
	Output      = "fleet.output"
	Shell       = "fleet.shell"
	Read        = "fleet.read"
	Write       = "fleet.write"
	Ls          = "fleet.ls"
	Sync        = "fleet.sync"
	Download    = "fleet.download"
	Copy        = "fleet.copy"
	SecretsList = "fleet.secrets.list"
	Ports       = "fleet.ports"
	Screenshot  = "fleet.screenshot"
)

// All lists every tool in the design spec, in the order agents should see
// them.
var All = []Tool{
	{Machines, "List nodes: OS, arch, shell, toolchains, tags, online status", OnPlane, true},
	{Context, "Return a node's profile and its FLEET.md", OnPlane, true},
	{Snapshot, "One-call health overview of a node", OnNode, true},
	{Metrics, "A node's CPU, memory, disk and network over time", OnPlane, false},
	{Storage, "Disk space across nodes, and what takes it in a directory", OnNode, false},
	{Exec, "Run a command, a list of commands, or a script on a node", OnNode, true},
	{ExecMany, "Run the same command on several nodes in parallel", OnNode, true},
	{Job, "Check, wait on, tail or cancel a background job", OnNode, true},
	{Output, "Fetch the full stored output of a trimmed result", OnPlane, true},
	{Shell, "Persistent session keeping cwd and env", OnNode, true},
	{Read, "Read a file on a node", OnNode, true},
	{Write, "Write a file on a node", OnNode, true},
	{Ls, "List a directory on a node", OnNode, true},
	{Sync, "Push a project to a node workspace, sending deltas only", OnNode, true},
	{Download, "Pull files or artifacts back to the main machine", OnNode, true},
	{Copy, "Copy a file or directory from one node to another", OnNode, false},
	{SecretsList, "Secret names available on a node", OnPlane, true},
	{Ports, "Forward a remote port locally", OnNode, false},
	{Screenshot, "Capture a GUI node's screen", OnNode, false},
}

// Lookup returns the tool named name.
func Lookup(name string) (Tool, bool) {
	for _, t := range All {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}
