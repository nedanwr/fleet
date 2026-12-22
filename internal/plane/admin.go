package plane

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/tools"
)

// The admin API is served on a Unix socket in the plane's state directory,
// readable only by the plane's user. The fleet plane CLI uses it to issue
// tokens, manage nodes, read the audit log and bridge stdio MCP; the
// dashboard will use the same calls.

// TokenResponse answers a token request.
type TokenResponse struct {
	Token       string           `json:"token"`
	ExpiresAt   time.Time        `json:"expires_at"`
	PairCommand string           `json:"pair_command,omitempty"`
	Install     *InstallCommands `json:"install,omitempty"`
}

// AdminHandler serves the admin API, on the admin socket and to the
// dashboard.
func (p *Plane) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/tokens", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TTL string `json:"ttl"`
		}
		if r.ContentLength != 0 && !decodeBody(w, r, 1024, &req) {
			return
		}
		var ttl time.Duration
		if req.TTL != "" {
			d, err := time.ParseDuration(req.TTL)
			if err != nil || d <= 0 || d > 24*time.Hour {
				httpError(w, http.StatusBadRequest, "ttl must be a duration between 0 and 24h")
				return
			}
			ttl = d
		}
		start, cmd := p.now(), "create join token"
		token, exp, err := p.IssueToken(r.Context(), ttl)
		if err == nil {
			cmd += ", expires " + exp.UTC().Format(time.RFC3339)
		}
		p.auditPlane(r.Context(), "plane.token", cmd, start, err)
		if err != nil {
			httpError(w, http.StatusInternalServerError, err.Error())
			return
		}
		res := TokenResponse{Token: token, ExpiresAt: exp}
		if p.url != "" {
			res.PairCommand = fmt.Sprintf("fleet-node install --plane %s --token %s", p.url, token)
			ic := installCommands(p.url, token)
			res.Install = &ic
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("GET /admin/plane", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, p.Info())
	})
	mux.HandleFunc("GET /admin/plane/update", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, p.CheckPlaneUpdate(r.Context(), r.URL.Query().Get("refresh") != ""))
	})
	mux.HandleFunc("POST /admin/plane/update", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Version string `json:"version"`
		}
		if r.ContentLength != 0 {
			// One object and nothing after it: `{}x` must not pass as an
			// empty version, which would install the latest release.
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			if err := dec.Decode(&req); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
				httpError(w, http.StatusBadRequest, "bad request body")
				return
			}
		}
		res, err := p.UpdatePlane(r.Context(), req.Version)
		if err != nil {
			httpError(w, protoStatus(err), protoMessage(err))
			return
		}
		writeJSON(w, http.StatusOK, res)
		if res.Restarting {
			p.RestartPlane() //nolint:errcheck // UpdatePlane checked it can
		}
	})
	mux.HandleFunc("POST /admin/plane/restart", func(w http.ResponseWriter, r *http.Request) {
		if err := p.RestartPlane(); err != nil {
			httpError(w, protoStatus(err), protoMessage(err))
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]bool{"restarting": true})
	})
	mux.HandleFunc("PUT /admin/plane/https", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if tailnetSession(w, r) || !decodeBody(w, r, 1024, &req) {
			return
		}
		if req.Enabled == nil {
			httpError(w, http.StatusBadRequest, "enabled is required")
			return
		}
		on := *req.Enabled
		if p.switchHTTPS == nil || p.restart == nil {
			httpError(w, http.StatusNotImplemented, "this plane cannot switch HTTPS")
			return
		}
		p.mu.Lock()
		cur := p.https
		p.mu.Unlock()
		if cur.Enabled == on && cur.Serving == on {
			writeJSON(w, http.StatusOK, map[string]bool{"restarting": false})
			return
		}
		start, word := p.now(), "off"
		if on {
			word = "on"
		}
		refusal, err := p.switchHTTPS(r.Context(), on)
		if refusal != "" {
			err = errors.New(refusal)
		} else if err == nil {
			p.mu.Lock()
			p.https.Enabled = on
			p.mu.Unlock()
			// Refused only while an update installs, which may yet fail.
			if p.RestartPlane() != nil {
				err = proto.Errorf(proto.CodeUnavailable, "Saved: HTTPS goes %s at the plane's next restart. "+
					"The plane is installing an update, so it cannot restart now.", word)
			}
		}
		p.auditPlane(r.Context(), "plane.https", "https "+word, start, err)
		switch {
		case refusal != "":
			httpError(w, http.StatusConflict, refusal)
		case err != nil:
			httpError(w, protoStatus(err), protoMessage(err))
		default:
			writeJSON(w, http.StatusOK, map[string]bool{"restarting": true})
		}
	})
	mux.HandleFunc("GET /admin/dashboard/devices", func(w http.ResponseWriter, r *http.Request) {
		list, err := p.store.DashboardDevices(r.Context())
		respond(w, list, err)
	})
	// Devices refused the dashboard that may be allowed: not nodes, nor the
	// plane's own machine, nor one allowed as it is now (since refused).
	mux.HandleFunc("GET /admin/dashboard/pending", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		peers := slices.Collect(maps.Values(p.refused))
		p.mu.Unlock()
		type pending struct {
			TailscaleID string `json:"tailscale_id"`
			Login       string `json:"login"`
			Name        string `json:"name"`
		}
		out := []pending{}
		for _, peer := range peers {
			login, node, err := p.store.DashboardAccess(r.Context(), peer.NodeID)
			if err != nil {
				httpError(w, http.StatusInternalServerError, err.Error())
				return
			}
			// One allowed under an earlier user or tags is listed in both,
			// with its login then and now; allowing replaces the grant.
			if !node && login != peer.Login && !ownAddress(peer.Addrs) {
				out = append(out, pending{peer.NodeID, peer.Login, peer.Name})
			}
		}
		slices.SortFunc(out, func(a, b pending) int { return strings.Compare(a.Name, b.Name) })
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /admin/dashboard/devices/{id}", func(w http.ResponseWriter, r *http.Request) {
		if tailnetSession(w, r) {
			return
		}
		// The dashboard sends the login it showed; the CLI sends nothing.
		var req struct {
			Login string `json:"login"`
		}
		if r.ContentLength != 0 && !decodeBody(w, r, 1024, &req) {
			return
		}
		start, id := p.now(), r.PathValue("id")
		d, err := p.AllowDashboard(r.Context(), id, req.Login)
		cmd := "dashboard allow " + id
		if d.Name != "" {
			cmd += " (" + d.Name + ")"
		}
		p.auditPlane(r.Context(), "plane.dashboard", cmd, start, err)
		if errors.Is(err, errSignInChanged) {
			httpError(w, http.StatusConflict, err.Error())
			return
		} else if err != nil {
			httpError(w, protoStatus(err), protoMessage(err))
			return
		}
		writeJSON(w, http.StatusOK, d)
	})
	mux.HandleFunc("DELETE /admin/dashboard/devices/{id}", func(w http.ResponseWriter, r *http.Request) {
		if tailnetSession(w, r) {
			return
		}
		start, id := p.now(), r.PathValue("id")
		err := p.store.DisallowDashboard(r.Context(), id)
		p.auditPlane(r.Context(), "plane.dashboard", "dashboard revoke "+id, start, err)
		deleted(w, err, "no such device")
	})
	mux.HandleFunc("GET /admin/devices", func(w http.ResponseWriter, r *http.Request) {
		list, err := p.Devices(r.Context())
		respond(w, list, err)
	})
	mux.HandleFunc("POST /admin/installs", func(w http.ResponseWriter, r *http.Request) {
		var req InstallRequest
		if !decodeBody(w, r, 4096, &req) {
			return
		}
		job, err := p.StartInstall(req)
		if err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return
		}
		// The host only: what is before it may hold a password typed by mistake.
		host := job.Target[strings.LastIndex(job.Target, "@")+1:]
		p.auditPlane(r.Context(), "plane.install", "install "+host, job.Started, nil)
		writeJSON(w, http.StatusAccepted, job)
	})
	mux.HandleFunc("GET /admin/installs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, p.Installs())
	})
	mux.HandleFunc("GET /admin/installs/{id}", func(w http.ResponseWriter, r *http.Request) {
		job, ok := p.Install(r.PathValue("id"))
		if !ok {
			httpError(w, http.StatusNotFound, "no such install")
			return
		}
		writeJSON(w, http.StatusOK, job)
	})
	mux.HandleFunc("GET /admin/nodes", func(w http.ResponseWriter, r *http.Request) {
		nodes, err := p.Nodes(r.Context())
		respond(w, nodes, err)
	})
	mux.HandleFunc("GET /admin/nodes/{id}/metrics", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		win, err := parseWindow(q.Get("window"))
		if err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return
		}
		points := metricsPoints
		if q.Has("points") {
			if points, err = strconv.Atoi(q.Get("points")); err != nil || points < 1 || points > 1000 {
				httpError(w, http.StatusBadRequest, "points: give a number from 1 to 1000")
				return
			}
		}
		t, err := p.resolve(r.Context(), r.PathValue("id"))
		if err != nil {
			httpError(w, http.StatusNotFound, err.Error())
			return
		}
		nm, err := p.metrics(r.Context(), t, win, points)
		respond(w, nm, err)
	})
	mux.HandleFunc("GET /admin/storage", func(w http.ResponseWriter, r *http.Request) {
		nodes, err := p.fleetDisks(r.Context())
		respond(w, nodes, err)
	})
	mux.HandleFunc("PUT /admin/storage/auto", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Enabled      *bool `json:"enabled"`
			EveryMinutes *int  `json:"every_minutes"`
		}
		if !decodeBody(w, r, 1024, &req) {
			return
		}
		if req.Enabled == nil && req.EveryMinutes == nil ||
			req.EveryMinutes != nil && !slices.Contains(autoScanMinutes, *req.EveryMinutes) {
			httpError(w, http.StatusBadRequest, "give enabled, every_minutes or both; every_minutes is 30, 60, 360 or 1440")
			return
		}
		start, word := p.now(), "off"
		set, changed, err := p.setAutoScan(req.Enabled, req.EveryMinutes)
		if set.Enabled {
			word = "on"
		}
		if changed || err != nil {
			p.auditPlane(r.Context(), "plane.auto_scan",
				fmt.Sprintf("automatic storage scans %s, every %d minutes", word, set.EveryMinutes), start, err)
		}
		respond(w, set, err)
	})
	mux.HandleFunc("GET /admin/nodes/{id}/storage", func(w http.ResponseWriter, r *http.Request) {
		t, err := p.resolve(r.Context(), r.PathValue("id"))
		if err != nil {
			httpError(w, http.StatusNotFound, err.Error())
			return
		}
		p.mu.Lock()
		scans := append([]AutoScan{}, p.scans[t.ID]...)
		p.mu.Unlock()
		writeJSON(w, http.StatusOK, scans)
	})
	mux.HandleFunc("POST /admin/nodes/{id}/storage", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Path    string `json:"path"`
			Elevate bool   `json:"elevate"`
		}
		if !decodeBody(w, r, 8192, &req) {
			return
		}
		t, err := p.resolve(r.Context(), r.PathValue("id"))
		if err != nil {
			httpError(w, http.StatusNotFound, err.Error())
			return
		}
		if !t.Online {
			httpError(w, http.StatusServiceUnavailable, "node "+t.Hostname+" is offline")
			return
		}
		start := p.now()
		du, err := p.storage(r.Context(), t.NodeStatus, req.Path, req.Elevate, false)
		// Unsupported here means an old node; without a supervisor the node
		// denies elevation itself.
		if err = p.auditAdmin(r.Context(), t, tools.Storage, strings.TrimSpace("storage "+req.Path), req.Elevate, start, err, ""); err != nil {
			httpError(w, protoStatus(err), protoMessage(err))
			return
		}
		writeJSON(w, http.StatusOK, du)
	})
	mux.HandleFunc("PUT /admin/nodes/{id}/note", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Note string `json:"note"`
		}
		if !decodeBody(w, r, maxNote+1024, &req) {
			return
		}
		if len(req.Note) > maxNote {
			httpError(w, http.StatusBadRequest, fmt.Sprintf("FLEET.md must be at most %d bytes", maxNote))
			return
		}
		p.updateNode(w, r, func(ctx context.Context, id string) error { return p.store.SetNote(ctx, id, req.Note) })
	})
	mux.HandleFunc("PUT /admin/nodes/{id}/tags", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tags []string `json:"tags"`
		}
		if !decodeBody(w, r, 4096, &req) {
			return
		}
		// The built-in tag comes back from GET /admin/nodes; it is never stored.
		req.Tags = slices.DeleteFunc(req.Tags, isPlaneTag)
		tags, err := normalizeTags(req.Tags)
		if err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return
		}
		p.updateNode(w, r, func(ctx context.Context, id string) error { return p.store.SetTags(ctx, id, tags) })
	})
	mux.HandleFunc("PUT /admin/nodes/{id}/elevation", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Elevation string `json:"elevation"`
		}
		if !decodeBody(w, r, 1024, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), elevationTimeout)
		defer cancel()
		res, err := p.SetElevation(ctx, r.PathValue("id"), req.Elevation)
		if err != nil {
			httpError(w, protoStatus(err), protoMessage(err))
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("POST /admin/nodes/{id}/update", func(w http.ResponseWriter, r *http.Request) {
		res, err := p.UpdateNode(r.Context(), r.PathValue("id"))
		if err != nil {
			httpError(w, protoStatus(err), protoMessage(err))
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("GET /admin/audit", func(w http.ResponseWriter, r *http.Request) {
		q := store.AuditQuery{}
		if ref := r.URL.Query().Get("node"); ref != "" {
			t, err := p.resolve(r.Context(), ref)
			if err != nil {
				httpError(w, http.StatusNotFound, err.Error())
				return
			}
			q.NodeID = t.ID
		}
		q.Limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
		q.Before, _ = strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
		entries, err := p.store.Audit(r.Context(), q)
		respond(w, entries, err)
	})
	mux.HandleFunc("POST /admin/mcp-tokens", func(w http.ResponseWriter, r *http.Request) {
		if tailnetSession(w, r) {
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
			httpError(w, http.StatusBadRequest, "a token needs a name")
			return
		}
		start, name := p.now(), strings.TrimSpace(req.Name)
		res, err := p.IssueMCPToken(r.Context(), name)
		cmd := "mcp-token create " + name
		if err == nil {
			cmd += " (" + res.ID + ")"
		}
		p.auditPlane(r.Context(), "plane.mcp_token", cmd, start, err)
		respond(w, res, err)
	})
	mux.HandleFunc("GET /admin/mcp-tokens", func(w http.ResponseWriter, r *http.Request) {
		list, err := p.store.MCPTokens(r.Context())
		respond(w, list, err)
	})
	mux.HandleFunc("DELETE /admin/mcp-tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		start, id := p.now(), r.PathValue("id")
		err := p.store.DeleteMCPToken(r.Context(), id)
		if !errors.Is(err, store.ErrNotFound) {
			p.auditPlane(r.Context(), "plane.mcp_token", "mcp-token revoke "+id, start, err)
		}
		deleted(w, err, "no such token")
	})
	mux.HandleFunc("GET /admin/secrets", func(w http.ResponseWriter, r *http.Request) {
		list, err := p.Secrets(r.Context())
		respond(w, list, err)
	})
	mux.HandleFunc("PUT /admin/secrets/{name}", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Value string   `json:"value"`
			Scope []string `json:"scope"`
		}
		if !decodeBody(w, r, 2*maxSecretValue, &req) {
			return
		}
		if err := p.SetSecret(r.Context(), r.PathValue("name"), []byte(req.Value), req.Scope); err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /admin/secrets/{name}", func(w http.ResponseWriter, r *http.Request) {
		deleted(w, p.DeleteSecret(r.Context(), r.PathValue("name")), "no such secret")
	})
	// The stdio bridge ('fleet plane mcp') forwards here. Only the plane's
	// own user can open the socket, so no token is needed.
	local := p.mcp.HTTPHandler()
	mux.Handle(MCPPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local.ServeHTTP(w, r.WithContext(WithVia(r.Context(), "local")))
	}))
	mux.HandleFunc("DELETE /admin/nodes/{id}", func(w http.ResponseWriter, r *http.Request) {
		deleted(w, p.Revoke(r.Context(), r.PathValue("id")), "no such node")
	})
	// On the admin socket the caller is the CLI; the dashboard marks its own.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Context().Value(viaKey{}).(string); !ok {
			r = r.WithContext(WithVia(r.Context(), "cli"))
		}
		mux.ServeHTTP(w, r)
	})
}

