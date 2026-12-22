package plane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/version"
)

// DefaultUIAddr is where the dashboard listens: loopback only, on the main
// machine.
const DefaultUIAddr = "127.0.0.1:7700"

// UIHeader must be sent with every state-changing dashboard request. A
// cross-site page cannot set a custom header without a CORS preflight,
// which the dashboard never grants, so this stops request forgery from
// other sites the user's browser has open.
const UIHeader = "X-Fleet-UI"

// PlaneInfo describes the plane, for the dashboard's header and connect page.
type PlaneInfo struct {
	ID          string `json:"id"`
	URL         string `json:"url,omitempty"`     // on the tailnet, HTTPS while served
	MCPURL      string `json:"mcp_url,omitempty"` // for remote agents, with a token
	Version     string `json:"version"`
	LocalNodeID string `json:"local_node_id,omitempty"`
	// Executable is the binary the plane runs, which 'fleet plane update'
	// replaces.
	Executable string `json:"executable,omitempty"`
	// StartedAt is when this plane process started.
	StartedAt time.Time       `json:"started_at"`
	HTTPS     HTTPSStatus     `json:"https"`
	AutoScan  AutoScanSetting `json:"auto_scan"`
}

// HTTPSStatus says whether the plane should serve HTTPS on the tailnet
// (Enabled), whether it does, and if it should but does not, why.
type HTTPSStatus struct {
	Enabled bool   `json:"enabled"`
	Serving bool   `json:"serving"`
	Error   string `json:"error"`
}

// Info describes the plane.
func (p *Plane) Info() PlaneInfo {
	info := PlaneInfo{ID: p.id, URL: p.url, Version: version.Version, LocalNodeID: p.LocalNodeID(), Executable: p.exe,
		StartedAt: p.started}
	p.mu.Lock()
	info.HTTPS = p.https
	info.AutoScan = p.autoScan
	p.mu.Unlock()
	if !info.HTTPS.Enabled || info.HTTPS.Serving {
		info.HTTPS.Error = ""
	}
	// For browsers and remote agents; nodes keep p.url.
	if info.HTTPS.Serving {
		info.URL = "https://" + strings.TrimPrefix(p.url, "http://")
	}
	if info.URL != "" {
		info.MCPURL = info.URL + MCPPath
	}
	return info
}

// UIHandler serves the dashboard: the compiled web app in static, and the
// admin API it calls. It must only listen on loopback. Requests must name a
// loopback host (so a DNS-rebinding page cannot reach it), and requests
// that change anything, or refresh the update check, must carry UIHeader and, if the browser sends an
// Origin, come from the dashboard's own.
func (p *Plane) UIHandler(static fs.FS) http.Handler {
	return p.dashboard(static, "http", func(w http.ResponseWriter, r *http.Request) *http.Request {
		if !loopbackHost(r.Host) {
			httpError(w, http.StatusForbidden, "the dashboard only answers on localhost")
			return nil
		}
		return r.WithContext(WithVia(r.Context(), "dashboard"))
	})
}

// TailnetHandler serves Handler's endpoints and, at every other path, the
// dashboard at host, the plane's MagicDNS name, for the tailnet devices
// allowed with 'fleet plane dashboard allow' that are not nodes. Serve uses
// it on the HTTPS listener only.
func (p *Plane) TailnetHandler(static fs.FS, host string) http.Handler {
	node := p.Handler()
	ui := p.dashboard(static, "https", func(w http.ResponseWriter, r *http.Request) *http.Request {
		if !strings.EqualFold(r.Host, host) {
			httpError(w, http.StatusForbidden, "the dashboard only answers at "+host)
			return nil
		}
		via, refusal := p.dashboardPeer(r)
		if refusal != "" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(refusal + "\n")) //nolint:errcheck
			return nil
		}
		return r.WithContext(WithVia(r.Context(), via))
	})
	// Handler's paths, whatever the method, so a wrong one still gets its 405.
	mux := http.NewServeMux()
	for _, pat := range []string{gateway.PairPath, gateway.ConnectPath, gateway.PartsPath, MCPPath, InstallPath, InstallPath + ".sh", InstallPS1Path, DownloadPath, strings.TrimSuffix(DownloadPath, "/")} {
		mux.Handle(pat, node)
	}
	mux.Handle("/", ui)
	return mux
}

// dashboardPeer resolves the tailnet device behind r and returns how its
// actions are audited, or why it may not open the dashboard. WhoIs is asked
// on every request, so a device paired or retagged since is refused at once.
func (p *Plane) dashboardPeer(r *http.Request) (via, refusal string) {
	peer, err := p.identity.WhoIs(r.Context(), r.RemoteAddr)
	if err != nil || peer.Login == "" {
		return "", "This request did not come from a known tailnet device."
	}
	login, node, err := p.store.DashboardAccess(r.Context(), peer.NodeID)
	own := ownAddress(peer.Addrs)
	switch {
	case err != nil:
		p.log.Error("checking dashboard access", "err", err)
		return "", "internal error"
	case node:
		return "", peer.Name + " is a Fleet node, so it may not open the dashboard."
	case own || login != peer.Login:
		p.mu.Lock()
		if p.refused == nil {
			p.refused = map[string]Peer{}
		}
		if _, ok := p.refused[peer.NodeID]; !ok && len(p.refused) >= maxRefused {
			for id := range p.refused {
				delete(p.refused, id)
				break
			}
		}
		p.refused[peer.NodeID] = peer
		p.mu.Unlock()
		if own {
			return "", p.ownDevice(peer.Name)
		}
		return "", fmt.Sprintf("%s (%s, Tailscale ID %s) may not open the Fleet dashboard.\n\n"+
			"To allow it, run on the plane's machine:\n\n  fleet plane dashboard allow %s", peer.Name, peer.Login, peer.NodeID, peer.NodeID)
	}
	return "dashboard:" + peer.Login + "/" + peer.NodeID, ""
}

