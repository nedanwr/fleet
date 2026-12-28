package tools

import (
	"strings"
	"time"
)

// This file holds the plane–node wire types for the tools that run on a
// node. Output (stdout, stderr, file contents) never travels in these bodies:
// it is sent as proto stream frames ahead of the response, on
// proto.StepChannel(proto.ChannelStdout, i) and friends for command steps
// and on proto.ChannelData for files.

// MCPName is the name a tool is exposed under over MCP. Agent APIs only
// allow [A-Za-z0-9_-] in tool names, so dots become underscores:
// "fleet.exec" is "fleet_exec".
func MCPName(name string) string { return strings.ReplaceAll(name, ".", "_") }

// Exec and job limits.
const (
	DefaultWait     = 50 * time.Second // below common MCP client tool timeouts (Codex: 60s)
	MaxWait         = 10 * time.Minute
	DefaultTimeout  = 30 * time.Minute
	MaxTimeout      = 24 * time.Hour
	DefaultShellRun = 50 * time.Second
)

// ExecRequest runs one command, a list of commands, or a script. Exactly one
// of Command, Commands and Script is set. Commands run in order in one
// throwaway shell session, so a cd or export in one step carries into the
// next.
type ExecRequest struct {
	Command  string            `json:"command,omitempty"`
	Commands []string          `json:"commands,omitempty"`
	Script   string            `json:"script,omitempty"`
	Shell    string            `json:"shell,omitempty"` // sh, bash, zsh, dash, powershell or pwsh; default per OS
	Cwd      string            `json:"cwd,omitempty"`   // default: the node's workspace
	Env      map[string]string `json:"env,omitempty"`
	// StopOnError stops a command list at the first failing step. Nil
	// means true.
	StopOnError *bool `json:"stop_on_error,omitempty"`
	// Background returns at once with a job ID. Otherwise the call waits up
	// to WaitMS and, if the command is still running then, returns its job
	// ID with the output so far; the command keeps running either way.
	Background bool  `json:"background,omitempty"`
	WaitMS     int64 `json:"wait_ms,omitempty"`    // default DefaultWait
	TimeoutMS  int64 `json:"timeout_ms,omitempty"` // kill after this long; default DefaultTimeout
	// Elevate runs every step as root/SYSTEM through the supervisor. A step
	// starting with "sudo " is elevated on its own.
	Elevate bool   `json:"elevate,omitempty"`
	Reason  string `json:"reason,omitempty"` // shown if elevation needs approval
}

// Job states.
const (
	JobRunning   = "running"
	JobDone      = "done"
	JobCancelled = "cancelled"
	JobTimedOut  = "timed_out"
)

// ExecResult describes a command run, finished or not. Each step's output
// arrives on its step channels.
type ExecResult struct {
	Job        string       `json:"job,omitempty"` // set while the job is kept on the node
	State      string       `json:"state"`
	Started    time.Time    `json:"started"`
	DurationMS int64        `json:"duration_ms"`
	Steps      []StepResult `json:"steps"`
	Shell      string       `json:"shell,omitempty"`
	// Tail is set when only the last lines of output were sent.
	Tail int `json:"tail,omitempty"`
}

// ExitCode is the exit code of the last step that ran, or -1.
func (r *ExecResult) ExitCode() int {
	for i := len(r.Steps) - 1; i >= 0; i-- {
		if s := r.Steps[i]; !s.Skipped && !s.Running {
			return s.ExitCode
		}
	}
	return -1
}

// Failed reports whether any step failed.
func (r *ExecResult) Failed() bool {
	for _, s := range r.Steps {
		if s.Failed() {
			return true
		}
	}
	return r.State == JobTimedOut || r.State == JobCancelled
}

// StepResult is one step of an ExecResult.
type StepResult struct {
	Command     string `json:"command"`
	ExitCode    int    `json:"exit_code"`
	DurationMS  int64  `json:"duration_ms"`
	Running     bool   `json:"running,omitempty"`
	Skipped     bool   `json:"skipped,omitempty"` // an earlier step failed
	TimedOut    bool   `json:"timed_out,omitempty"`
	Elevated    bool   `json:"elevated,omitempty"`
	Error       string `json:"error,omitempty"`        // could not run at all
	StdoutBytes int64  `json:"stdout_bytes,omitempty"` // produced, including any the node dropped
	StderrBytes int64  `json:"stderr_bytes,omitempty"`
	// Where the node dropped the middle of a stream: the note it put there
	// starts at [0] and ends at [1] in the bytes sent.
	StdoutGap []int `json:"stdout_gap,omitempty"`
	StderrGap []int `json:"stderr_gap,omitempty"`
}