// SocketHandler is AdminHandler plus the call served on the admin socket
// only, which just the plane's own user can open: the CLI's report of its
// plane update.
func (p *Plane) SocketHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", p.AdminHandler())
	// 'fleet plane update' replaces the binary itself and reports it here.
	mux.HandleFunc("POST /admin/plane/update/audit", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Update     string `json:"update"`
			Error      string `json:"error"`
			DurationMS int64  `json:"duration_ms"`
		}
		if !decodeBody(w, r, 4096, &req) {
			return
		}
		if req.Update == "" || req.DurationMS < 0 || req.DurationMS > 86_400_000 {
			httpError(w, http.StatusBadRequest, "bad request body")
			return
		}
		start := p.now().Add(-time.Duration(req.DurationMS) * time.Millisecond)
		if err := p.auditPlaneUpdate(r.Context(), "cli", start, req.Update, req.Error); err != nil {
			httpError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

// tailnetSession refuses r if it came through a tailnet device's dashboard:
// such a device may not admit others, create an agent token that outlives its
// own access, or switch HTTPS off under itself.
func tailnetSession(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(viaOf(r.Context()), "dashboard:") {
		return false
	}
	httpError(w, http.StatusForbidden, "only the dashboard on the plane's machine, or the CLI there, may do this")
	return true
}

// auditPlane records an admin action on the plane itself, begun at start.
func (p *Plane) auditPlane(ctx context.Context, tool, command string, start time.Time, err error) {
	e := store.AuditEntry{At: start, Via: viaOf(ctx), Tool: tool, Hostname: "plane", Command: command,
		Duration: p.now().Sub(start).Milliseconds()}
	if err != nil {
		e.Error = protoMessage(err)
	}
	if aerr := p.store.AddAudit(context.WithoutCancel(ctx), e); aerr != nil {
		p.log.Warn("writing audit log", "err", aerr)
	}
}

// decodeBody decodes a JSON body of at most limit bytes into v, answering
// 400 if it cannot.
func decodeBody(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v); err != nil {
		httpError(w, http.StatusBadRequest, "bad request body")
		return false
	}
	return true
}

