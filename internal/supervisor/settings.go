package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nedanwr/fleet/internal/keys"
)

// Elevation is the node's elevate.exec setting.
type Elevation string

const (
	ElevationAlways  Elevation = "always"  // run elevated commands without asking
	ElevationApprove Elevation = "approve" // hold each one until an admin approves it
	ElevationOff     Elevation = "off"     // refuse them
)

// ParseElevation checks s.
func ParseElevation(s string) (Elevation, error) {
	switch e := Elevation(strings.ToLower(strings.TrimSpace(s))); e {
	case ElevationAlways, ElevationApprove, ElevationOff:
		return e, nil
	}
	return "", fmt.Errorf("elevation must be always, approve or off, not %q", s)
}

// Kinds of run identity, chosen at install.
const (
	KindFleet = "fleet" // a dedicated user the supervisor creates (default)
	KindUser  = "user"  // an existing user
	KindRoot  = "root"  // root or SYSTEM: no privilege separation at all
)

// ManagedUser is the name of the user created for KindFleet.
const ManagedUser = "fleet"

// RunAs is the identity the worker, and so all agent work, runs as.
type RunAs struct {
	Kind string `json:"kind"`
	User string `json:"user,omitempty"` // KindUser only
}

// ParseRunAs reads "fleet", "root" (or "system"), or an existing user's
// name. Root is refused unless allowRoot is set.
func ParseRunAs(s string, allowRoot bool) (RunAs, error) {
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "", ManagedUser:
		return RunAs{Kind: KindFleet}, nil
	case "root", "system", "localsystem", `nt authority\system`:
		if !allowRoot {
			return RunAs{}, errors.New("running agent work as root/SYSTEM removes all privilege separation; pass --allow-root to confirm")
		}
		return RunAs{Kind: KindRoot}, nil
	}
	if err := ValidUserName(s); err != nil {
		return RunAs{}, err
	}
	return RunAs{Kind: KindUser, User: s}, nil
}

// Name is the user name the identity runs as.
func (r RunAs) Name() string {
	switch r.Kind {
	case KindUser:
		return r.User
	case KindRoot:
		if runtime.GOOS == "windows" {
			return "SYSTEM"
		}
		return "root"
	default:
		return ManagedUser
	}
}

func (r RunAs) String() string { return r.Name() }

func (r RunAs) validate() error {
	switch r.Kind {
	case KindFleet, KindRoot:
		return nil
	case KindUser:
		return ValidUserName(r.User)
	}
	return fmt.Errorf("unknown run identity kind %q", r.Kind)
}

// Settings are the node's local privilege settings. They live in
// settings.json in the (root-only) state directory, so only an admin can
// change them.
type Settings struct {
	RunAs     RunAs     `json:"run_as"`
	Elevation Elevation `json:"elevation"`
	// ElevationLocked refuses changes to Elevation from the plane; only an
	// admin on the node can change it then.
	ElevationLocked bool `json:"elevation_locked,omitempty"`
}

// DefaultSettings: a dedicated fleet user, and elevation allowed, since Fleet
// leaves approval to the agent's own access modes.
func DefaultSettings() Settings {
	return Settings{RunAs: RunAs{Kind: KindFleet}, Elevation: ElevationAlways}
}

func settingsPath(dir string) string { return filepath.Join(dir, "settings.json") }

// LoadSettings reads the settings in dir, or the defaults if there are none.
func LoadSettings(dir string) (Settings, error) {
	s := DefaultSettings()
	b, err := os.ReadFile(settingsPath(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	} else if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("supervisor: %s: %w", settingsPath(dir), err)
	}
	if s.RunAs.Kind == "" {
		s.RunAs.Kind = KindFleet
	}
	if s.Elevation == "" {
		s.Elevation = ElevationAlways
	}
	if _, err := ParseElevation(string(s.Elevation)); err != nil {
		return s, fmt.Errorf("supervisor: %s: %w", settingsPath(dir), err)
	}
	if err := s.RunAs.validate(); err != nil {
		return s, fmt.Errorf("supervisor: %s: %w", settingsPath(dir), err)
	}
	return s, nil
}

// SaveSettings writes s to dir.
func SaveSettings(dir string, s Settings) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return keys.WriteFileAtomic(settingsPath(dir), append(b, '\n'), 0o600)
}