// Failed reports whether the step ran and failed, or could not run.
func (s StepResult) Failed() bool {
	return !s.Skipped && !s.Running && (s.ExitCode != 0 || s.TimedOut || s.Error != "")
}

// JobRequest acts on background jobs.
type JobRequest struct {
	Action string `json:"action"` // list, status, wait, tail or cancel
	ID     string `json:"id,omitempty"`
	WaitMS int64  `json:"wait_ms,omitempty"` // wait: default DefaultWait
	Lines  int    `json:"lines,omitempty"`   // tail: default 50
}

// JobList answers JobRequest{Action: "list"}.
type JobList struct {
	Jobs []JobInfo `json:"jobs"`
}

// JobInfo summarises a job.
type JobInfo struct {
	ID         string    `json:"id"`
	Command    string    `json:"command"`
	State      string    `json:"state"`
	Started    time.Time `json:"started"`
	DurationMS int64     `json:"duration_ms"`
	ExitCode   int       `json:"exit_code"`
	Elevated   bool      `json:"elevated,omitempty"`
}

// ShellRequest runs a command in a persistent session that keeps its
// working directory and exported environment between calls.
type ShellRequest struct {
	Action    string            `json:"action,omitempty"`  // run (default), close or list
	Session   string            `json:"session,omitempty"` // empty: open a new one
	Command   string            `json:"command,omitempty"`
	Shell     string            `json:"shell,omitempty"` // new sessions only
	Cwd       string            `json:"cwd,omitempty"`   // new sessions only
	Env       map[string]string `json:"env,omitempty"`   // set before running
	TimeoutMS int64             `json:"timeout_ms,omitempty"`
	Elevate   bool              `json:"elevate,omitempty"`
	Reason    string            `json:"reason,omitempty"`
}

// ShellResult answers a ShellRequest. Run results carry their output on step
// channel 0.
type ShellResult struct {
	Session  string      `json:"session,omitempty"`
	Cwd      string      `json:"cwd,omitempty"`
	Shell    string      `json:"shell,omitempty"`
	Result   *ExecResult `json:"result,omitempty"`
	Sessions []ShellInfo `json:"sessions,omitempty"`
	Closed   bool        `json:"closed,omitempty"`
}

// ShellInfo describes an open session.
type ShellInfo struct {
	ID       string    `json:"id"`
	Shell    string    `json:"shell"`
	Cwd      string    `json:"cwd"`
	LastUsed time.Time `json:"last_used"`
}

// SnapshotRequest asks for a health overview.
type SnapshotRequest struct {
	Elevate bool   `json:"elevate,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// StorageLimit is how long a storage scan measures before it returns what
// it has as partial, and StorageAutoLimit how long an automatic one does;
// StorageTop is how many entries it returns.
const (
	StorageLimit     = 35 * time.Second
	StorageAutoLimit = 5 * time.Minute
	StorageTop       = 20
)

// StorageRequest asks what takes the space directly inside a directory.
type StorageRequest struct {
	Path    string `json:"path"` // relative paths are under the workspace
	Elevate bool   `json:"elevate,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Auto is a scan nobody waits for: it may take StorageAutoLimit, and
	// gives way to one without Auto.
	Auto bool `json:"auto,omitempty"`
}

// StorageResult answers a StorageRequest. Sizes are in bytes: space on disk
// on Unix, file length on Windows.
type StorageResult struct {
	Path       string         `json:"path"` // the directory, links resolved
	Total      uint64         `json:"total"`
	Entries    []StorageEntry `json:"entries"`    // the StorageTop largest, largest first
	Unreadable int            `json:"unreadable"` // files or folders that could not be read
	Partial    bool           `json:"partial"`    // the time limit cut the scan short
}

