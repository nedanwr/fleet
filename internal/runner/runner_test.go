package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/tools"
)

// TestMain lets the test binary stand in for the node binary's hidden
// env-dump command, which wrapped commands run on exit.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == EnvDumpCommand {
		os.Exit(EnvDump(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == StorageScanCommand {
		if filepath.Base(os.Args[len(os.Args)-1]) == "hang" {
			time.Sleep(time.Minute)
		}
		os.Exit(StorageScan(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func newRunner(t *testing.T) *Runner {
	t.Helper()
	return New(Options{Workspace: t.TempDir(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HeadCap: 64, TailCap: 64})
}

func TestCapBuf(t *testing.T) {
	b := newCapBuf(10, 10)
	b.Write([]byte("0123456789")) // fills the head
	b.Write([]byte(strings.Repeat("x", 100)))
	b.Write([]byte("abcdefghij"))
	if b.Len() != 120 {
		t.Fatalf("len %d", b.Len())
	}
	out, gap := b.Bytes()
	if got := string(out); !strings.HasPrefix(got, "0123456789\n[fleet: 100 bytes omitted") || len(gap) != 2 ||
		got[:gap[0]] != "0123456789" || got[gap[1]:] != "abcdefghij" {
		t.Fatalf("got %q, gap %v", got, gap)
	}
	small := newCapBuf(10, 10)
	small.Write([]byte("hello"))
	if out, gap := small.Bytes(); string(out) != "hello" || gap != nil {
		t.Fatalf("small: %q %v", out, gap)
	}
}

func TestLastLines(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"a\nb\nc\n", 2, "b\nc\n"},
		{"a\nb\nc", 2, "b\nc"},
		{"a\nb\nc\n", 5, "a\nb\nc\n"},
		{"single", 1, "single"},
		{"", 3, ""},
	}
	for _, c := range cases {
		if got := string(lastLines([]byte(c.in), c.n)); got != c.want {
			t.Errorf("lastLines(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

func TestStripSudo(t *testing.T) {
	cases := []struct {
		in, out string
		elev    bool
	}{
		{"sudo systemctl restart nginx", "systemctl restart nginx", true},
		{"  sudo  apt update", "apt update", true},
		{"sudo -u postgres psql", "sudo -u postgres psql", true},
		{"sudoku", "sudoku", false},
		{"echo sudo", "echo sudo", false},
	}
	for _, c := range cases {
		out, elev := stripSudo(c.in)
		if out != c.out || elev != c.elev {
			t.Errorf("stripSudo(%q) = %q, %v", c.in, out, elev)
		}
	}
}

func TestParseDump(t *testing.T) {
	cwd, env, err := parseDump([]byte("/tmp/x\x00A=1\x00FLEET_STATE=/s\x00PWD=/tmp/x\x00MULTI=a\nb\x00"))
	if err != nil || cwd != "/tmp/x" {
		t.Fatal(cwd, err)
	}
	if !slices.Equal(env, []string{"A=1", "MULTI=a\nb"}) {
		t.Fatalf("env %q", env)
	}
}

func posixOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
}

// A session carries cwd and exported variables from one command to the next.
func TestSessionState(t *testing.T) {
	posixOnly(t)
	r := newRunner(t)
	sh, err := findShell("sh")
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(r.workspace, "sub dir")
	os.Mkdir(sub, 0o755)
	st := &state{cwd: r.workspace, env: os.Environ()}
	var out bytes.Buffer
	ctx := context.Background()
	if code, err := r.runLocal(ctx, sh, st, `cd "sub dir" && export GREETING='hello
world'`, &out, &out); err != nil || code != 0 {
		t.Fatalf("exit %d, %v: %s", code, err, out.String())
	}
	if real, _ := filepath.EvalSymlinks(sub); st.cwd != sub && st.cwd != real {
		t.Fatalf("cwd %q, want %q", st.cwd, sub)
	}
	out.Reset()
	if code, _ := r.runLocal(ctx, sh, st, `echo "$GREETING"; pwd; exit 3`, &out, &out); code != 3 {
		t.Fatalf("exit %d", code)
	}
	if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); len(lines) != 3 || lines[0] != "hello" ||
		lines[1] != "world" || !strings.HasSuffix(lines[2], "sub dir") {
		t.Fatalf("output %q", out.String())
	}
	if getEnv(st.env, envState) != "" || getEnv(st.env, envScript) != "" {
		t.Fatal("wrapper variables leaked into the session")
	}
}

// Listing drops sessions idle past the limit, as a run would.
func TestListSkipsIdleSessions(t *testing.T) {
	r := newRunner(t)
	r.sessions["s-old"] = &session{id: "s-old", lastUsed: time.Now().Add(-maxShellIdle - time.Minute)}
	r.sessions["s-new"] = &session{id: "s-new", lastUsed: time.Now()}
	if got := r.listSessions(); len(got) != 1 || got[0].ID != "s-new" {
		t.Fatalf("listed %+v", got)
	}
	if _, ok := r.sessions["s-old"]; ok {
		t.Fatal("idle session still held")
	}
}

func TestJobSteps(t *testing.T) {
	posixOnly(t)
	r := newRunner(t)
	steps, err := r.buildSteps(tools.ExecRequest{Commands: []string{"mkdir -p a && cd a", "pwd", "false", "echo never"}})
	if err != nil {
		t.Fatal(err)
	}
	sh, _ := findShell("")
	j := r.startJob(sh, steps, &state{cwd: r.workspace, env: os.Environ()}, time.Minute, true, nil, "")
	<-j.done
	if j.state != tools.JobDone {
		t.Fatalf("state %s", j.state)
	}
	if out, _ := steps[1].stdout.Bytes(); !strings.HasSuffix(strings.TrimSpace(string(out)), "/a") {
		t.Fatalf("cd did not carry over: %q", out)
	}
	if steps[2].exit != 1 || !steps[3].skipped {
		t.Fatalf("stop on error: exit %d skipped %v", steps[2].exit, steps[3].skipped)
	}
}

// PowerShell errors arrive as plain text, not CLIXML or coloured, and a
// command keeps its quotes, both wrapped and run directly (as the supervisor
// does). Runs once per installed PowerShell.
func TestPowerShellCommand(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("PowerShell test")
	}
	for _, name := range []string{"powershell", "pwsh"} {
		if sh, err := findShell(name); err == nil {
			t.Run(name, func(t *testing.T) { testPowerShell(t, sh) })
		}
	}
}

func testPowerShell(t *testing.T, sh shell) {
	const command = `Write-Output "it's \a ""quoted"" café\"; Write-Error boom`
	check := func(stdout, stderr []byte) {
		t.Helper()
		if e := string(stderr); strings.TrimSpace(string(stdout)) != `it's \a "quoted" café\` ||
			!strings.Contains(e, "boom") || strings.Contains(e, "CLIXML") || strings.Contains(e, "__fleet_ok") || strings.Contains(e, "FLEET_SCRIPT") || strings.Contains(e, "\x1b") {
			t.Fatalf("stdout %q stderr %q", stdout, stderr)
		}
	}
	// Default caps: the error text is longer than newRunner keeps.
	r := New(Options{Workspace: t.TempDir(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	steps, _ := r.buildSteps(tools.ExecRequest{Command: command})
	<-r.startJob(sh, steps, &state{cwd: r.workspace, env: os.Environ()}, time.Minute, true, nil, "").done
	stdout, _ := steps[0].stdout.Bytes()
	stderr, _ := steps[0].stderr.Bytes()
	check(stdout, stderr)
	if steps[0].exit != 1 {
		t.Fatalf("failing last statement: exit %d", steps[0].exit)
	}

	// The last statement decides, and a native program's own exit code counts
	// even when it wrote to a redirected stderr, run directly too. A session
	// keeps cwd and env.
	st := &state{cwd: r.workspace, env: os.Environ()}
	var out, dout bytes.Buffer
	for _, c := range []struct {
		command string
		exit    int
	}{
		{"mkdir sub > $null; cd sub; $env:GREETING = 'hi'", 0},
		{`Get-Item nope; "ok"`, 0},
		{`cmd /c "echo e 1>&2" 2>&1`, 0},
		{`Get-Item nope; cmd /c "echo e 1>&2" 2>&1`, 0},
		{`cmd /c "echo e 1>&2" 2>&1; Get-Item nope -ErrorAction Ignore`, 1},
		{`if ($true) { cmd /c "echo e 1>&2" 2>&1; Get-Item nope -ErrorAction Ignore }`, 1},
		{`if ($true) { Get-Item nope; cmd /c "echo e 1>&2" 2>&1 }`, 0},
		{"cmd /c exit 3", 3},
		{"exit 5", 5},
		{"throw 'boom'", 1},
		{"cmd /c exit 3; return", 3},
		{"cmd /c exit 3; throw 'boom'", 3},
		{"$env:GREETING = 'ran'; 'ran'; $x =", 1}, // an unfinished line must not run
		{`"$env:GREETING $(Split-Path -Leaf $PWD)"`, 0},
	} {
		out.Reset()
		if code, err := r.runLocal(context.Background(), sh, st, c.command, &out, &out); err != nil || code != c.exit {
			t.Fatalf("%s: exit %d, %v: %s", c.command, code, err, out.String())
		}
		argv := sh.direct(c.command)
		dout.Reset()
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = r.workspace, &dout, io.Discard
		if cmd.Run(); cmd.ProcessState.ExitCode() != c.exit || strings.HasSuffix(c.command, "$x =") && strings.Contains(dout.String(), "ran") {
			t.Fatalf("%s, run directly: exit %d: %s", c.command, cmd.ProcessState.ExitCode(), dout.String())
		}
	}
	if strings.TrimSpace(out.String()) != "hi sub" {
		t.Fatalf("session state not kept: %q", out.String())
	}

	argv := sh.direct(command)
	var errb bytes.Buffer
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stderr = &errb
	stdout, _ = cmd.Output()
	check(stdout, errb.Bytes())
	if cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("failing last statement, run directly: exit %d", cmd.ProcessState.ExitCode())
	}

	// A table is returned, and the text after it.
	const table = "[pscustomobject]@{a='cell'}; 'after'"
	out.Reset()
	r.runLocal(context.Background(), sh, st, table, &out, io.Discard)
	argv = sh.direct(table)
	stdout, _ = exec.Command(argv[0], argv[1:]...).Output()
	for _, got := range []string{out.String(), string(stdout)} {
		if _, rest, _ := strings.Cut(got, "cell"); !strings.Contains(rest, "after") {
			t.Fatalf("table lost: %q", got)
		}
	}

	// Errors give their line in the command, not a file of Fleet's.
	for _, c := range []string{"\nGet-Item nope", "\nif ("} {
		out.Reset()
		r.runLocal(context.Background(), sh, st, c, &out, &out)
		argv := sh.direct(c)
		direct, _ := exec.Command(argv[0], argv[1:]...).CombinedOutput()
		for _, got := range []string{out.String(), string(direct)} {
			if !strings.Contains(got, "command:2") {
				t.Fatalf("%q: %s", c, got)
			}
		}
	}
}

func TestJobTimeout(t *testing.T) {
	posixOnly(t)
	r := newRunner(t)
	steps, _ := r.buildSteps(tools.ExecRequest{Command: "sleep 30 & sleep 30; echo done"})
	sh, _ := findShell("")
	start := time.Now()
	j := r.startJob(sh, steps, &state{cwd: r.workspace, env: os.Environ()}, 300*time.Millisecond, true, nil, "")
	<-j.done
	if j.state != tools.JobTimedOut || !steps[0].timedOut {
		t.Fatalf("state %s timed out %v", j.state, steps[0].timedOut)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("killing the process group took too long")
	}
}

func TestElevationUnavailable(t *testing.T) {
	posixOnly(t)
	r := newRunner(t)
	steps, _ := r.buildSteps(tools.ExecRequest{Command: "sudo id"})
	if !steps[0].elevated || steps[0].command != "id" {
		t.Fatalf("sudo not detected: %+v", steps[0])
	}
	sh, _ := findShell("")
	j := r.startJob(sh, steps, &state{cwd: r.workspace, env: os.Environ()}, time.Minute, true, nil, "")
	<-j.done
	if !strings.Contains(steps[0].err, "supervisor") {
		t.Fatalf("err %q", steps[0].err)
	}

	// An elevated step still running at the job's deadline timed out; it ran.
	r.elevator = hangingElevator{}
	steps, _ = r.buildSteps(tools.ExecRequest{Command: "sudo id"})
	j = r.startJob(sh, steps, &state{cwd: r.workspace, env: os.Environ()}, 50*time.Millisecond, true, nil, "")
	<-j.done
	if steps[0].err != "" || !steps[0].timedOut {
		t.Fatalf("err %q timed out %v", steps[0].err, steps[0].timedOut)
	}
}

func TestDisplayCommand(t *testing.T) {
	ps := shell{Name: "powershell", Path: `C:\WINDOWS\System32\WindowsPowerShell\v1.0\powershell.EXE`}
	script := "Get-Service 'café'\nexit 3"
	// The command is shown exactly, whatever it ends with.
	for _, c := range []string{script, script + "\n", script + "\n\n", script + "\r\n", script + "\r\n\r\n", "", script + psOK} {
		want := `C:\WINDOWS\System32\WindowsPowerShell\v1.0\powershell.EXE -NoProfile -NonInteractive -ExecutionPolicy Bypass -Command ` + c
		if got := DisplayCommand(ps.direct(c)); got != want {
			t.Fatalf("got %q", got)
		}
	}
	// So is a command PowerShell would read differently.
	if argv := ps.direct("\xff"); DisplayCommand(argv) != strings.Join(argv, " ") {
		t.Fatal("invalid UTF-8 decoded")
	}
	// Anything added around the command is shown.
	added := ps.direct(script)
	added[6] += "Remove-Item C:\\ -Recurse\n"
	if got := DisplayCommand(added); got != strings.Join(added, " ") {
		t.Fatalf("got %q", got)
	}
	// Another program given the same arguments may read them differently.
	other := ps.direct(script)
	other[0] = `C:\Temp\other.exe`
	if got := DisplayCommand(other); got != strings.Join(other, " ") {
		t.Fatalf("got %q", got)
	}
	if got := DisplayCommand(shell{Path: "/bin/sh"}.direct("id")); got != "/bin/sh -c id" {
		t.Fatalf("got %q", got)
	}
}

type hangingElevator struct{}

func (hangingElevator) Elevate(ctx context.Context, _ ElevateRequest, _, _ io.Writer) (int, bool, error) {
	<-ctx.Done()
	return -1, false, ctx.Err()
}

func TestPath(t *testing.T) {
	r := newRunner(t)
	if p, _ := r.path("x/y"); p != filepath.Join(r.workspace, "x", "y") {
		t.Fatalf("relative: %s", p)
	}
	if p, _ := r.path("~/z"); r.home != "" && p != filepath.Join(r.home, "z") {
		t.Fatalf("home: %s", p)
	}
	if p, _ := r.path(""); p != r.workspace {
		t.Fatalf("empty: %s", p)
	}
	// path as the last release computed it, and join, which leaves .. in.
	sep, abs := string(filepath.Separator), filepath.Join(r.workspace, "abs")
	for in, want := range map[string][2]string{
		"":            {r.workspace, r.workspace},
		"~":           {filepath.Clean(r.home), filepath.Clean(r.home)},
		"~/x/../y":    {filepath.Join(r.home, "x/../y"), filepath.Clean(r.home) + sep + "x/../y"},
		`~\x\..\y`:    {filepath.Join(r.home, `x\..\y`), filepath.Clean(r.home) + sep + `x\..\y`},
		"a/../b":      {filepath.Join(r.workspace, "a/../b"), r.workspace + sep + "a/../b"},
		abs + "/../c": {filepath.Clean(abs + "/../c"), abs + "/../c"},
	} {
		p, _ := r.path(in)
		j, _ := r.join(in)
		if p != want[0] || j != want[1] {
			t.Errorf("%q: path %q join %q, want %q", in, p, j, want)
		}
	}
}

// Close kills running jobs and waits for them; later jobs never run.
func TestClose(t *testing.T) {
	posixOnly(t)
	r := newRunner(t)
	steps, _ := r.buildSteps(tools.ExecRequest{Command: "sleep 30"})
	sh, _ := findShell("")
	start := time.Now()
	j := r.startJob(sh, steps, &state{cwd: r.workspace, env: os.Environ()}, time.Minute, true, nil, "")
	r.Close()
	if !j.finished() || j.state != tools.JobCancelled {
		t.Fatalf("after Close: finished %v state %s", j.finished(), j.state)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("Close took too long")
	}
	steps, _ = r.buildSteps(tools.ExecRequest{Command: "echo ran"})
	j = r.startJob(sh, steps, &state{cwd: r.workspace, env: os.Environ()}, time.Minute, true, nil, "")
	if !j.finished() || j.state != tools.JobCancelled || !steps[0].skipped {
		t.Fatalf("job after Close: state %s skipped %v", j.state, steps[0].skipped)
	}
}

// TestCloseInline checks that Close cancels commands the shell and snapshot
// handlers run inline, and waits for those handlers to return.
func TestCloseInline(t *testing.T) {
	posixOnly(t)
	r := newRunner(t)
	sh, _ := findShell("")
	// handler mimics shell and snapshot: track the job, run it, then do some
	// work (streaming the result) before returning.
	handler := func(command string, after func()) *job {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		j := &job{sh: sh, started: time.Now(), cancel: cancel, done: make(chan struct{}),
			steps: []*step{r.newStep(command, command, false)}, state: tools.JobRunning}
		defer r.track(j)()
		r.runJob(ctx, j, &state{cwd: r.workspace, env: os.Environ()}, true, nil, "")
		after()
		return j
	}

	var returned atomic.Bool
	jc := make(chan *job, 1)
	go func() {
		jc <- handler("sleep 30", func() {
			time.Sleep(200 * time.Millisecond)
			returned.Store(true)
		})
	}()
	for {
		r.mu.Lock()
		n := len(r.inline)
		r.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	start := time.Now()
	r.Close()
	if time.Since(start) > 10*time.Second {
		t.Fatal("Close took too long")
	}
	if !returned.Load() {
		t.Fatal("Close returned before the handler did")
	}
	if j := <-jc; j.state != tools.JobCancelled {
		t.Fatalf("after Close: state %s", j.state)
	}

	j := handler("echo ran", func() {})
	if j.state != tools.JobCancelled || !j.steps[0].skipped {
		t.Fatalf("inline after Close: state %s skipped %v", j.state, j.steps[0].skipped)
	}
}

// TestCloseRacesStart starts jobs while Close runs: every job must end
// cancelled, and Close must not wait on a job it failed to cancel.
func TestCloseRacesStart(t *testing.T) {
	posixOnly(t)
	r := newRunner(t)
	sh, _ := findShell("")
	var (
		mu      sync.Mutex
		jobs    []*job
		wg      sync.WaitGroup
		started = make(chan struct{})
		once    sync.Once
	)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Keep submitting until a job is refused, so submissions
			// straddle Close.
			for {
				steps, _ := r.buildSteps(tools.ExecRequest{Command: "sleep 30"})
				j := r.startJob(sh, steps, &state{cwd: r.workspace, env: os.Environ()}, time.Minute, true, nil, "")
				mu.Lock()
				jobs = append(jobs, j)
				mu.Unlock()
				once.Do(func() { close(started) })
				if j.finished() {
					return
				}
			}
		}()
	}
	<-started
	start := time.Now()
	r.Close()
	if time.Since(start) > 10*time.Second {
		t.Fatal("Close waited on a job it did not cancel")
	}
	wg.Wait()
	for i, j := range jobs {
		select {
		case <-j.done:
		case <-time.After(10 * time.Second):
			t.Fatalf("job %d still running after Close", i)
		}
		j.mu.Lock()
		state := j.state
		j.mu.Unlock()
		if state != tools.JobCancelled {
			t.Fatalf("job %d: state %s, want cancelled", i, state)
		}
	}
}

// TestSessionLimitConcurrent opens many sessions at once: the limit must hold
// even when the opens race each other.
func TestSessionLimitConcurrent(t *testing.T) {
	r := newRunner(t)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 4 * maxSessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _ = r.session(tools.ShellRequest{})
		}()
	}
	close(start)
	wg.Wait()
	if n := len(r.sessions); n != maxSessions {
		t.Fatalf("%d sessions open, limit is %d", n, maxSessions)
	}
}

// Scan sizes each entry with everything beneath it, largest first, without
// following links; what it cannot read is counted, a root it cannot list is
// an error, and a passed deadline returns what it has as partial.
func TestScan(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	write := func(name string, n int) {
		os.MkdirAll(filepath.Dir(name), 0o755)
		os.WriteFile(name, make([]byte, n), 0o644)
	}
	for i := range 25 {
		write(filepath.Join(root, fmt.Sprintf("f%02d", i)), i<<12)
	}
	write(filepath.Join(root, "dir", "a", "b"), 3<<20)
	write(filepath.Join(other, "big"), 8<<20)
	os.Symlink(other, filepath.Join(root, "link")) // fails without the privilege on Windows: still not followed
	unix := runtime.GOOS != "windows" && os.Getuid() != 0
	if unix {
		write(filepath.Join(root, "dir", "locked", "f"), 1<<20)
		os.Chmod(filepath.Join(root, "dir", "locked"), 0)
		t.Cleanup(func() { os.Chmod(filepath.Join(root, "dir", "locked"), 0o755) })
		write(filepath.Join(root, "x\nnew\tline"), 5<<20)
	}
	res, err := Scan(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range res.Entries {
		names = append(names, e.Name)
	}
	want := []string{"dir", "f24", "f23"}
	if unix {
		want = []string{"x\nnew\tline", "dir", "f24"}
	}
	if len(res.Entries) != tools.StorageTop || !slices.Equal(names[:3], want) || res.Partial ||
		res.Entries[0].Size < res.Entries[1].Size || res.Total < 3<<20+300<<12 || res.Total > 12<<20 || unix != (res.Unreadable == 1) ||
		runtime.GOOS == "windows" && res.Entries[1].Size != 24<<12 {
		t.Fatalf("scan %+v", res)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if res, err := Scan(ctx, root); err != nil || !res.Partial {
		t.Fatalf("passed deadline: %v %+v", err, res)
	}
	// The requested directory may be reached through a link, or a junction
	// on Windows: the scan measures where it leads, and a .. after the link
	// leaves its target, except on Windows, which drops "l\.." from a path
	// before opening it.
	rn := newRunner(t)
	if os.Symlink(filepath.Join(root, "dir"), filepath.Join(rn.Workspace(), "l")) != nil && runtime.GOOS == "windows" {
		exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(rn.Workspace(), "l"), filepath.Join(root, "dir")).Run()
	}
	up := res.Path
	if runtime.GOOS == "windows" {
		up, _ = final(rn.Workspace())
	}
	sep := string(filepath.Separator)
	for p, want := range map[string]string{"l": filepath.Join(res.Path, "dir"), "l" + sep + "a": filepath.Join(res.Path, "dir", "a"), "l" + sep + "..": up} {
		if lres, err := rn.storage(context.Background(), nil, tools.StorageRequest{Path: p}); err != nil || lres.Path != want {
			t.Fatalf("scan of %s: %v %+v", p, err, lres)
		}
	}
	// A directory that is not the one inspected, as after a swap, is not read.
	r, _ := os.OpenRoot(root)
	fi, _ := os.Lstat(other)
	if err := (&scanner{ctx: context.Background()}).each(r, fi, func(*os.Root, string, fs.FileInfo, error) {}); err == nil {
		t.Fatal("a swapped directory read")
	}
	var pe *proto.Error
	if _, err := Scan(context.Background(), filepath.Join(root, "f00")); !errors.As(err, &pe) || pe.Code != proto.CodeBadRequest {
		t.Fatalf("a file scanned: %v", err)
	}
	if unix {
		os.Chmod(other, 0o111)
		defer os.Chmod(other, 0o755)
		// The second is a path the OS refuses, though its .. cancels out.
		for _, p := range []string{other, filepath.Join(root, "dir", "locked") + "/.."} {
			if _, err := Scan(context.Background(), p); !errors.As(err, &pe) || pe.Code != proto.CodeDenied || !strings.Contains(pe.Message, "elevate=true") {
				t.Fatalf("%s scanned: %v", p, err)
			}
		}
	}
}

// An elevated scan runs the node binary's hidden subcommand through the
// elevator and returns its result.
func TestScanElevated(t *testing.T) {
	r := New(Options{Workspace: t.TempDir(), Self: os.Args[0], Elevator: runElevator{}, Logger: slog.New(slog.DiscardHandler)})
	os.WriteFile(filepath.Join(r.Workspace(), "f"), make([]byte, 1<<20), 0o644)
	res, err := r.storage(context.Background(), nil, tools.StorageRequest{Elevate: true})
	if err != nil || len(res.Entries) != 1 || res.Entries[0].Name != "f" || res.Total < 1<<20 {
		t.Fatalf("elevated scan %v %+v", err, res)
	}
	var pe *proto.Error
	if _, err := r.storage(context.Background(), nil, tools.StorageRequest{Path: "nope", Elevate: true}); !errors.As(err, &pe) || pe.Code != proto.CodeNotFound {
		t.Fatalf("elevated scan of a missing path: %v", err)
	}
	for _, e := range []runElevator{{0, "null"}, {0, "{}"}, {0, `{"code":"denied"}`}, {1, "{}"}} {
		r := New(Options{Workspace: t.TempDir(), Elevator: e, Logger: slog.New(slog.DiscardHandler)})
		if _, err := r.storage(context.Background(), nil, tools.StorageRequest{Elevate: true}); !errors.As(err, &pe) || pe.Code != proto.CodeInternal {
			t.Fatalf("reply %+v: %v", e, err)
		}
	}
	// An on-demand scan ends a running automatic one; an automatic one, or a
	// second on demand, is refused while one runs.
	autoErr := make(chan error)
	go func() {
		_, err := r.storage(context.Background(), nil, tools.StorageRequest{Path: "hang", Auto: true})
		autoErr <- err
	}()
	for running := false; !running; {
		select {
		case err := <-autoErr:
			t.Fatalf("automatic scan ended: %v", err)
		case <-time.After(time.Millisecond):
		}
		r.mu.Lock()
		running = r.scan != nil
		r.mu.Unlock()
	}
	refused := func(req tools.StorageRequest) {
		t.Helper()
		if _, err := r.storage(context.Background(), nil, req); !errors.As(err, &pe) || pe.Code != proto.CodeUnavailable {
			t.Fatalf("second scan: %v", err)
		}
	}
	refused(tools.StorageRequest{Auto: true})
	if res, err := r.storage(context.Background(), nil, tools.StorageRequest{}); err != nil || res.Entries[0].Name != "f" {
		t.Fatalf("on-demand scan during an automatic one: %v %+v", err, res)
	}
	if err := <-autoErr; !errors.As(err, &pe) || pe.Code != proto.CodeUnavailable {
		t.Fatalf("displaced scan: %v", err)
	}
	r.scan = &storageScan{}
	refused(tools.StorageRequest{})
}

// runElevator runs the request, or with reply set answers it with reply and
// exit.
type runElevator struct {
	exit  int
	reply string
}

func (e runElevator) Elevate(ctx context.Context, req ElevateRequest, stdout, stderr io.Writer) (int, bool, error) {
	if e.reply != "" {
		io.WriteString(stdout, e.reply)
		return e.exit, false, nil
	}
	cmd := exec.CommandContext(ctx, req.Argv[0], req.Argv[1:]...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Run()
	return cmd.ProcessState.ExitCode(), false, nil
}
