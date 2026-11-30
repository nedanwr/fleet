package nodestate

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// Privileged reports whether this process runs as SYSTEM or an elevated
// administrator.
func Privileged() bool { return windows.GetCurrentProcessToken().IsElevated() }

func systemDir() string {
	base := os.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	return filepath.Join(base, "fleet-node")
}

// secureDir replaces the directory's inherited ACL (ProgramData lets Users
// read new files) with full control for SYSTEM and Administrators only,
// propagated to everything inside.
func secureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil)
}