// respond answers v, or a 500 if err is set.
func respond(w http.ResponseWriter, v any, err error) {
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// deleted answers a delete: notFound for a missing item, else 500 or 204.
func deleted(w http.ResponseWriter, err error, notFound string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpError(w, http.StatusNotFound, notFound)
	case err != nil:
		httpError(w, http.StatusInternalServerError, err.Error())
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// protoMessage is an error's message without its proto code.
func protoMessage(err error) string {
	var pe *proto.Error
	if errors.As(err, &pe) {
		return pe.Message
	}
	return err.Error()
}

// protoStatus maps a proto error code to an HTTP status.
func protoStatus(err error) int {
	var pe *proto.Error
	if !errors.As(err, &pe) {
		return http.StatusInternalServerError
	}
	switch pe.Code {
	case proto.CodeBadRequest:
		return http.StatusBadRequest
	case proto.CodeNotFound:
		return http.StatusNotFound
	case proto.CodeUnauthorized, proto.CodeDenied:
		return http.StatusForbidden
	case proto.CodeUnsupported:
		return http.StatusNotImplemented
	case proto.CodeUnavailable:
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// maxNote bounds a node's FLEET.md.
const maxNote = 64 << 10

var tagRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)

func normalizeTags(in []string) ([]string, error) {
	out := []string{}
	for _, t := range in {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" || slices.Contains(out, t) {
			continue
		}
		if !tagRE.MatchString(t) {
			return nil, fmt.Errorf("invalid tag %q: use lowercase letters, digits, '.', '_' and '-'", t)
		}
		out = append(out, t)
	}
	if len(out) > 32 {
		return nil, errors.New("at most 32 tags")
	}
	return out, nil
}

// updateNode resolves the {id} path value (an ID or hostname) and applies f.
func (p *Plane) updateNode(w http.ResponseWriter, r *http.Request, f func(context.Context, string) error) {
	t, err := p.resolve(r.Context(), r.PathValue("id"))
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	if err := f(r.Context(), t.ID); errors.Is(err, store.ErrNotFound) {
		httpError(w, http.StatusNotFound, "no such node")
		return
	} else if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": t.ID, "hostname": t.Hostname})
}

// MCPTokenResponse answers a token request. Token is shown only once.
type MCPTokenResponse struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Token string `json:"token"`
	URL   string `json:"url,omitempty"`
}

// IssueMCPToken creates a bearer token for the tailnet MCP endpoint.
func (p *Plane) IssueMCPToken(ctx context.Context, name string) (MCPTokenResponse, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return MCPTokenResponse{}, err
	}
	token := "fleet_mt_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
	id := "t-" + keys.ShortHash(b, 8)
	if err := p.store.AddMCPToken(ctx, id, name, tokenHash(token), p.now()); err != nil {
		return MCPTokenResponse{}, err
	}
	p.log.Info("mcp token issued", "id", id, "name", name)
	return MCPTokenResponse{ID: id, Name: name, Token: token, URL: p.Info().MCPURL}, nil
}