// StorageEntry is one entry of a scanned directory, with everything beneath
// it.
type StorageEntry struct {
	Name string `json:"name"`
	Size uint64 `json:"size"`
}

// ReadRequest reads part of a file. Relative paths are taken from the
// node's workspace; a leading ~ is the run identity's home.
type ReadRequest struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset,omitempty"`
	Length int64  `json:"length,omitempty"` // default DefaultReadLength
}

// Read limits.
const (
	DefaultReadLength = 64 << 10
	MaxReadLength     = 4 << 20
	MaxWriteSize      = 64 << 20
)

// ReadResult describes what was read; the bytes arrive on proto.ChannelData.
type ReadResult struct {
	Path    string    `json:"path"` // absolute
	Size    int64     `json:"size"`
	Offset  int64     `json:"offset"`
	Length  int64     `json:"length"` // bytes sent
	ModTime time.Time `json:"mod_time"`
	Mode    string    `json:"mode"`
}

// Write modes.
const (
	WriteOverwrite = "overwrite"
	WriteAppend    = "append"
	WriteCreate    = "create" // fail if the file exists
)

// WriteRequest writes a file. The content follows the request as
// proto.ChannelData stream frames, ending with an EOF frame.
type WriteRequest struct {
	Path   string `json:"path"`
	Mode   string `json:"mode,omitempty"` // default WriteOverwrite
	Mkdirs bool   `json:"mkdirs,omitempty"`
	Perm   string `json:"perm,omitempty"` // octal, e.g. "0755"; new files only
	Size   int64  `json:"size"`
}

// WriteResult answers a WriteRequest.
type WriteResult struct {
	Path    string `json:"path"`
	Bytes   int64  `json:"bytes"`
	Created bool   `json:"created,omitempty"`
}

// LsRequest lists a directory.
type LsRequest struct {
	Path  string `json:"path,omitempty"`  // default: the workspace
	Depth int    `json:"depth,omitempty"` // default 1 (no recursion), max 6
	All   bool   `json:"all,omitempty"`   // include dotfiles
	Limit int    `json:"limit,omitempty"` // default 500, max 5000
}

// LsResult answers an LsRequest.
type LsResult struct {
	Path      string  `json:"path"`
	Entries   []Entry `json:"entries"`
	Truncated bool    `json:"truncated,omitempty"`
}

// Entry is one directory entry; Name is relative to the listed path.
type Entry struct {
	Name    string    `json:"name"`
	Type    string    `json:"type"` // file, dir, link or other
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	ModTime time.Time `json:"mod_time"`
	Target  string    `json:"target,omitempty"` // symlink target
}

// SecretScheme prefixes an environment value that names a vault secret,
// e.g. env {"PGPASSWORD": "secret://prod-db"}. The worker resolves it from
// the plane when the command starts; the value never reaches the agent.
const SecretScheme = "secret://"

// SecretRef returns the secret name in an environment value, if it is a
// reference.
func SecretRef(v string) (string, bool) {
	name, ok := strings.CutPrefix(v, SecretScheme)
	return name, ok && name != ""
}

// Sync actions. A sync is two calls: plan sends the source manifest and
// learns what the node lacks; apply sends just those files and the
// deletions.
const (
	SyncPlan  = "plan"
	SyncApply = "apply"
)

// SyncRequest is a fleet.sync call. Its input is a transfer stream (see
// package xfer): for plan, a header holding the SyncManifest; for apply, a
// SyncApplyHeader followed by a tar of the files to write.
type SyncRequest struct {
	Action string `json:"action"`
	// Dest is the destination directory; relative paths are under the
	// workspace. Default: the workspace's subdirectory Name.
	Dest string `json:"dest,omitempty"`
	Name string `json:"name,omitempty"`
	// Delete removes files the source no longer has that an earlier sync
	// wrote. The node only deletes in a destination fleet_sync created (or
	// an empty one), and never touches files the source's ignore rules
	// cover.
	Delete bool `json:"delete,omitempty"`
	// Ticket is for the parts of big files, whose content the input leaves
	// out (see package gateway).
	Ticket string `json:"ticket,omitempty"`
}

