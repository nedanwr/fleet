package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/version"
)

// NormalizeURL accepts "fleet", "fleet.tailnet.ts.net", "http://fleet" or
// "https://fleet.tailnet.ts.net" and returns a URL with a scheme and no path.
func NormalizeURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("plane URL is empty")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("plane URL must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("plane URL %q has no host", s)
	}
	return u.Scheme + "://" + u.Host, nil
}

// Pair registers this machine with the plane at planeURL using a join token.
// It creates the node key if needed and writes the pairing record. Pairing an
// already paired state directory is refused; remove it first.
func Pair(ctx context.Context, st State, planeURL, token string, hc *http.Client) (*Config, error) {
	if _, err := st.LoadConfig(); err == nil {
		return nil, fmt.Errorf("already paired (%s); remove it to pair again", st.configPath())
	} else if !errors.Is(err, ErrNotPaired) {
		return nil, err
	}
	base, err := NormalizeURL(planeURL)
	if err != nil {
		return nil, err
	}
	if Privileged() {
		if err := st.Secure(); err != nil {
			return nil, err
		}
	}
	key, _, err := keys.LoadOrCreate(st.KeyPath())
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(gateway.PairRequest{
		Token:     strings.TrimSpace(token),
		PublicKey: keys.Public(key),
		Profile:   CollectProfile(),
	})
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+gateway.PairPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reaching the plane: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		json.NewDecoder(res.Body).Decode(&e) //nolint:errcheck
		if e.Error == "" {
			e.Error = res.Status
		}
		return nil, fmt.Errorf("plane refused pairing: %s", e.Error)
	}
	var pr gateway.PairResponse
	if err := json.NewDecoder(res.Body).Decode(&pr); err != nil {
		return nil, fmt.Errorf("bad pairing response: %w", err)
	}
	planePub, err := keys.ParsePublic(pr.PlanePublicKey)
	if err != nil {
		return nil, fmt.Errorf("bad plane key: %w", err)
	}
	if gateway.PlaneID(planePub) != pr.PlaneID {
		return nil, errors.New("plane ID does not match its public key")
	}
	cfg := &Config{NodeID: pr.NodeID, PlaneID: pr.PlaneID, PlaneURL: base, PlanePublicKey: planePub}
	if err := st.saveConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// CollectProfile describes this machine. Phase 3 adds toolchains, package
// managers and services.
func CollectProfile() gateway.Profile {
	host, _ := os.Hostname()
	return gateway.Profile{
		Hostname: host,
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		Shell:    defaultShell(),
		Software: version.Version,
		Protocol: proto.Version,
	}
}

func defaultShell() string {
	if runtime.GOOS == "windows" {
		return "powershell"
	}
	if sh := os.Getenv("SHELL"); sh != "" {
		return sh[strings.LastIndexByte(sh, '/')+1:]
	}
	return "sh"
}
