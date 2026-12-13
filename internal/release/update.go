package release

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// DowngradeError is returned by CheckUpdate for a release older than the
// running binary.
type DowngradeError struct{ From, To string }

func (e *DowngradeError) Error() string {
	return fmt.Sprintf("refusing to downgrade from %s to %s", e.From, e.To)
}

// CheckUpdate decides whether a binary may replace one running version
// current: manifest must be signed by key (see Verify) and list asset as
// exactly f, and, unless allowDowngrade, the release must not be older than
// current. Nodes and the plane check their updates with it.
func CheckUpdate(key ed25519.PublicKey, manifest, sig []byte, asset string, f File, current string, allowDowngrade bool) (*Manifest, error) {
	m, err := Verify(key, manifest, sig)
	if err != nil {
		return nil, err
	}
	if err := m.Check(asset, f); err != nil {
		return nil, err
	}
	if c, ok := Compare(m.Version, current); ok && c < 0 && !allowDowngrade {
		return nil, &DowngradeError{From: current, To: m.Version}
	}
	return m, nil
}

// Probe runs the binary at path with "version" and checks it reports being
// cmd (fleet-node or fleet-plane), so a binary for the wrong platform, a
// truncated one or the wrong program is never installed. It returns the
// version line.
func Probe(ctx context.Context, path, cmd string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var out bytes.Buffer
	c := exec.CommandContext(ctx, path, "version")
	c.Stdout, c.Stderr = &out, &out
	if err := c.Run(); err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(out.String(), "\n")
	if !strings.HasPrefix(line, cmd+" ") {
		return "", fmt.Errorf("it is not %s", cmd)
	}
	return line, nil
}
