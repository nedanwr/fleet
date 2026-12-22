package plane

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"

	"github.com/nedanwr/fleet/internal/install"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/store"
)

// ServeOptions configures Serve.
type ServeOptions struct {
	StateDir string // holds plane.key, vault.key, plane.db, plane.sock and tailscale/
	Hostname string // tailnet machine name, default "fleet"
	Verbose  bool   // include tsnet's own logs
	Logger   *slog.Logger
	// HTTPS, if set, replaces the stored setting (HTTPSPath) of whether to
	// also serve HTTPS on :443 with a tailnet certificate.
	HTTPS *bool
	// OutputLimit and OutputRetention configure output trimming; zero
	// values use the defaults.
	OutputLimit     int
	OutputRetention time.Duration
	// UIAddr is the loopback address the dashboard listens on; empty
	// disables it. UI is the compiled web app.
	UIAddr string
	UI     fs.FS
	// LocalNode runs a node for this machine inside the plane.
	LocalNode bool
	// NodeBinaries are directories holding node binaries for installers
	// and node updates, used before any release; see Binaries.
	NodeBinaries []string
	// NodeRelease is which node release to hand out: latest (default),
	// own, or a version to pin. See NodeReleaseLatest.
	NodeRelease string
	// Executable is the plane's binary (absolute, symlinks resolved), which
	// the dashboard's plane update replaces. Serve then shuts down and
	// returns ErrRestart, and the caller starts the binary again. Empty
	// disables updating and restarting from the dashboard.
	Executable string
}

// Files inside the state directory.
func KeyPath(dir string) string      { return filepath.Join(dir, "plane.key") }
func DBPath(dir string) string       { return filepath.Join(dir, "plane.db") }
func SocketPath(dir string) string   { return filepath.Join(dir, "plane.sock") }
func VaultKeyPath(dir string) string { return filepath.Join(dir, "vault.key") }

// HTTPSPath exists while the plane is to serve HTTPS on the tailnet.
func HTTPSPath(dir string) string { return filepath.Join(dir, "https") }