// tokenAuth admits requests bearing a valid MCP token and records which one
// in the request context.
func (p *Plane) tokenAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="fleet"`)
			httpError(w, http.StatusUnauthorized, "an MCP token is required; create one with 'fleet plane mcp-token create'")
			return
		}
		t, err := p.store.MCPTokenByHash(r.Context(), tokenHash(strings.TrimSpace(tok)), p.now())
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				p.log.Error("checking mcp token", "err", err)
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="fleet", error="invalid_token"`)
			httpError(w, http.StatusUnauthorized, "invalid or revoked MCP token")
			return
		}
		next.ServeHTTP(w, r.WithContext(WithVia(r.Context(), "token:"+t.Name)))
	})
}

// ListenAdmin listens on the Unix socket at path, replacing a stale socket
// left by a previous run, and restricts it to the current user.
func ListenAdmin(path string) (net.Listener, error) {
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, fmt.Errorf("another fleet-plane is already serving %s", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// The state directory is 0700 already; this is belt and braces. Windows
	// ignores Unix modes and relies on the directory's ACL.
	_ = os.Chmod(path, 0o600)
	return ln, nil
}

// AdminClient talks to a running plane's admin socket.
type AdminClient struct {
	http *http.Client
}

// NewAdminClient returns a client for the socket at path.
func NewAdminClient(path string) *AdminClient {
	return &AdminClient{http: unixClient(path, 30*time.Second)}
}

// unixClient returns an HTTP client that dials the Unix socket at path.
func unixClient(path string, timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}
}