// maxRefused bounds Plane.refused: when it is full, a new device replaces one.
const maxRefused = 64

// AllowDashboard lets the tailnet device tsID, refused the dashboard since
// the plane started, open it while it keeps the same user or tags. If login
// is set, the device must still be refused under it: what the owner saw.
func (p *Plane) AllowDashboard(ctx context.Context, tsID, login string) (store.DashboardDevice, error) {
	p.mu.Lock()
	peer, ok := p.refused[tsID]
	p.mu.Unlock()
	if !ok {
		return store.DashboardDevice{}, &proto.Error{Code: proto.CodeNotFound, Message: "device " + tsID +
			" has not opened the dashboard since the plane started; open it there first"}
	}
	if ownAddress(peer.Addrs) {
		return store.DashboardDevice{}, &proto.Error{Code: proto.CodeDenied, Message: p.ownDevice(peer.Name)}
	}
	if login != "" && login != peer.Login {
		return store.DashboardDevice{}, fmt.Errorf("%w: %s now signs in as %s, not %s; look at it again before allowing it",
			errSignInChanged, peer.Name, peer.Login, login)
	}
	d := store.DashboardDevice{TailscaleID: tsID, Login: peer.Login, Name: peer.Name, AllowedAt: p.now()}
	if err := p.store.AllowDashboard(ctx, d); errors.Is(err, store.ErrNotFound) {
		return d, &proto.Error{Code: proto.CodeDenied, Message: peer.Name + " is a Fleet node"}
	} else if err != nil {
		return d, err
	}
	// Unless refused since under another user or tags, which stays pending.
	p.mu.Lock()
	if cur, ok := p.refused[tsID]; ok && cur.Login == peer.Login {
		delete(p.refused, tsID)
	}
	p.mu.Unlock()
	p.log.Info("device allowed on the dashboard", "device", peer.Name, "login", peer.Login, "tailscale_id", tsID)
	return d, nil
}

var errSignInChanged = errors.New("the device's sign-in changed")

// ownDevice explains why the plane's own machine may not open the
// dashboard over the tailnet.
func (p *Plane) ownDevice(name string) string {
	return fmt.Sprintf("%s is the plane's own machine. Virtual machines and containers there can reach the plane "+
		"as this device, so it may not open the dashboard over the tailnet; open %s on it instead.",
		name, cmp.Or(p.localURL, "the dashboard on localhost"))
}

// dashboard serves the web app and the admin API to the requests admit
// returns, with Origin checked against scheme.
func (p *Plane) dashboard(static fs.FS, scheme string, admit func(http.ResponseWriter, *http.Request) *http.Request) http.Handler {
	if static == nil {
		static = emptyFS{}
	}
	api := p.AdminHandler()
	files := http.FileServerFS(static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
		if r = admit(w, r); r == nil {
			return
		}

		if strings.HasPrefix(r.URL.Path, "/admin/") {
			if forgeable(r) {
				if r.Header.Get(UIHeader) == "" {
					httpError(w, http.StatusForbidden, "missing "+UIHeader+" header")
					return
				}
				if o := r.Header.Get("Origin"); o != "" && o != scheme+"://"+r.Host {
					httpError(w, http.StatusForbidden, "cross-origin request refused")
					return
				}
			}
			h.Set("Cache-Control", "no-store")
			api.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == MCPPath {
			http.NotFound(w, r)
			return
		}
		// A client-side route: serve the app and let it route.
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if name == "" || name == "index.html" {
			serveIndex(w, r, static)
			return
		}
		if fi, err := fs.Stat(static, name); err != nil || fi.IsDir() {
			if path.Ext(name) != "" {
				http.NotFound(w, r)
				return
			}
			serveIndex(w, r, static)
			return
		}
		if strings.HasPrefix(name, "assets/") {
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		files.ServeHTTP(w, r)
	})
}

// forgeable reports whether r must prove it came from the dashboard: it
// changes something, or (a refreshed update check) makes the plane call
// GitHub, which a cross-site page could otherwise trigger at will.
func forgeable(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return true
	}
	return r.URL.Path == "/admin/plane/update" && r.URL.Query().Has("refresh")
}

func serveIndex(w http.ResponseWriter, r *http.Request, static fs.FS) {
	b, err := fs.ReadFile(static, "index.html")
	if err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("This fleet-plane was built without the dashboard. Run 'make web' and rebuild.\n")) //nolint:errcheck
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(b) //nolint:errcheck
}

// loopbackHost reports whether a Host header names this machine's loopback.
func loopbackHost(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

type emptyFS struct{}

func (emptyFS) Open(string) (fs.File, error) { return nil, fs.ErrNotExist }