// StoreHTTPS sets whether the plane serving dir serves HTTPS from its next
// start.
func StoreHTTPS(dir string, on bool) error {
	if on {
		return os.WriteFile(HTTPSPath(dir), nil, 0o600)
	}
	if err := os.Remove(HTTPSPath(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// lockState takes the state directory for this process until the file it
// returns is closed. The admin socket cannot do this: it only exists once
// the plane has joined the tailnet. It waits a few seconds for a plane that
// is being stopped or restarted to let go.
func lockState(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "plane.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for wait := 0; ; wait++ {
		if err = lockFile(f); err == nil {
			return f, nil
		}
		if wait == 50 {
			f.Close()
			return nil, fmt.Errorf("another fleet-plane is already serving %s (locking plane.lock: %w)", dir, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// DefaultStateDir is /var/lib/fleet-plane for root on Linux, and the user's
// config directory otherwise.
func DefaultStateDir() string {
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		return "/var/lib/fleet-plane"
	}
	if d, err := os.UserConfigDir(); err == nil {
		return filepath.Join(d, "fleet-plane")
	}
	return ".fleet-plane"
}

// Serve joins the tailnet with tsnet, serves the node gateway there and the
// admin API on the local socket, and blocks until ctx is cancelled.
func Serve(ctx context.Context, o ServeOptions) error {
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	if o.Hostname == "" {
		o.Hostname = "fleet"
	}
	if err := CheckNodeRelease(o.NodeRelease); err != nil {
		return err
	}
	if err := os.MkdirAll(o.StateDir, 0o700); err != nil {
		return err
	}
	lock, err := lockState(o.StateDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if o.HTTPS != nil {
		if err := StoreHTTPS(o.StateDir, *o.HTTPS); err != nil {
			return err
		}
	}
	_, err = os.Stat(HTTPSPath(o.StateDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	https := HTTPSStatus{Enabled: err == nil}

	key, created, err := keys.LoadOrCreate(KeyPath(o.StateDir))
	if err != nil {
		return err
	}
	if created {
		log.Info("generated plane key", "path", KeyPath(o.StateDir))
	}
	vaultKey, err := LoadOrCreateVaultKey(VaultKeyPath(o.StateDir))
	if err != nil {
		return err
	}
	st, err := store.Open(DBPath(o.StateDir))
	if err != nil {
		return err
	}
	defer st.Close()

	ts := &tsnet.Server{
		Dir:      filepath.Join(o.StateDir, "tailscale"),
		Hostname: o.Hostname,
		UserLogf: func(format string, args ...any) {
			log.Info(strings.TrimSpace(fmt.Sprintf(format, args...)), "component", "tailscale")
		},
		Logf: func(string, ...any) {},
	}
	if o.Verbose {
		ts.Logf = func(format string, args ...any) {
			log.Debug(strings.TrimSpace(fmt.Sprintf(format, args...)), "component", "tsnet")
		}
	}
	defer ts.Close()

	log.Info("joining tailnet", "hostname", o.Hostname)
	status, err := ts.Up(ctx)
	if err != nil {
		return fmt.Errorf("joining tailnet: %w", err)
	}
	lc, err := ts.LocalClient()
	if err != nil {
		return err
	}
	dnsName := strings.TrimSuffix(status.Self.DNSName, ".")
	listeners := map[string]net.Listener{}
	if ln, err := ts.Listen("tcp", ":80"); err != nil {
		return err
	} else {
		listeners["http"] = ln
	}
	// Without HTTPS the plane still serves everything else, rather than
	// fail and be restarted by its service manager forever.
	if https.Enabled {
		var ln net.Listener
		if ln, https.Error = listenHTTPS(status, ts.ListenTLS); ln != nil {
			listeners["https"], https.Serving = ln, true
		} else {
			log.Warn("not serving HTTPS on the tailnet", "reason", https.Error)
		}
	}
	// Nodes get and keep the HTTP address, which the HTTPS switch leaves be.
	url := "http://" + dnsName
	uiURL := ""
	var uiLn net.Listener
	if o.UIAddr != "" {
		host, _, err := net.SplitHostPort(o.UIAddr)
		if err != nil {
			return fmt.Errorf("--ui: %w", err)
		}
		if !loopbackHost(host) {
			return fmt.Errorf("--ui must be a loopback address such as %s, not %s", DefaultUIAddr, o.UIAddr)
		}
		if uiLn, err = net.Listen("tcp", o.UIAddr); err != nil {
			return fmt.Errorf("dashboard: %w", err)
		}
		defer uiLn.Close()
		uiURL = "http://" + strings.Replace(uiLn.Addr().String(), "127.0.0.1", "localhost", 1)
	}

	bins := Binaries{Dirs: o.NodeBinaries, Cache: filepath.Join(o.StateDir, "bin")}
	if len(bins.Dirs) == 0 {
		bins.Defaults = DefaultBinaryDirs(o.StateDir)
	}
	restartc := make(chan struct{}, 1)
	var restart func()
	if o.Executable != "" {
		// Copies of the binary an update moved aside (Windows) and nothing
		// runs any more.
		install.RemoveAside(o.Executable)
		restart = func() {
			select {
			case restartc <- struct{}{}:
			default:
			}
		}
	}
	p := New(Config{Store: st, Key: key, Identity: TailscaleIdentity{lc}, Logger: log, URL: url,
		OutputLimit: o.OutputLimit, OutputRetention: o.OutputRetention, VaultKey: vaultKey,
		Binaries: bins, NodeRelease: o.NodeRelease, Devices: tailnetDevices(lc),
		Executable: o.Executable, Restart: restart, HTTPS: https, LocalURL: uiURL,
		AutoScanPath: filepath.Join(o.StateDir, "auto-scan.json"),
		SwitchHTTPS: func(ctx context.Context, on bool) (string, error) {
			if on {
				st, err := lc.Status(ctx)
				if err != nil {
					return "", err
				}
				if msg := httpsUnavailable(st); msg != "" {
					return msg, nil
				}
			}
			return "", StoreHTTPS(o.StateDir, on)
		}})
	defer p.Close()
	// Find the node release to hand out now, rather than on the first
	// dashboard visit or node update.
	go p.nodeReleaseStatus(ctx, false)

	adminLn, err := ListenAdmin(SocketPath(o.StateDir))
	if err != nil {
		return err
	}
	defer os.Remove(SocketPath(o.StateDir))

	errc := make(chan error, len(listeners)+1)
	var servers []*http.Server
	serve := func(name string, ln net.Listener, h http.Handler) {
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, srv)
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- fmt.Errorf("%s: %w", name, err)
			}
		}()
	}
	for name, ln := range listeners {
		var h http.Handler = p.Handler()
		if name == "https" && o.UIAddr != "" {
			h = p.TailnetHandler(o.UI, dnsName)
			log.Info("dashboard on the tailnet: https://" + dnsName + " for devices allowed with 'fleet plane dashboard allow'")
		}
		serve(name, ln, h)
	}
	serve("admin", adminLn, p.SocketHandler())
	if uiLn != nil {
		serve("dashboard", uiLn, p.UIHandler(o.UI))
	}
	if o.LocalNode {
		// Stopped when Serve returns, even for a restart, where ctx lives on.
		lctx, lcancel := context.WithCancel(ctx)
		defer lcancel()
		if err := p.StartLocalNode(lctx, filepath.Join(o.StateDir, "local-node")); err != nil {
			log.Warn("local node not started", "err", err)
		}
	}

	log.Info("plane ready", "plane_id", p.ID(), "url", url, "mcp", url+MCPPath, "admin_socket", SocketPath(o.StateDir))
	if uiURL != "" {
		log.Info("dashboard ready: open " + uiURL)
	}

	select {
	case <-ctx.Done():
	case err = <-errc:
	case <-restartc:
		err = ErrRestart
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p.Close()
	for _, srv := range servers {
		srv.Shutdown(sctx) //nolint:errcheck
	}
	return err
}

// httpsUnavailable says why the tailnet cannot give the plane an HTTPS
// certificate, as tsnet's ListenTLS checks it, or "" if it can.
func httpsUnavailable(st *ipnstate.Status) string {
	switch {
	case st.CurrentTailnet == nil || !st.CurrentTailnet.MagicDNSEnabled:
		return "MagicDNS is off in the tailnet: turn it on in the DNS page of the Tailscale admin console"
	case len(st.CertDomains) == 0:
		return "HTTPS certificates are off in the tailnet: enable HTTPS in the DNS page of the Tailscale admin console"
	}
	return ""
}

// listenHTTPS listens on :443 with listenTLS (tsnet's ListenTLS), or says
// why it cannot.
func listenHTTPS(st *ipnstate.Status, listenTLS func(network, addr string) (net.Listener, error)) (net.Listener, string) {
	if msg := httpsUnavailable(st); msg != "" {
		return nil, msg
	}
	ln, err := listenTLS("tcp", ":443")
	if err != nil {
		return nil, err.Error()
	}
	return ln, ""
}

// tailnetDevices lists the other devices on the tailnet as push install
// targets.
func tailnetDevices(lc *local.Client) func(context.Context) ([]Device, error) {
	return func(ctx context.Context) ([]Device, error) {
		st, err := lc.Status(ctx)
		if err != nil {
			return nil, err
		}
		out := []Device{}
		for _, ps := range st.Peer {
			if ps == nil {
				continue
			}
			dns := strings.TrimSuffix(ps.DNSName, ".")
			name := dns
			if name == "" {
				name = ps.HostName
			}
			out = append(out, Device{
				Name: name, DNSName: dns, OS: ps.OS, Online: ps.Online,
				Source: "tailnet", TailscaleID: string(ps.ID),
			})
		}
		slices.SortFunc(out, func(a, b Device) int { return strings.Compare(a.Name, b.Name) })
		return out, nil
	}
}

// TailscaleIdentity resolves peers through tsnet's local API.
type TailscaleIdentity struct {
	Client *local.Client
}

// WhoIs implements Identity.
func (t TailscaleIdentity) WhoIs(ctx context.Context, remoteAddr string) (Peer, error) {
	res, err := t.Client.WhoIs(ctx, remoteAddr)
	if err != nil {
		return Peer{}, err
	}
	if res.Node == nil || res.Node.StableID == "" {
		return Peer{}, errors.New("whois: no node in response")
	}
	name := res.Node.ComputedName
	if name == "" {
		name = strings.SplitN(res.Node.Name, ".", 2)[0]
	}
	login := strings.Join(res.Node.Tags, ",")
	if !res.Node.IsTagged() && res.UserProfile != nil {
		login = res.UserProfile.LoginName
	}
	var addrs []netip.Addr
	for _, a := range res.Node.Addresses {
		addrs = append(addrs, a.Addr())
	}
	return Peer{NodeID: string(res.Node.StableID), Name: name, Login: login, Addrs: addrs}, nil
}