// call sends body to path and decodes the JSON answer as a T.
func call[T any](c *AdminClient, ctx context.Context, method, path string, body any) (T, error) {
	var res T
	err := c.do(ctx, method, path, body, &res)
	return res, err
}

// Token issues a join token. A zero ttl uses the plane's default.
func (c *AdminClient) Token(ctx context.Context, ttl time.Duration) (TokenResponse, error) {
	var body any
	if ttl > 0 {
		body = map[string]string{"ttl": ttl.String()}
	}
	return call[TokenResponse](c, ctx, http.MethodPost, "/admin/tokens", body)
}

func (c *AdminClient) Nodes(ctx context.Context) ([]NodeStatus, error) {
	return call[[]NodeStatus](c, ctx, http.MethodGet, "/admin/nodes", nil)
}

func (c *AdminClient) Revoke(ctx context.Context, nodeID string) error {
	return c.do(ctx, http.MethodDelete, "/admin/nodes/"+url.PathEscape(nodeID), nil, nil)
}

// SetNote replaces a node's FLEET.md. node is an ID or hostname.
func (c *AdminClient) SetNote(ctx context.Context, node, note string) error {
	return c.do(ctx, http.MethodPut, "/admin/nodes/"+url.PathEscape(node)+"/note", map[string]string{"note": note}, nil)
}

