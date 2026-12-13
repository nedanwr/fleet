package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/ipc"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
)

const helperEnv = "FLEET_TEST_HELPER"

// TestMain lets the test binary stand in for the worker and for commands run
// through elevate.exec.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		// Probed as the binary of a node.update.
		fmt.Println("fleet-node test")
		os.Exit(0)
	}
	switch os.Getenv(helperEnv) {
	case "worker":
		// Set by worker_test.go, in the external test package: package
		// worker imports this one.
		err := runTestWorker(context.Background(), os.Getenv(SocketEnv), slog.New(slog.NewTextHandler(os.Stderr, nil)))
		if err != nil {
			fmt.Fprintln(os.Stderr, "worker:", err)
			os.Exit(1)
		}
		os.Exit(0)
	case "cmd":
		fmt.Fprint(os.Stdout, os.Getenv("HELPER_OUT"))
		fmt.Fprint(os.Stderr, os.Getenv("HELPER_ERR"))
		if d, err := time.ParseDuration(os.Getenv("HELPER_SLEEP")); err == nil {
			time.Sleep(d)
		}
		code, _ := strconv.Atoi(os.Getenv("HELPER_EXIT"))
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func quiet() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testSocket(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`\\.\pipe\fleet-sup-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	}
	dir, err := os.MkdirTemp("", "fsup")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

func currentAccess() ipc.Access {
	a := ipc.Access{GID: -1}
	if runtime.GOOS == "windows" {
		u, _ := user.Current()
		a.SID = u.Uid
	}
	return a
}

// serveIPC runs only the supervisor's IPC side, with every peer treated as
// *lvl.
func serveIPC(t *testing.T, s *Supervisor, lvl *atomic.Int32) *Client {
	t.Helper()
	s.Socket = testSocket(t)
	s.Logger = quiet()
	s.classify = func(ipc.Peer) level { return level(lvl.Load()) }
	ln, err := ipc.Listen(s.Socket, currentAccess())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.accept(ctx, ln, &wg)
	}()
	t.Cleanup(func() {
		cancel()
		ln.Close()
		wg.Wait()
	})
	c, err := Dial(context.Background(), s.Socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func code(err error) proto.Code {
	var pe *proto.Error
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func TestSettings(t *testing.T) {
	dir := t.TempDir()
	set, err := LoadSettings(dir)
	if err != nil || set != DefaultSettings() {
		t.Fatalf("defaults = %+v, %v", set, err)
	}
	want := Settings{RunAs: RunAs{Kind: KindUser, User: "builder"}, Elevation: ElevationApprove}
	if err := SaveSettings(dir, want); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadSettings(dir); err != nil || got != want {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	os.WriteFile(settingsPath(dir), []byte(`{"elevation":"sometimes"}`), 0o600)
	if _, err := LoadSettings(dir); err == nil {
		t.Error("accepted a bad elevation setting")
	}

	for in, want := range map[string]RunAs{
		"":      {Kind: KindFleet},
		"fleet": {Kind: KindFleet},
		"alice": {Kind: KindUser, User: "alice"},
	} {
		if got, err := ParseRunAs(in, false); err != nil || got != want {
			t.Errorf("ParseRunAs(%q) = %+v, %v", in, got, err)
		}
	}
	if _, err := ParseRunAs("root", false); err == nil {
		t.Error("root accepted without allowRoot")
	}
	if r, err := ParseRunAs("SYSTEM", true); err != nil || r.Kind != KindRoot {
		t.Errorf("ParseRunAs(SYSTEM, true) = %+v, %v", r, err)
	}
	if _, err := ParseElevation("maybe"); err == nil {
		t.Error("ParseElevation accepted junk")
	}
}

func TestValidation(t *testing.T) {
	for _, bad := range []string{"", "-rf", "a b", "../x", "x/y", "a\x00", strings.Repeat("a", 40)} {
		if ValidUserName(bad) == nil {
			t.Errorf("ValidUserName(%q) accepted", bad)
		}
	}
	if err := ValidUserName("fleet"); err != nil {
		t.Error(err)
	}
	for _, bad := range []ElevateExec{
		{},
		{Argv: []string{""}},
		{Argv: []string{"x\x00"}},
		{Argv: []string{"x"}, Cwd: "relative"},
		{Argv: []string{"x"}, Env: map[string]string{"A=B": "c"}},
		{Argv: []string{"x"}, Timeout: -1},
	} {
		if bad.validate() == nil {
			t.Errorf("validate(%+v) accepted", bad)
		}
	}
	for _, bad := range []string{"relative/home", "/", "/var", "/var/../etc/x", "/home/a/"} {
		if validHome(filepath.FromSlash(bad)) == nil && runtime.GOOS != "windows" {
			t.Errorf("validHome(%q) accepted", bad)
		}
	}
	if runtime.GOOS != "windows" {
		if err := validHome("/var/lib/fleet"); err != nil {
			t.Error(err)
		}
	}
	if err := validGroups([]string{"wheel", "docker", "Remote Desktop Users"}); err != nil {
		t.Error(err)
	}
	if validGroups([]string{"-x"}) == nil || validGroups([]string{" a"}) == nil {
		t.Error("validGroups accepted a bad name")
	}
}

func TestPermissions(t *testing.T) {
	var lvl atomic.Int32
	s := &Supervisor{State: node.State{Dir: t.TempDir()}}
	c := serveIPC(t, s, &lvl)
	ctx := context.Background()

	lvl.Store(int32(levelNone))
	if _, err := c.Status(ctx); code(err) != proto.CodeUnauthorized {
		t.Errorf("status as stranger: %v", err)
	}
	lvl.Store(int32(levelWorker))
	if _, err := c.Status(ctx); err != nil {
		t.Errorf("status as worker: %v", err)
	}
	for _, m := range []string{MethodUserCreate, MethodUserDelete, MethodUserSetGroups, MethodWorkerSpawn, MethodElevatePending, MethodElevateDecide} {
		if err := c.call(ctx, m, map[string]string{"name": "x"}, nil); code(err) != proto.CodeUnauthorized {
			t.Errorf("%s as worker: %v", m, err)
		}
	}
	if err := c.call(ctx, "shell.open", nil, nil); code(err) != proto.CodeUnsupported {
		t.Errorf("unknown method: %v", err)
	}
	lvl.Store(int32(levelAdmin))
	if err := c.call(ctx, MethodUserCreate, UserCreate{Name: "-oops"}, nil); code(err) != proto.CodeBadRequest {
		t.Errorf("bad user name: %v", err)
	}
	if err := c.call(ctx, MethodUserCreate, UserCreate{Name: "x", Home: "/"}, nil); code(err) != proto.CodeBadRequest {
		t.Errorf("home /: %v", err)
	}
	if err := c.call(ctx, MethodElevateDecide, Decide{ID: "../x"}, nil); code(err) != proto.CodeBadRequest {
		t.Errorf("bad approval id: %v", err)
	}
	if err := c.call(ctx, MethodNodeUpdate, NodeUpdate{Path: "relative"}, nil); code(err) != proto.CodeBadRequest {
		t.Errorf("node.update with a relative path: %v", err)
	}
}

func helperCmd(env map[string]string) ElevateExec {
	e := map[string]string{helperEnv: "cmd"}
	for k, v := range env {
		e[k] = v
	}
	return ElevateExec{Argv: []string{os.Args[0]}, Env: e}
}

func TestElevate(t *testing.T) {
	var lvl atomic.Int32
	lvl.Store(int32(levelWorker))
	dir := t.TempDir()
	s := &Supervisor{State: node.State{Dir: dir}, ApprovalWait: 300 * time.Millisecond}
	c := serveIPC(t, s, &lvl)
	ctx := context.Background()
	setElevation := func(e Elevation) {
		set := DefaultSettings()
		set.Elevation = e
		if err := SaveSettings(dir, set); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("always", func(t *testing.T) {
		var out, errOut strings.Builder
		res, err := c.Elevate(ctx, helperCmd(map[string]string{"HELPER_OUT": "hello", "HELPER_ERR": "warn", "HELPER_EXIT": "3"}), &out, &errOut)
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode != 3 || out.String() != "hello" || errOut.String() != "warn" {
			t.Errorf("got exit %d, stdout %q, stderr %q", res.ExitCode, out.String(), errOut.String())
		}
	})

	t.Run("timeout", func(t *testing.T) {
		req := helperCmd(map[string]string{"HELPER_SLEEP": "30s"})
		req.Timeout = 200
		start := time.Now()
		res, err := c.Elevate(ctx, req, io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if !res.TimedOut || res.ExitCode == 0 || time.Since(start) > 10*time.Second {
			t.Errorf("got %+v after %s", res, time.Since(start))
		}
	})

	t.Run("not found", func(t *testing.T) {
		_, err := c.Elevate(ctx, ElevateExec{Argv: []string{"fleet-no-such-command"}}, io.Discard, io.Discard)
		if code(err) != proto.CodeNotFound {
			t.Errorf("got %v", err)
		}
	})

	t.Run("off", func(t *testing.T) {
		setElevation(ElevationOff)
		defer setElevation(ElevationAlways)
		if _, err := c.Elevate(ctx, helperCmd(nil), io.Discard, io.Discard); code(err) != proto.CodeDenied {
			t.Errorf("got %v", err)
		}
	})

	t.Run("approve", func(t *testing.T) {
		setElevation(ElevationApprove)
		defer setElevation(ElevationAlways)
		s.ApprovalWait = 10 * time.Second
		defer func() { s.ApprovalWait = 300 * time.Millisecond }()
		admin, err := Dial(ctx, s.Socket)
		if err != nil {
			t.Fatal(err)
		}
		defer admin.Close()

		for _, approve := range []bool{true, false} {
			type result struct {
				res *ElevateResult
				out string
				err error
			}
			done := make(chan result, 1)
			go func() {
				var out strings.Builder
				req := helperCmd(map[string]string{"HELPER_OUT": "ran"})
				req.Reason = "install package"
				res, err := c.Elevate(ctx, req, &out, io.Discard)
				done <- result{res, out.String(), err}
			}()
			var pending []Pending
			deadline := time.Now().Add(5 * time.Second)
			for len(pending) == 0 && time.Now().Before(deadline) {
				lvl.Store(int32(levelAdmin))
				pending, err = admin.Pending(ctx)
				lvl.Store(int32(levelWorker))
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if len(pending) != 1 || pending[0].Reason != "install package" ||
				strings.Join(pending[0].EnvNames, ",") != helperEnv+",HELPER_OUT" || strings.Contains(fmt.Sprint(pending[0]), "ran") {
				t.Fatalf("pending = %+v", pending)
			}
			lvl.Store(int32(levelAdmin))
			err = admin.Decide(ctx, pending[0].ID, approve)
			lvl.Store(int32(levelWorker))
			if err != nil {
				t.Fatal(err)
			}
			r := <-done
			if approve && (r.err != nil || r.out != "ran") {
				t.Errorf("approved: %+v", r)
			}
			if !approve && code(r.err) != proto.CodeDenied {
				t.Errorf("denied: %+v", r)
			}
		}

		s.ApprovalWait = 100 * time.Millisecond
		if _, err := c.Elevate(ctx, helperCmd(nil), io.Discard, io.Discard); code(err) != proto.CodeDenied {
			t.Errorf("unanswered approval: %v", err)
		}
	})
}

// device fakes Tailscale WhoIs for the test plane.
type device struct{}

func (device) WhoIs(context.Context, string) (plane.Peer, error) {
	return plane.Peer{NodeID: "ts-1", Name: "dev"}, nil
}

func startPlane(t *testing.T) (*plane.Plane, string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "plane.db"))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := keys.Generate()
	p := plane.New(plane.Config{Store: st, Key: key, Identity: device{}, Logger: quiet()})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: p.Handler()}
	go srv.Serve(ln)
	t.Cleanup(func() {
		p.Close()
		srv.Close()
		st.Close()
	})
	return p, "http://" + ln.Addr().String()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestSupervisedWorker runs the real supervisor loop with a real worker
// process (this test binary) that pairs nothing itself: it fetches the
// pairing record and has every handshake signed over IPC, never touching the
// key file.
func TestSupervisedWorker(t *testing.T) {
	p, url := startPlane(t)
	tok, _, err := p.IssueToken(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	st := node.State{Dir: filepath.Join(t.TempDir(), "state")} // Pair refuses an existing one on Windows
	cfg, err := node.Pair(context.Background(), st, url, tok, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Run the worker as ourselves: separating users needs root.
	if err := SaveSettings(st.Dir, Settings{RunAs: RunAs{Kind: KindRoot}, Elevation: ElevationApprove}); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	s := &Supervisor{
		State:    st,
		Socket:   testSocket(t),
		Logger:   quiet(),
		Output:   io.Discard,
		Exe:      os.Args[0],
		Binary:   filepath.Join(t.TempDir(), "fleet-node"),
		classify: func(ipc.Peer) level { return levelAdmin },
		extraEnv: []string{helperEnv + "=worker", "HOME=" + home, "USERPROFILE=" + home},
	}
	if testing.Verbose() {
		s.Output = os.Stderr
	}
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-runErr:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("supervisor did not stop")
		}
	}()

	waitFor(t, "worker to connect", func() bool { return p.Online(cfg.NodeID) })
	me, _ := user.Current()
	waitFor(t, "profile with run identity", func() bool {
		nodes, _ := p.Nodes(context.Background())
		for _, n := range nodes {
			var prof gateway.Profile
			json.Unmarshal(n.Profile, &prof)
			if n.ID == cfg.NodeID && prof.RunAs == me.Username && prof.Elevation == string(ElevationApprove) {
				return true
			}
		}
		return false
	})
	if _, err := os.Stat(filepath.Join(home, "workspace")); err != nil {
		t.Errorf("workspace not created: %v", err)
	}

	c, err := Dial(ctx, s.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	before, err := c.Status(ctx)
	if err != nil || before.Worker.PID == 0 || before.NodeID != cfg.NodeID {
		t.Fatalf("status = %+v, %v", before, err)
	}

	// worker.spawn restarts the worker, which reconnects by itself.
	if _, err := c.SpawnWorker(ctx, WorkerSpawn{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a new worker", func() bool {
		// Dial afresh each time: a connection made just before the reload
		// is closed by it.
		c2, err := Dial(ctx, s.Socket)
		if err != nil {
			return false
		}
		defer c2.Close()
		sctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		after, err := c2.Status(sctx)
		return err == nil && after.Worker.PID != 0 && after.Worker.PID != before.Worker.PID
	})
	waitFor(t, "worker to reconnect", func() bool { return p.Online(cfg.NodeID) })

	// node.update installs the binary, then ends Run with ErrRestart so the
	// caller starts the new one.
	c3, err := Dial(ctx, s.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c3.Close()
	if _, err := c3.Update(ctx, NodeUpdate{Path: os.Args[0], AllowUnsigned: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-runErr:
		if !errors.Is(err, ErrRestart) {
			t.Fatalf("Run after update = %v, want ErrRestart", err)
		}
		runErr <- nil
	case <-time.After(15 * time.Second):
		t.Fatal("supervisor did not restart after the update")
	}
	if _, err := os.Stat(s.Binary); err != nil {
		t.Errorf("binary not installed: %v", err)
	}
}

func TestSetElevation(t *testing.T) {
	planeKey, _ := keys.Generate()
	planeID := gateway.PlaneID(keys.Public(planeKey))
	dir := t.TempDir()
	cfg := node.Config{NodeID: "n-test", PlaneID: planeID, PlaneURL: "http://fleet", PlanePublicKey: keys.Public(planeKey)}
	b, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(dir, "node.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	var lvl atomic.Int32
	s := &Supervisor{State: node.State{Dir: dir}}
	c := serveIPC(t, s, &lvl)
	ctx := context.Background()
	elevation := func() Elevation {
		set, err := LoadSettings(dir)
		if err != nil {
			t.Fatal(err)
		}
		return set.Elevation
	}

	lvl.Store(int32(levelWorker))
	// An agent command runs as the worker's user and can call the
	// supervisor, but cannot sign as the plane.
	unsigned := gateway.SetElevation{NodeID: "n-test", Elevation: "off", Nonce: gateway.NewNonce(), Time: time.Now().Unix()}
	if _, err := c.SetElevation(ctx, unsigned); code(err) != proto.CodeUnauthorized {
		t.Fatalf("unsigned change as worker: %v", err)
	}
	other, _ := keys.Generate()
	if _, err := c.SetElevation(ctx, gateway.SignElevation(other, planeID, "n-test", "off", time.Now())); code(err) != proto.CodeUnauthorized {
		t.Fatalf("change signed by another key: %v", err)
	}
	if _, err := c.SetElevation(ctx, gateway.SignElevation(planeKey, planeID, "n-other", "off", time.Now())); code(err) != proto.CodeUnauthorized {
		t.Fatalf("change for another node: %v", err)
	}

	req := gateway.SignElevation(planeKey, planeID, "n-test", "approve", time.Now())
	st, err := c.SetElevation(ctx, req)
	if err != nil || st.Elevation != ElevationApprove || elevation() != ElevationApprove {
		t.Fatalf("signed change: %+v, %v", st, err)
	}
	if _, err := c.SetElevation(ctx, req); code(err) != proto.CodeUnauthorized {
		t.Fatalf("replayed change: %v", err)
	}
	if _, err := c.SetElevation(ctx, gateway.SignElevation(planeKey, planeID, "n-test", "sometimes", time.Now())); code(err) != proto.CodeBadRequest {
		t.Fatalf("bad setting: %v", err)
	}

	// Locked: the plane cannot change it, an admin still can.
	set, _ := LoadSettings(dir)
	set.ElevationLocked = true
	SaveSettings(dir, set)
	if _, err := c.SetElevation(ctx, gateway.SignElevation(planeKey, planeID, "n-test", "always", time.Now())); code(err) != proto.CodeDenied {
		t.Fatalf("change while locked: %v", err)
	}
	lvl.Store(int32(levelAdmin))
	if st, err := c.SetElevation(ctx, gateway.SetElevation{Elevation: "off"}); err != nil || !st.Locked || elevation() != ElevationOff {
		t.Fatalf("admin change while locked: %+v, %v", st, err)
	}
}
