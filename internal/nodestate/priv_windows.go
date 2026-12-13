package nodestate

import (
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Privileged reports whether this process runs as SYSTEM or an elevated
// administrator.
func Privileged() bool { return windows.GetCurrentProcessToken().IsElevated() }

// SystemDir is the supervisor's state directory.
func SystemDir() string {
	base := os.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	return filepath.Join(base, "fleet-node")
}

// secureDir creates the directory owned by Administrators with full control
// for SYSTEM and Administrators only, inherited by everything inside
// (ProgramData lets Users read new files). Any user can create folders in
// ProgramData, so an existing directory is trusted only if it is no link,
// is owned by SYSTEM, Administrators or this elevated process's user, and
// already has that DACL: then no one else can have written inside it.
func secureDir(dir string) error {
	sd, err := windows.SecurityDescriptorFromString("O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	if err := windows.CreateDirectory(p, &sa); err != windows.ERROR_ALREADY_EXISTS {
		return err // created secure, or failed
	}

	// Open the directory itself, not what a link points to.
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.WRITE_OWNER,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return err
	}
	cur, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := cur.Owner()
	if err != nil {
		return err
	}
	ctl, _, err := cur.Control()
	if err != nil {
		return err
	}
	dacl, _, _ := cur.DACL() // a missing or null DACL is not locked
	want, _, err := sd.DACL()
	if err != nil {
		return err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	mine := Privileged() && owner.Equals(user.User.Sid)
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
		!mine && !admin(owner) || ctl&windows.SE_DACL_PROTECTED == 0 || !locked(dacl, want) {
		return fmt.Errorf("node: %s is a link, has another owner or is open to other users; run the install again as the administrator who installed it to keep the pairing, or delete it and install again", dir)
	}
	if !mine || admin(owner) {
		return nil
	}
	// SYSTEM trusts only SYSTEM and Administrators as owners.
	ba, _, err := sd.Owner()
	if err != nil {
		return err
	}
	return windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, ba, nil, nil, nil)
}

func admin(sid *windows.SID) bool {
	return sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid)
}

// locked reports whether acl holds exactly the two entries of want, in either
// order.
func locked(acl, want *windows.ACL) bool {
	if acl == nil || acl.AceCount != 2 {
		return false
	}
	same := func(i, j uint32) bool {
		var a, b *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &a) != nil || windows.GetAce(want, j, &b) != nil {
			return false
		}
		return a.Header == b.Header && a.Mask == b.Mask &&
			(*windows.SID)(unsafe.Pointer(&a.SidStart)).Equals((*windows.SID)(unsafe.Pointer(&b.SidStart)))
	}
	return same(0, 0) && same(1, 1) || same(0, 1) && same(1, 0)
}
