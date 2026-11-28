package plane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/nedanwr/fleet/internal/store"
)

// The admin API is served on a Unix socket in the plane's state directory,
// readable only by the plane's user. The fleet-plane CLI uses it to issue
// tokens, list nodes and revoke them; the dashboard will use the same calls.

// TokenResponse answers a token request.
type TokenResponse struct {
	Token       string    `json:"token"`
	ExpiresAt   time.Time `json:"expires_at"`
	PairCommand string    `json:"pair_command,omitempty"`
}

// AdminHandler serves the admin API.
func (p *Plane) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/tokens", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TTL string `json:"ttl"`
		}
		if r.ContentLength != 0 {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				httpError(w, http.StatusBadRequest, "bad request body")
				return
			}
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
		token, exp, err := p.IssueToken(r.Context(), ttl)
		if err != nil {
			httpError(w, http.StatusInternalServerError, err.Error())
			return
		}
		res := TokenResponse{Token: token, ExpiresAt: exp}
		if p.url != "" {
			res.PairCommand = fmt.Sprintf("fleet-node pair --plane %s --token %s", p.url, token)
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("GET /admin/nodes", func(w http.ResponseWriter, r *http.Request) {
		nodes, err := p.Nodes(r.Context())
		if err != nil {
			httpError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, nodes)
	})
	mux.HandleFunc("DELETE /admin/nodes/{id}", func(w http.ResponseWriter, r *http.Request) {
		switch err := p.Revoke(r.Context(), r.PathValue("id")); {
		case errors.Is(err, store.ErrNotFound):
			httpError(w, http.StatusNotFound, "no such node")
		case err != nil:
			httpError(w, http.StatusInternalServerError, err.Error())
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	return mux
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
	return &AdminClient{http: &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", path)
			},
		},
	}}
}

// Token issues a join token. A zero ttl uses the plane's default.
func (c *AdminClient) Token(ctx context.Context, ttl time.Duration) (TokenResponse, error) {
	var body any
	if ttl > 0 {
		body = map[string]string{"ttl": ttl.String()}
	}
	var res TokenResponse
	err := c.do(ctx, http.MethodPost, "/admin/tokens", body, &res)
	return res, err
}

// Nodes lists paired nodes.
func (c *AdminClient) Nodes(ctx context.Context) ([]NodeStatus, error) {
	var res []NodeStatus
	err := c.do(ctx, http.MethodGet, "/admin/nodes", nil, &res)
	return res, err
}

// Revoke revokes a node.
func (c *AdminClient) Revoke(ctx context.Context, nodeID string) error {
	return c.do(ctx, http.MethodDelete, "/admin/nodes/"+nodeID, nil, nil)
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
			return fmt.Errorf("cannot reach the plane's admin socket; is `fleet-plane serve` running? (%w)", err)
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
