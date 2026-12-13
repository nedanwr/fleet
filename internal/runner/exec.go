package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/tools"
)

// state is what a shell session carries from one command to the next.
type state struct {
	cwd string
	env []string
}

// step is one command of a job. Fields after the buffers are guarded by the
// job's mutex.
type step struct {
	command  string // what runs
	display  string // what results show
	elevated bool
	stdout   *capBuf
	stderr   *capBuf

	started, ended time.Time
	exit           int
	running        bool
	skipped        bool
	timedOut       bool
	err            string
}

// job is a command run: one or more steps, in the foreground or background.
type job struct {
	id      string
	sh      shell
	started time.Time
	cancel  context.CancelFunc
	done    chan struct{}

	mu        sync.Mutex
	steps     []*step
	state     string
	ended     time.Time
	cancelled bool
}

func (j *job) stop() {
	j.mu.Lock()
	if j.state == tools.JobRunning {
		j.cancelled = true
	}
	j.mu.Unlock()
	j.cancel()
}

func (j *job) finished() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

func newID(prefix string) string {
	b := make([]byte, 4)
	rand.Read(b) //nolint:errcheck // never fails
	return prefix + hex.EncodeToString(b)
}

// stripSudo turns "sudo cmd" into an elevated "cmd". With sudo flags (such as
// -u postgres) the command is kept whole: root runs sudo without a password.
func stripSudo(command string) (string, bool) {
	t := strings.TrimLeft(command, " \t")
	if !strings.HasPrefix(t, "sudo ") && !strings.HasPrefix(t, "sudo\t") {
		return command, false
	}
	rest := strings.TrimLeft(t[len("sudo"):], " \t")
	if strings.HasPrefix(rest, "-") {
		return t, true
	}
	return rest, true
}

func (r *Runner) newStep(command, display string, elevate bool) *step {
	s := &step{command: command, display: display, elevated: elevate,
		stdout: newCapBuf(r.headCap, r.tailCap), stderr: newCapBuf(r.headCap, r.tailCap)}
	if c, sudo := stripSudo(command); sudo {
		s.command, s.elevated = c, true
	}
	return s
}

// buildSteps validates an ExecRequest and turns it into steps.
func (r *Runner) buildSteps(req tools.ExecRequest) ([]*step, error) {
	set := 0
	for _, ok := range []bool{req.Command != "", len(req.Commands) > 0, req.Script != ""} {
		if ok {
			set++
		}
	}
	if set != 1 {
		return nil, badRequest("set exactly one of command, commands and script")
	}
	var steps []*step
	switch {
	case req.Command != "":
		steps = append(steps, r.newStep(req.Command, req.Command, req.Elevate))
	case req.Script != "":
		steps = append(steps, r.newStep(req.Script, req.Script, req.Elevate))
	default:
		if len(req.Commands) > 100 {
			return nil, badRequest("at most 100 commands per call")
		}
		for _, c := range req.Commands {
			if strings.TrimSpace(c) == "" {
				return nil, badRequest("commands must not be empty")
			}
			steps = append(steps, r.newStep(c, c, req.Elevate))
		}
	}
	for _, s := range steps {
		if strings.ContainsRune(s.command, 0) {
			return nil, badRequest("command contains a NUL byte")
		}
	}
	return steps, validEnv(req.Env)
}

func (r *Runner) exec(ctx context.Context, call *node.Call, req tools.ExecRequest) (*tools.ExecResult, error) {
	steps, err := r.buildSteps(req)
	if err != nil {
		return nil, err
	}
	wait, err := duration(req.WaitMS, tools.DefaultWait, tools.MaxWait, "wait_ms")
	if err != nil {
		return nil, err
	}
	timeout, err := duration(req.TimeoutMS, tools.DefaultTimeout, tools.MaxTimeout, "timeout_ms")
	if err != nil {
		return nil, err
	}
	sh, err := findShell(req.Shell)
	if err != nil {
		return nil, badRequest("%v", err)
	}
	cwd, err := r.dir(req.Cwd)
	if err != nil {
		return nil, err
	}
	env, err := r.resolveSecrets(ctx, call, req.Env)
	if err != nil {
		return nil, err
	}
	st := &state{cwd: cwd, env: slices.Clone(r.env(sh))}
	for k, v := range env {
		st.env = setEnv(st.env, k, v)
	}
	stopOnError := req.StopOnError == nil || *req.StopOnError

	j := r.startJob(sh, steps, st, timeout, stopOnError, env, req.Reason)
	if req.Background {
		return r.result(ctx, call, j, 0)
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-j.done:
		r.forget(j.id)
		res, err := r.result(ctx, call, j, 0)
		if res != nil {
			res.Job = ""
		}
		return res, err
	case <-t.C:
		// Still running: hand back the job so the agent can carry on.
		return r.result(ctx, call, j, 50)
	case <-ctx.Done():
		j.stop()
		<-j.done
		r.forget(j.id)
		return nil, &proto.Error{Code: proto.CodeCancelled, Message: "cancelled; the command was killed"}
	}
}