// SyncEntry is one file or symlink of a source tree.
type SyncEntry struct {
	Path string `json:"p"` // slash-separated, relative to the source root
	Size int64  `json:"s,omitempty"`
	Exec bool   `json:"x,omitempty"`
	Hash string `json:"h,omitempty"` // files: truncated SHA-256, hex
	Link string `json:"l,omitempty"` // symlinks: the target
}

// SyncManifest describes a source tree.
type SyncManifest struct {
	Entries []SyncEntry `json:"entries"`
	// Ignore holds the ignore rules found in the source, by directory
	// ("" is the root), so the node leaves the same paths alone.
	Ignore  map[string]string `json:"ignore,omitempty"`
	Exclude []string          `json:"exclude,omitempty"`
}

// SyncPlanResult answers a plan call.
type SyncPlanResult struct {
	Dest      string   `json:"dest"` // absolute
	Need      []string `json:"need,omitempty"`
	Remove    []string `json:"remove,omitempty"`
	Unchanged int      `json:"unchanged"`
	// Kept counts files only the node has that are left in place: delete
	// was off, the destination was not created by fleet_sync, or no sync
	// wrote them.
	Kept    int  `json:"kept,omitempty"`
	Managed bool `json:"managed,omitempty"` // deletions are allowed in Dest
	// Unlisted: Dest's marker, from an older node, does not list the files
	// syncs wrote, so nothing there is deleted; an apply starts the list.
	Unlisted bool `json:"unlisted,omitempty"`
	// Resume is the file in Need of which the node has the first Offset
	// bytes. Sent last, it needs only the rest.
	Resume string `json:"resume,omitempty"`
	Offset int64  `json:"offset,omitempty"`
}

// SyncApplyHeader leads an apply call's input.
type SyncApplyHeader struct {
	Remove  []string          `json:"remove,omitempty"`
	Ignore  map[string]string `json:"ignore,omitempty"`
	Exclude []string          `json:"exclude,omitempty"`
}

// SyncResult answers an apply call.
type SyncResult struct {
	Dest    string   `json:"dest"`
	Written int      `json:"written"`
	Bytes   int64    `json:"bytes"`
	Removed int      `json:"removed"`
	Skipped []string `json:"skipped,omitempty"` // entries the node could not create, with why
}

// Transfer limits.
const (
	MaxManifest         = 256 << 20 // uncompressed sync manifest
	DefaultDownloadSize = 1 << 30
	MaxDownloadSize     = 16 << 30
)

// DownloadRequest pulls a file or directory from the node. The node streams
// a transfer stream on proto.ChannelData (a DownloadHeader, then a tar of
// the contents, named relative to Path) and answers with a DownloadResult.
type DownloadRequest struct {
	Path    string   `json:"path"`
	Exclude []string `json:"exclude,omitempty"` // gitignore-style patterns, for directories
	// MaxBytes stops the transfer when the content exceeds it. Default
	// DefaultDownloadSize.
	MaxBytes int64 `json:"max_bytes,omitempty"`
	// Ticket, if set, has the node send big files in parts.
	Ticket string `json:"ticket,omitempty"`
}

// DownloadHeader leads a download stream.
type DownloadHeader struct {
	Path string `json:"path"` // absolute
	Dir  bool   `json:"dir,omitempty"`
}

// DownloadResult answers a DownloadRequest.
type DownloadResult struct {
	Path    string   `json:"path"`
	Dir     bool     `json:"dir,omitempty"`
	Files   int      `json:"files"`
	Bytes   int64    `json:"bytes"`
	Skipped []string `json:"skipped,omitempty"` // unreadable entries, with why
}

// CopyRequest is the receiving half of a copy between nodes: its input is
// the source node's download stream, written at Dest as fleet_download
// writes it.
type CopyRequest struct {
	Dest     string `json:"dest"`
	MaxBytes int64  `json:"max_bytes"` // the limit the source was given
	Ticket   string `json:"ticket,omitempty"`
}

// CopyResult answers a CopyRequest.
type CopyResult struct {
	Path    string   `json:"path"` // the file or directory written, absolute
	Files   int      `json:"files"`
	Skipped []string `json:"skipped,omitempty"` // symlinks not created, with why
}
