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