// startJob registers a job and runs its steps in the background.
func (r *Runner) startJob(sh shell, steps []*step, st *state, timeout time.Duration, stopOnError bool,
	env map[string]string, reason string) *job {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	j := &job{id: newID("j-"), sh: sh, started: time.Now(), cancel: cancel, done: make(chan struct{}),
		steps: steps, state: tools.JobRunning}
	// Admission, registration and running.Add happen under one lock, so
	// Close either sees the job (and cancels it) or the job sees closed.
	r.mu.Lock()
	closed := r.closed
	if !closed {
		r.running.Add(1)
	}
	r.registerLocked(j)
	r.mu.Unlock()
	if closed {
		// Closing: the job ends at once, cancelled, without running.
		j.stop()
		r.runJob(ctx, j, st, stopOnError, env, reason)
		return j
	}
	go func() {
		defer r.running.Done()
		defer cancel()
		r.runJob(ctx, j, st, stopOnError, env, reason)
	}()
	return j
}

// track admits a job that its handler runs itself (shell and snapshot), so
// Close can cancel it and wait for the handler. The handler defers release.
// After Close the job is stopped at once, so it ends cancelled without running.
func (r *Runner) track(j *job) (release func()) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		j.stop()
		return func() {}
	}
	r.running.Add(1)
	r.inline[j] = struct{}{}
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.inline, j)
		r.mu.Unlock()
		r.running.Done()
	}
}

// Close cancels the running jobs and inline commands and waits until they,
// their commands and their handlers have ended. Jobs started afterwards are
// cancelled before they run.
func (r *Runner) Close() {
	r.mu.Lock()
	r.closed = true
	jobs := make([]*job, 0, len(r.jobs)+len(r.inline))
	for _, j := range r.jobs {
		jobs = append(jobs, j)
	}
	for j := range r.inline {
		jobs = append(jobs, j)
	}
	r.mu.Unlock()
	for _, j := range jobs {
		j.stop()
	}
	r.running.Wait()
}