// SetTags replaces a node's tags and returns the tags it now has, built-in
// ones included.
func (c *AdminClient) SetTags(ctx context.Context, node string, tags []string) ([]string, error) {
	var res struct{ ID string }
	if err := c.do(ctx, http.MethodPut, "/admin/nodes/"+url.PathEscape(node)+"/tags", map[string][]string{"tags": tags}, &res); err != nil {
		return nil, err
	}
	list, err := c.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range list {
		if n.ID == res.ID {
			return n.Tags, nil
		}
	}
	return nil, fmt.Errorf("node %s is no longer paired", node)
}

func (c *AdminClient) SetElevation(ctx context.Context, node, elevation string) (gateway.ElevationResult, error) {
	return call[gateway.ElevationResult](c, ctx, http.MethodPut, "/admin/nodes/"+url.PathEscape(node)+"/elevation", map[string]string{"elevation": elevation})
}

// PlaneUpdate reports whether a newer plane release is out and which node
// release the plane hands out, asking GitHub if what the plane knows is
// stale (or now, with refresh).
func (c *AdminClient) PlaneUpdate(ctx context.Context, refresh bool) (PlaneUpdateStatus, error) {
	path := "/admin/plane/update"
	if refresh {
		path += "?refresh=1"
	}
	return call[PlaneUpdateStatus](c, ctx, http.MethodGet, path, nil)
}

