package plane

import (
	"io/fs"
	"net"
	"net/http"
	"path"
	"strings"
	"time"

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
	URL         string `json:"url,omitempty"`     // on the tailnet
	MCPURL      string `json:"mcp_url,omitempty"` // for remote agents, with a token
	Version     string `json:"version"`
	LocalNodeID string `json:"local_node_id,omitempty"`
	// Executable is the binary the plane runs, which 'fleet plane update'
	// replaces.
	Executable string `json:"executable,omitempty"`
	// StartedAt is when this plane process started.
	StartedAt time.Time `json:"started_at"`
}

// Info describes the plane.
func (p *Plane) Info() PlaneInfo {
	info := PlaneInfo{ID: p.id, URL: p.url, Version: version.Version, LocalNodeID: p.LocalNodeID(), Executable: p.exe,
		StartedAt: p.started}
	if p.url != "" {
		info.MCPURL = p.url + MCPPath
	}
	return info
}

// UIHandler serves the dashboard: the compiled web app in static, and the
// admin API it calls. It must only listen on loopback. Requests must name a
// loopback host (so a DNS-rebinding page cannot reach it), and requests
// that change anything, or refresh the update check, must carry UIHeader and, if the browser sends an
// Origin, come from the dashboard's own.
func (p *Plane) UIHandler(static fs.FS) http.Handler {
	if static == nil {
		static = emptyFS{}
	}
	api := p.AdminHandler()
	files := http.FileServerFS(static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			httpError(w, http.StatusForbidden, "the dashboard only answers on localhost")
			return
		}
		h := w.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")

		if strings.HasPrefix(r.URL.Path, "/admin/") {
			if forgeable(r) {
				if r.Header.Get(UIHeader) == "" {
					httpError(w, http.StatusForbidden, "missing "+UIHeader+" header")
					return
				}
				if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
					httpError(w, http.StatusForbidden, "cross-origin request refused")
					return
				}
			}
			h.Set("Cache-Control", "no-store")
			api.ServeHTTP(w, r.WithContext(WithVia(r.Context(), "dashboard")))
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