func (r *Runner) runJob(ctx context.Context, j *job, st *state, stopOnError bool, env map[string]string, reason string) {
	defer close(j.done)
	failed := false
	for _, s := range j.steps {
		if ctx.Err() != nil || (failed && stopOnError) {
			j.mu.Lock()
			s.skipped = true
			j.mu.Unlock()
			continue
		}
		r.runStep(ctx, j, s, st, env, reason)
		j.mu.Lock()
		failed = failed || s.exit != 0 || s.err != "" || s.timedOut
		j.mu.Unlock()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.ended = time.Now()
	switch {
	case j.cancelled:
		j.state = tools.JobCancelled
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		j.state = tools.JobTimedOut
	case ctx.Err() != nil:
		j.state = tools.JobCancelled
	default:
		j.state = tools.JobDone
	}
}

// runStep runs one step, updating st with the shell's directory and
// environment afterwards (except for elevated steps, which run elsewhere).
func (r *Runner) runStep(ctx context.Context, j *job, s *step, st *state, env map[string]string, reason string) {
	j.mu.Lock()
	s.started, s.running = time.Now(), true
	j.mu.Unlock()

	var (
		exit     int
		timedOut bool
		err      error
	)
	if s.elevated {
		exit, timedOut, err = r.runElevated(ctx, j.sh, st, s, env, reason)
	} else {
		exit, err = r.runLocal(ctx, j.sh, st, s.command, s.stdout, s.stderr)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		timedOut = true
	}

	j.mu.Lock()
	defer j.mu.Unlock()
	s.ended, s.running, s.exit, s.timedOut = time.Now(), false, exit, timedOut
	if err != nil {
		s.err = err.Error()
		if s.exit == 0 {
			s.exit = -1
		}
	}
}

// runLocal runs command in sh as the worker's user and records the shell's
// final directory and environment into st.
func (r *Runner) runLocal(ctx context.Context, sh shell, st *state, command string, stdout, stderr io.Writer) (int, error) {
	script, err := sh.writeScript(command)
	if err != nil {
		return -1, err
	}
	defer os.Remove(script)
	var dump string
	if r.self != "" {
		f, err := os.CreateTemp("", "fleet-state-*")
		if err != nil {
			return -1, err
		}
		f.Close()
		dump = f.Name()
		defer os.Remove(dump)
	}
	argv := sh.wrapped()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = st.cwd
	cmd.Env = append(slices.Clone(st.env), envScript+"="+script)
	if dump != "" {
		cmd.Env = append(cmd.Env, envSelf+"="+r.self, envState+"="+dump)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	setProcAttrs(cmd)
	err = cmd.Run()
	if cmd.ProcessState == nil {
		return -1, fmt.Errorf("starting %s: %w", sh.Name, err)
	}
	if dump != "" {
		if b, err := os.ReadFile(dump); err == nil && len(b) > 0 {
			if cwd, env, err := parseDump(b); err == nil {
				st.cwd, st.env = cwd, env
			}
		}
	}
	return cmd.ProcessState.ExitCode(), nil
}

// errNoSupervisor explains why an unsupervised node cannot elevate.
var errNoSupervisor = errors.New("elevation needs the node supervisor, and this node runs without one ('fleet node run'); install the service to enable it")

func (r *Runner) runElevated(ctx context.Context, sh shell, st *state, s *step, env map[string]string, reason string) (int, bool, error) {
	if r.elevator == nil {
		return -1, false, errNoSupervisor
	}
	timeout := tools.DefaultTimeout
	if dl, ok := ctx.Deadline(); ok {
		timeout = max(time.Until(dl), time.Second)
	}
	if reason == "" {
		reason = "requested by an agent through Fleet"
	}
	exit, timedOut, err := r.elevator.Elevate(ctx, ElevateRequest{
		Argv: sh.direct(s.command), Cwd: st.cwd, Env: env, Timeout: timeout, Reason: reason,
	}, s.stdout, s.stderr)
	if errors.Is(err, context.DeadlineExceeded) {
		return -1, true, nil // the job's deadline passed while the supervisor had it
	}
	if err != nil {
		var pe *proto.Error
		if errors.As(err, &pe) {
			return -1, false, errors.New(pe.Message)
		}
		return -1, false, err
	}
	return exit, timedOut, nil
}

// result describes j and streams its output: everything kept, or the last
// tail lines of each stream when tail > 0.
func (r *Runner) result(ctx context.Context, call *node.Call, j *job, tail int) (*tools.ExecResult, error) {
	j.mu.Lock()
	res := &tools.ExecResult{Job: j.id, State: j.state, Started: j.started, Shell: j.sh.Name, Tail: tail}
	end := j.ended
	if end.IsZero() {
		end = time.Now()
	}
	res.DurationMS = end.Sub(j.started).Milliseconds()
	steps := slices.Clone(j.steps)
	for _, s := range steps {
		sr := tools.StepResult{
			Command: s.display, ExitCode: s.exit, Running: s.running, Skipped: s.skipped,
			TimedOut: s.timedOut, Elevated: s.elevated, Error: s.err,
			StdoutBytes: s.stdout.Len(), StderrBytes: s.stderr.Len(),
		}
		switch {
		case s.running:
			sr.DurationMS = time.Since(s.started).Milliseconds()
		case !s.started.IsZero():
			sr.DurationMS = s.ended.Sub(s.started).Milliseconds()
		}
		if s.started.IsZero() && !s.skipped {
			sr.Running = j.state == tools.JobRunning // queued behind earlier steps
		}
		res.Steps = append(res.Steps, sr)
	}
	j.mu.Unlock()

	for i, s := range steps {
		for _, o := range []struct {
			ch  proto.Channel
			buf *capBuf
			gap *[]int
		}{{proto.ChannelStdout, s.stdout, &res.Steps[i].StdoutGap}, {proto.ChannelStderr, s.stderr, &res.Steps[i].StderrGap}} {
			if o.buf.Len() == 0 {
				continue
			}
			data, gap := o.buf.Bytes()
			if tail > 0 {
				kept := lastLines(data, tail)
				if cut := len(data) - len(kept); gap != nil && gap[1] > cut {
					gap = []int{max(gap[0]-cut, 0), gap[1] - cut}
				} else {
					gap = nil // the lines sent are all after it
				}
				data = kept
			}
			*o.gap = gap
			if err := call.Stream(ctx, proto.StepChannel(o.ch, i), data); err != nil {
				return nil, err
			}
		}
	}
	return res, nil
}

// Job retention on the node.
const (
	keepJobsFor  = 24 * time.Hour
	maxKeptJobs  = 50
	maxShellIdle = 2 * time.Hour
	maxSessions  = 32
)

// registerLocked adds j to the job table, pruning old finished jobs. The
// caller holds r.mu.
func (r *Runner) registerLocked(j *job) {
	var finished []*job
	for id, o := range r.jobs {
		if !o.finished() {
			continue
		}
		o.mu.Lock()
		ended := o.ended
		o.mu.Unlock()
		if time.Since(ended) > keepJobsFor {
			delete(r.jobs, id)
			continue
		}
		finished = append(finished, o)
	}
	if len(finished) >= maxKeptJobs {
		sort.Slice(finished, func(a, b int) bool { return finished[a].started.Before(finished[b].started) })
		for _, o := range finished[:len(finished)-maxKeptJobs+1] {
			delete(r.jobs, o.id)
		}
	}
	r.jobs[j.id] = j
}

func (r *Runner) forget(id string) {
	r.mu.Lock()
	delete(r.jobs, id)
	r.mu.Unlock()
}

func (r *Runner) lookup(id string) (*job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[id]
	if j == nil {
		return nil, proto.Errorf(proto.CodeNotFound, "no job %q on this node (jobs are kept for %s after they finish, and do not survive a node restart)", id, keepJobsFor)
	}
	return j, nil
}

func (r *Runner) job(ctx context.Context, call *node.Call, req tools.JobRequest) (any, error) {
	if req.Action == "list" {
		return r.listJobs(), nil
	}
	if req.ID == "" {
		return nil, badRequest("id is required for %q", req.Action)
	}
	j, err := r.lookup(req.ID)
	if err != nil {
		return nil, err
	}
	switch req.Action {
	case "status":
	case "wait":
		wait, err := duration(req.WaitMS, tools.DefaultWait, tools.MaxWait, "wait_ms")
		if err != nil {
			return nil, err
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-j.done:
		case <-t.C:
		case <-ctx.Done():
			return nil, &proto.Error{Code: proto.CodeCancelled, Message: "cancelled while waiting; the job keeps running"}
		}
	case "tail":
		n := req.Lines
		if n <= 0 {
			n = 50
		}
		return r.result(ctx, call, j, min(n, 2000))
	case "cancel":
		j.stop()
		select {
		case <-j.done:
		case <-time.After(10 * time.Second):
		}
	default:
		return nil, badRequest("unknown job action %q; use list, status, wait, tail or cancel", req.Action)
	}
	tail := 0
	if !j.finished() {
		tail = 50
	}
	return r.result(ctx, call, j, tail)
}

func (r *Runner) listJobs() tools.JobList {
	r.mu.Lock()
	jobs := make([]*job, 0, len(r.jobs))
	for _, j := range r.jobs {
		jobs = append(jobs, j)
	}
	r.mu.Unlock()
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].started.After(jobs[b].started) })
	out := tools.JobList{Jobs: []tools.JobInfo{}}
	for _, j := range jobs {
		j.mu.Lock()
		info := tools.JobInfo{ID: j.id, State: j.state, Started: j.started, ExitCode: -1}
		end := j.ended
		if end.IsZero() {
			end = time.Now()
		}
		info.DurationMS = end.Sub(j.started).Milliseconds()
		info.Command = j.steps[0].display
		if len(j.steps) > 1 {
			info.Command += fmt.Sprintf(" (+%d more)", len(j.steps)-1)
		}
		for _, s := range j.steps {
			info.Elevated = info.Elevated || s.elevated
			if !s.skipped && !s.started.IsZero() && !s.running {
				info.ExitCode = s.exit
			}
		}
		j.mu.Unlock()
		out.Jobs = append(out.Jobs, info)
	}
	return out
}