// UpdateNode installs the plane's node binary on a node, which restarts on
// it. The transfer can outlast the client's usual timeout, so only ctx
// bounds it.
func (c *AdminClient) UpdateNode(ctx context.Context, node string) (gateway.UpdateResult, error) {
	hc := *c.http
	hc.Timeout = 0
	return call[gateway.UpdateResult](&AdminClient{http: &hc}, ctx, http.MethodPost, "/admin/nodes/"+url.PathEscape(node)+"/update", nil)
}

func (c *AdminClient) Plane(ctx context.Context) (PlaneInfo, error) {
	return call[PlaneInfo](c, ctx, http.MethodGet, "/admin/plane", nil)
}

// AuditPlaneUpdate records in the plane's audit log an update of its
// binary, "<from> -> <to>", that took d and failed with errMsg if set.
func (c *AdminClient) AuditPlaneUpdate(ctx context.Context, update, errMsg string, d time.Duration) error {
	return c.do(ctx, http.MethodPost, "/admin/plane/update/audit",
		map[string]any{"update": update, "error": errMsg, "duration_ms": d.Milliseconds()}, nil)
}

// RestartPlane asks the plane to restart on its binary.
func (c *AdminClient) RestartPlane(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/admin/plane/restart", nil, nil)
}

// StartInstall starts a push install over SSH.
func (c *AdminClient) StartInstall(ctx context.Context, req InstallRequest) (InstallJob, error) {
	return call[InstallJob](c, ctx, http.MethodPost, "/admin/installs", req)
}

// Install reads a push install's progress.
func (c *AdminClient) Install(ctx context.Context, id string) (InstallJob, error) {
	return call[InstallJob](c, ctx, http.MethodGet, "/admin/installs/"+url.PathEscape(id), nil)
}

