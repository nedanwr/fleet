package plane

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/tools"
)

// This file is the secrets vault. Values are sealed with AES-256-GCM under
// the plane's vault key (bound to the secret's name) before they reach the
// database. Agents only ever see names: they pass secret://<name> in a
// command's environment, the worker asks the plane for the value when the
// command starts, and every known value is scrubbed from output before it
// is returned, stored or logged.

// VaultKeySize is the size of the vault key.
const VaultKeySize = 32

// LoadOrCreateVaultKey reads the vault key at path, creating it (readable
// only by the owner) if it does not exist.
func LoadOrCreateVaultKey(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		if len(b) != VaultKeySize {
			return nil, fmt.Errorf("%s: vault key is %d bytes, want %d", path, len(b), VaultKeySize)
		}
		return b, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	b = make([]byte, VaultKeySize)
	rand.Read(b) //nolint:errcheck // never fails
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return nil, err
	}
	return b, f.Close()
}

// Secret limits.
const (
	maxSecretValue = 64 << 10
	minSecretValue = 4 // shorter values would scrub ordinary output
)

var secretNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func (p *Plane) aead() cipher.AEAD {
	block, err := aes.NewCipher(p.vaultKey)
	if err != nil {
		panic(err) // the key size is checked in New
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return g
}

func (p *Plane) seal(name string, value []byte) (nonce, sealed []byte) {
	g := p.aead()
	nonce = make([]byte, g.NonceSize())
	rand.Read(nonce) //nolint:errcheck // never fails
	return nonce, g.Seal(nil, nonce, value, []byte("fleet secret "+name))
}

func (p *Plane) open(sec store.Secret) ([]byte, error) {
	v, err := p.aead().Open(nil, sec.Nonce, sec.Sealed, []byte("fleet secret "+sec.Name))
	if err != nil {
		return nil, fmt.Errorf("secret %q cannot be decrypted with this plane's vault key", sec.Name)
	}
	return v, nil
}

// SecretInfo describes a secret without its value.
type SecretInfo struct {
	Name    string   `json:"name"`
	Scope   []string `json:"scope"` // hostnames, "tag:<tag>" or "*"
	Created string   `json:"created"`
	Updated string   `json:"updated"`
}

// SetSecret stores a secret available to the nodes in scope: node IDs or
// hostnames, "tag:<tag>", or "*" for every node.
func (p *Plane) SetSecret(ctx context.Context, name string, value []byte, scope []string) error {
	switch {
	case !secretNameRE.MatchString(name):
		return errors.New("secret names use letters, digits, '.', '_' and '-' (at most 64)")
	case len(value) < minSecretValue:
		return fmt.Errorf("secret values must be at least %d bytes", minSecretValue)
	case len(value) > maxSecretValue:
		return fmt.Errorf("secret values must be at most %d bytes", maxSecretValue)
	case bytes.IndexByte(value, 0) >= 0:
		return errors.New("secret values must not contain NUL bytes")
	case len(scope) == 0:
		return errors.New("say which nodes may use the secret (a node, tag:<tag>, or * for all)")
	}
	var ids []string
	for _, ref := range scope {
		ref = strings.TrimSpace(ref)
		switch {
		case ref == "*" || ref == "all":
			ref = "*"
		case strings.HasPrefix(ref, "tag:"):
			tags, err := normalizeTags([]string{ref[4:]})
			if err != nil || len(tags) != 1 {
				return fmt.Errorf("invalid scope %q", ref)
			}
			ref = "tag:" + tags[0]
		default:
			t, err := p.resolve(ctx, ref)
			if err != nil {
				return err
			}
			ref = t.ID
		}
		if !slices.Contains(ids, ref) {
			ids = append(ids, ref)
		}
	}
	nonce, sealed := p.seal(name, value)
	if err := p.store.PutSecret(ctx, store.Secret{Name: name, Nonce: nonce, Sealed: sealed, Scope: ids}, p.now()); err != nil {
		return err
	}
	p.secretsChanged()
	p.log.Info("secret stored", "name", name, "scope", strings.Join(ids, ","))
	return nil
}

// DeleteSecret removes a secret.
func (p *Plane) DeleteSecret(ctx context.Context, name string) error {
	if err := p.store.DeleteSecret(ctx, name); err != nil {
		return err
	}
	p.secretsChanged()
	p.log.Info("secret deleted", "name", name)
	return nil
}

// Secrets lists secrets with their scopes, never their values.
func (p *Plane) Secrets(ctx context.Context) ([]SecretInfo, error) {
	list, err := p.store.Secrets(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := p.store.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	host := map[string]string{}
	for _, n := range nodes {
		host[n.ID] = n.Hostname
	}
	out := []SecretInfo{}
	for _, s := range list {
		info := SecretInfo{Name: s.Name, Scope: []string{},
			Created: s.Created.UTC().Format("2006-01-02T15:04:05Z"), Updated: s.Updated.UTC().Format("2006-01-02T15:04:05Z")}
		for _, ref := range s.Scope {
			if h, ok := host[ref]; ok {
				ref = h
			} else if ref != "*" && !strings.HasPrefix(ref, "tag:") {
				ref += " (revoked)"
			}
			info.Scope = append(info.Scope, ref)
		}
		out = append(out, info)
	}
	return out, nil
}

// inScope reports whether a secret with scope may be used on node n.
func inScope(scope []string, n store.Node) bool {
	for _, ref := range scope {
		switch {
		case ref == "*", ref == n.ID:
			return true
		case strings.HasPrefix(ref, "tag:") && slices.Contains(n.Tags, ref[4:]):
			return true
		}
	}
	return false
}

// resolveSecrets answers a worker's gateway.MethodSecrets request.
func (s *session) resolveSecrets(ctx context.Context, body json.RawMessage) (any, error) {
	var req gateway.SecretsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, proto.Errorf(proto.CodeBadRequest, "bad request: %v", err)
	}
	if len(req.Names) == 0 || len(req.Names) > 64 {
		return nil, proto.Errorf(proto.CodeBadRequest, "name between 1 and 64 secrets")
	}
	p := s.plane
	n, err := p.store.Node(ctx, s.nodeID)
	if err != nil {
		return nil, &proto.Error{Code: proto.CodeNotFound, Message: "node revoked"}
	}
	all, err := p.store.Secrets(ctx, req.Names...)
	if err != nil {
		p.log.Error("reading secrets", "err", err)
		return nil, proto.Errorf(proto.CodeInternal, "reading secrets failed")
	}
	vault := make(map[string]store.Secret, len(all))
	for _, sec := range all {
		vault[sec.Name] = sec
	}
	res := gateway.SecretsResponse{Values: map[string]string{}}
	for _, name := range req.Names {
		sec, ok := vault[name]
		if !ok || !inScope(sec.Scope, n) {
			p.log.Warn("secret refused", "node", s.nodeID, "name", name)
			return nil, proto.Errorf(proto.CodeNotFound,
				"secret %q is not available on this node; fleet_secrets_list shows the ones that are", name)
		}
		v, err := p.open(sec)
		if err != nil {
			p.log.Error("opening secret", "name", name, "err", err)
			return nil, proto.Errorf(proto.CodeInternal, "%v", err)
		}
		res.Values[name] = string(v)
	}
	p.log.Info("secrets resolved", "node", s.nodeID, "names", strings.Join(req.Names, ","))
	return res, nil
}

// --- redaction ---

type secretValue struct {
	name        string
	value, rev  []byte // rev is value reversed
	fail, rfail []int  // KMP failure functions of value and rev
}

func newSecretValue(name string, v []byte) secretValue {
	r := slices.Clone(v)
	slices.Reverse(r)
	return secretValue{name, v, r, failure(v), failure(r)}
}

// redactor caches the vault's values for scrubbing output.
type redactor struct {
	mu     sync.Mutex
	loaded bool
	values []secretValue
}

func (p *Plane) secretsChanged() {
	p.redact.mu.Lock()
	p.redact.loaded, p.redact.values = false, nil
	p.redact.mu.Unlock()
}

func (p *Plane) secretValues(ctx context.Context) ([]secretValue, error) {
	p.redact.mu.Lock()
	defer p.redact.mu.Unlock()
	if p.redact.loaded {
		return p.redact.values, nil
	}
	list, err := p.store.Secrets(context.WithoutCancel(ctx))
	if err != nil {
		p.log.Error("loading secrets for redaction", "err", err)
		return nil, err // retry next time
	}
	var vals []secretValue
	seen := map[string]bool{}
	for _, s := range list {
		v, err := p.open(s)
		if err != nil {
			// A value already handed to a node could show up unredacted:
			// withhold output until the vault reads cleanly.
			p.log.Error("opening secret for redaction", "name", s.Name, "err", err)
			return nil, err
		}
		if !seen[string(v)] {
			seen[string(v)] = true
			vals = append(vals, newSecretValue(s.Name, v))
		}
	}
	p.redact.values, p.redact.loaded = vals, true
	return vals, nil
}

// Edges where output may start or stop partway through a value.
const (
	cutStart = 1 << iota // the output begins partway in (a tail or a byte range)
	cutEnd               // the output stops early (running, killed, or a byte range)
)

// scrub replaces every known secret value in b. It returns b itself when
// there is nothing to replace, and withholds b whole when any value cannot
// be loaded.
func (p *Plane) scrub(ctx context.Context, b []byte) []byte { return p.scrubCut(ctx, b, 0) }

// scrubCut is scrub for output that may also be cut at the edges in cut.
// Every byte of b that belongs to a value is redacted, and so is a piece of
// at least minSecretValue bytes of one at a cut edge. Each run of
// redacted bytes becomes one marker, named after the secret it starts with.
func (p *Plane) scrubCut(ctx context.Context, b []byte, cut int) []byte {
	if len(b) == 0 {
		return b
	}
	vals, err := p.secretValues(ctx)
	if err != nil {
		return []byte("[withheld: the secrets vault could not be read to redact this]")
	}
	var owner []int32 // per byte: 1 + the index of the value it belongs to
	mark := func(lo, hi, v int) {
		if owner == nil {
			owner = make([]int32, len(b))
		}
		for i := lo; i < hi; i++ {
			if owner[i] == 0 {
				owner[i] = int32(v + 1)
			}
		}
	}
	for vi, s := range vals {
		n := len(s.value)
		if bytes.Contains(b, s.value) {
			done := 0 // marked up to here, so dense matches cost O(len(b))
			scan(b, s.value, s.fail, false, func(i, k int) {
				if k == n {
					mark(max(i+1-n, done), i+1, vi)
					done = i + 1
				}
			})
		}
		if cut&cutEnd != 0 { // b ends with a value's beginning
			if k := scan(b[max(0, len(b)-n):], s.value, s.fail, false, nil); k >= minSecretValue {
				mark(len(b)-k, len(b), vi)
			}
		}
		if cut&cutStart != 0 { // b starts with a value's end
			if k := scan(b[:min(len(b), n)], s.rev, s.rfail, true, nil); k >= minSecretValue {
				mark(0, k, vi)
			}
		}
		// A byte range from inside a value.
		if cut == cutStart|cutEnd && len(b) >= minSecretValue && bytes.Contains(s.value, b) {
			mark(0, len(b), vi)
		}
	}
	if owner == nil {
		return b
	}
	var out []byte
	for i := 0; i < len(b); {
		j := i
		for j < len(b) && owner[j] == 0 {
			j++
		}
		out = append(out, b[i:j]...)
		if i = j; i < len(b) {
			out = append(out, "[redacted "+tools.SecretScheme+vals[owner[i]-1].name+"]"...)
			for i < len(b) && owner[i] != 0 {
				i++
			}
		}
	}
	return out
}

// failure is the KMP failure function of p: f[i] is the length of the
// longest proper prefix of p[:i+1] that is also its suffix.
func failure(p []byte) []int {
	f := make([]int, len(p))
	for i, k := 1, 0; i < len(p); i++ {
		for k > 0 && p[i] != p[k] {
			k = f[k-1]
		}
		if p[i] == p[k] {
			k++
		}
		f[i] = k
	}
	return f
}

// scan runs KMP for p over text in linear time, backwards if back, calling
// at (if set) after each text[i] with the length k of the longest prefix of
// p that ends there. It returns the last k.
func scan(text, p []byte, f []int, back bool, at func(i, k int)) int {
	k := 0
	for j := range text {
		i := j
		if back {
			i = len(text) - 1 - j
		}
		c := text[i]
		if k == len(p) {
			k = f[k-1]
		}
		for k > 0 && c != p[k] {
			k = f[k-1]
		}
		if c == p[k] {
			k++
		}
		if at != nil {
			at(i, k)
		}
	}
	return k
}

func (p *Plane) scrubString(ctx context.Context, s string) string {
	return string(p.scrub(ctx, []byte(s)))
}

// --- fleet_secrets_list ---

const descSecretsList = `List the secrets (names only) a node may use. Values are never shown. Pass one to a command through its environment as a reference, e.g. env {"PGPASSWORD": "secret://prod-db"} on fleet_exec, fleet_exec_many or fleet_shell: the node fills in the value when the command starts, and the value is redacted from any output. Without node, lists every secret and which nodes may use it. The user adds secrets with 'fleet plane secret set'.`

type secretsListArgs struct {
	Node string `json:"node" desc:"Node hostname or ID (omit for every secret)"`
}

func (p *Plane) toolSecretsList(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req secretsListArgs
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	a.Command = "secrets list"
	list, err := p.store.Secrets(ctx)
	if err != nil {
		return nil, err
	}
	if req.Node == "" {
		infos, err := p.Secrets(ctx)
		if err != nil {
			return nil, err
		}
		if len(infos) == 0 {
			return mcp.Text("No secrets in the vault. The user adds them with 'fleet plane secret set <name> --node <node>'."), nil
		}
		var w strings.Builder
		for _, s := range infos {
			fmt.Fprintf(&w, "%s%s  (nodes: %s)\n", tools.SecretScheme, s.Name, strings.Join(s.Scope, ", "))
		}
		return mcp.Text(w.String()), nil
	}
	t, err := p.resolve(ctx, req.Node)
	if err != nil {
		return nil, err
	}
	a.node(t)
	n, err := p.store.Node(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, s := range list {
		if inScope(s.Scope, n) {
			names = append(names, tools.SecretScheme+s.Name)
		}
	}
	if len(names) == 0 {
		return mcp.Textf("No secrets are available on %s.", t.Hostname), nil
	}
	return mcp.Textf("Secrets available on %s (pass as env values):\n%s\n", t.Hostname, strings.Join(names, "\n")), nil
}
