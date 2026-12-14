package nodestate

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestSecureDirTrustsOnlyLockedFolders(t *testing.T) {
	if !Privileged() {
		t.Skip("needs an elevated administrator")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	s := State{Dir: filepath.Join(t.TempDir(), "state")}
	if err := s.Secure(); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveConfig(&Config{NodeID: "n1"}); err != nil {
		t.Fatal(err)
	}
	// As if an admin whose own SID is the default owner had installed it.
	for _, p := range []string{s.Dir, s.ConfigPath()} {
		if err := windows.SetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION,
			user.User.Sid, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Secure(); err != nil {
		t.Fatalf("re-securing an installed folder: %v", err)
	}
	sd, err := windows.GetNamedSecurityInfo(s.Dir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if o, _, _ := sd.Owner(); !o.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		t.Fatalf("owner is %s, want Administrators", o)
	}

	// A folder created before install, open to its creator, may hold planted
	// state.
	planted := filepath.Join(t.TempDir(), "planted")
	if err := os.Mkdir(planted, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (State{Dir: planted}).Secure(); err == nil {
		t.Fatal("trusted a folder other users could write to")
	}
}