// Audit reads the audit log, newest first.
func (c *AdminClient) Audit(ctx context.Context, node string, limit int) ([]store.AuditEntry, error) {
	q := url.Values{}
	if node != "" {
		q.Set("node", node)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return call[[]store.AuditEntry](c, ctx, http.MethodGet, "/admin/audit?"+q.Encode(), nil)
}

// CreateMCPToken issues a token for the tailnet MCP endpoint.
func (c *AdminClient) CreateMCPToken(ctx context.Context, name string) (MCPTokenResponse, error) {
	return call[MCPTokenResponse](c, ctx, http.MethodPost, "/admin/mcp-tokens", map[string]string{"name": name})
}

func (c *AdminClient) MCPTokens(ctx context.Context) ([]store.MCPToken, error) {
	return call[[]store.MCPToken](c, ctx, http.MethodGet, "/admin/mcp-tokens", nil)
}

func (c *AdminClient) RevokeMCPToken(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/admin/mcp-tokens/"+url.PathEscape(id), nil, nil)
}

// DashboardDevices lists the tailnet devices allowed to open the dashboard.
func (c *AdminClient) DashboardDevices(ctx context.Context) ([]store.DashboardDevice, error) {
	return call[[]store.DashboardDevice](c, ctx, http.MethodGet, "/admin/dashboard/devices", nil)
}

// AllowDashboard lets a tailnet device, by its Tailscale ID, open the
// dashboard.
func (c *AdminClient) AllowDashboard(ctx context.Context, id string) (store.DashboardDevice, error) {
	return call[store.DashboardDevice](c, ctx, http.MethodPost, "/admin/dashboard/devices/"+url.PathEscape(id), nil)
}

func (c *AdminClient) DisallowDashboard(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/admin/dashboard/devices/"+url.PathEscape(id), nil, nil)
}

// Secrets lists the vault's secrets, without values.
func (c *AdminClient) Secrets(ctx context.Context) ([]SecretInfo, error) {
	return call[[]SecretInfo](c, ctx, http.MethodGet, "/admin/secrets", nil)
}

// SetSecret creates or replaces a secret available to the nodes in scope.
func (c *AdminClient) SetSecret(ctx context.Context, name, value string, scope []string) error {
	return c.do(ctx, http.MethodPut, "/admin/secrets/"+url.PathEscape(name), map[string]any{"value": value, "scope": scope}, nil)
}

func (c *AdminClient) DeleteSecret(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/admin/secrets/"+url.PathEscape(name), nil, nil)
}

// mcpBridgeWait bounds how long a tool call through MCPBridge waits for a
// plane that is still starting. Its admin socket opens only after the
// tailnet join, which took 18s on a loaded boot.
var mcpBridgeWait = 30 * time.Second

// MCPBridge returns a function that answers one JSON-RPC message, for the
// stdio bridge. It forwards tool calls to the plane's MCP endpoint and
// answers the rest itself: a client may give up on the handshake (Codex
// after 10s) before a starting plane opens its socket. It has no timeout:
// tool calls may run for minutes, and cancelling ctx cancels the call.
// Until it first reaches the plane, it retries a failed dial for up to
// mcpBridgeWait; a failed dial sent nothing, so no call is delivered twice.
func MCPBridge(socket string) func(ctx context.Context, msg []byte) ([]byte, error) {
	hc := unixClient(socket, 0)
	local := (&Plane{}).MCP() // never runs a tool, so it needs no state
	var reached atomic.Bool
	return func(ctx context.Context, msg []byte) ([]byte, error) {
		var m struct {
			Method string `json:"method"`
		}
		json.Unmarshal(msg, &m) //nolint:errcheck // Handle reports bad messages
		if m.Method != "tools/call" {
			return local.Handle(ctx, msg), nil
		}
		deadline := time.Now().Add(mcpBridgeWait)
		var res *http.Response
		for {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://plane"+MCPPath, bytes.NewReader(msg))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if res, err = hc.Do(req); err == nil {
				reached.Store(true)
				break
			}
			// Give up rather than dial at or past the deadline.
			var op *net.OpError
			if reached.Load() || !errors.As(err, &op) || op.Op != "dial" || errors.Is(err, os.ErrPermission) || time.Until(deadline) <= 250*time.Millisecond {
				return nil, fmt.Errorf("fleet-plane is not reachable at %s; start it with 'fleet plane serve' (%v)", socket, err)
			}
			select {
			case <-time.After(250 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			return nil, err
		}
		switch {
		case res.StatusCode == http.StatusAccepted:
			return nil, nil
		case res.StatusCode != http.StatusOK:
			return nil, fmt.Errorf("plane answered %s", res.Status)
		}
		return body, nil
	}
}

func (c *AdminClient) do(ctx context.Context, method, path string, body, result any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://plane"+path, rd)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		if strings.Contains(err.Error(), "connect:") {
			return fmt.Errorf("cannot reach the plane's admin socket; is `fleet plane serve` running? (%w)", err)
		}
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		json.NewDecoder(res.Body).Decode(&e) //nolint:errcheck
		if e.Error == "" {
			e.Error = res.Status
		}
		return errors.New(e.Error)
	}
	if result == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(result)
}
