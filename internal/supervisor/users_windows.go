package supervisor

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os/user"
	"slices"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	netapi32                    = windows.NewLazySystemDLL("netapi32.dll")
	procNetUserAdd              = netapi32.NewProc("NetUserAdd")
	procNetUserDel              = netapi32.NewProc("NetUserDel")
	procNetUserSetInfo          = netapi32.NewProc("NetUserSetInfo")
	procNetUserGetLocalGroups   = netapi32.NewProc("NetUserGetLocalGroups")
	procNetLocalGroupAddMembers = netapi32.NewProc("NetLocalGroupAddMembers")
	procNetLocalGroupDelMembers = netapi32.NewProc("NetLocalGroupDelMembers")

	advapi32                  = windows.NewLazySystemDLL("advapi32.dll")
	procLogonUserW            = advapi32.NewProc("LogonUserW")
	procLsaOpenPolicy         = advapi32.NewProc("LsaOpenPolicy")
	procLsaAddAccountRights   = advapi32.NewProc("LsaAddAccountRights")
	procLsaClose              = advapi32.NewProc("LsaClose")
	procLsaNtStatusToWinError = advapi32.NewProc("LsaNtStatusToWinError")

	userenv               = windows.NewLazySystemDLL("userenv.dll")
	procLoadUserProfileW  = userenv.NewProc("LoadUserProfileW")
	procUnloadUserProfile = userenv.NewProc("UnloadUserProfile")
)

const (
	userPrivUser         = 1
	ufScript             = 0x0001
	ufPasswdCantChange   = 0x0040
	ufDontExpirePasswd   = 0x10000
	nerrUserExists       = 2224
	nerrUserNotFound     = 2221
	errMemberNotInAlias  = 1377
	errMemberInAlias     = 1378
	maxPreferredLength   = 0xFFFFFFFF
	logon32LogonBatch    = 4
	logon32ProviderDflt  = 0
	policyCreateAccount  = 0x00000010
	policyLookupNames    = 0x00000800
	piNoUI               = 0x00000001
	builtinUsersSID      = "S-1-5-32-545"
	specialAccountsKey   = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon\SpecialAccounts\UserList`
	workerAccountComment = "Fleet worker"
)

type userInfo1 struct {
	Name        *uint16
	Password    *uint16
	PasswordAge uint32
	Priv        uint32
	HomeDir     *uint16
	Comment     *uint16
	Flags       uint32
	ScriptPath  *uint16
}

type userInfo1003 struct{ Password *uint16 }

type localGroupUsersInfo0 struct{ Name *uint16 }

type localGroupMembersInfo3 struct{ DomainAndName *uint16 }

type lsaUnicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        *uint16
}

type lsaObjectAttributes struct {
	Length                   uint32
	RootDirectory            windows.Handle
	ObjectName               *lsaUnicodeString
	Attributes               uint32
	SecurityDescriptor       uintptr
	SecurityQualityOfService uintptr
}

type profileInfo struct {
	Size        uint32
	Flags       uint32
	UserName    *uint16
	ProfilePath *uint16
	DefaultPath *uint16
	ServerName  *uint16
	PolicyPath  *uint16
	Profile     windows.Handle
}

func netErr(op string, r uintptr) error {
	if r == 0 {
		return nil
	}
	return fmt.Errorf("%s: %w", op, syscall.Errno(r))
}

func utf16(s string) *uint16 {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil {
		panic(err) // names are validated before they get here
	}
	return p
}

func defaultHome(string) string { return "" } // Windows creates the profile at first logon

func existingUserSupported() error {
	return errors.New("on Windows the worker can run as the managed fleet user or SYSTEM; " +
		"an existing account would need its password, which Fleet does not store")
}

func checkNotPrivileged(id *identity) error {
	if id.UID == "S-1-5-18" {
		return errors.New("that account is SYSTEM; choose it explicitly with --allow-root")
	}
	return nil
}

func ensureHome(*identity) error { return nil }

// randomPassword returns a throwaway password that meets the default
// complexity policy. The managed user's password is reset before every
// logon and never stored.
func randomPassword() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b) + "aA1!"
}

// createUser adds a local account with a random password, lets it log on as
// a batch job (how the supervisor starts the worker), denies it every
// interactive and network logon, and hides it from the sign-in screen.
func createUser(name, _ string) (bool, error) {
	if err := ValidUserName(name); err != nil {
		return false, err
	}
	created := false
	if _, err := user.Lookup(name); err != nil {
		ui := userInfo1{
			Name:     utf16(name),
			Password: utf16(randomPassword()),
			Priv:     userPrivUser,
			Comment:  utf16(workerAccountComment),
			Flags:    ufScript | ufPasswdCantChange | ufDontExpirePasswd,
		}
		r, _, _ := procNetUserAdd.Call(0, 1, uintptr(unsafe.Pointer(&ui)), 0)
		if r != 0 && r != nerrUserExists {
			return false, netErr("NetUserAdd", r)
		}
		created = r == 0
	}
	// Re-applied every time so a half-finished earlier run is completed.
	if err := addAccountRights(name,
		"SeBatchLogonRight",
		"SeDenyInteractiveLogonRight",
		"SeDenyRemoteInteractiveLogonRight",
		"SeDenyNetworkLogonRight",
	); err != nil {
		return created, err
	}
	if k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, specialAccountsKey, registry.SET_VALUE); err == nil {
		k.SetDWordValue(name, 0) //nolint:errcheck // cosmetic
		k.Close()
	}
	return created, nil
}

func addAccountRights(name string, rights ...string) error {
	sid, _, _, err := windows.LookupSID("", name)
	if err != nil {
		return fmt.Errorf("looking up %s: %w", name, err)
	}
	var oa lsaObjectAttributes
	oa.Length = uint32(unsafe.Sizeof(oa))
	var policy windows.Handle
	st, _, _ := procLsaOpenPolicy.Call(0, uintptr(unsafe.Pointer(&oa)), policyCreateAccount|policyLookupNames, uintptr(unsafe.Pointer(&policy)))
	if st != 0 {
		return lsaErr("LsaOpenPolicy", st)
	}
	defer procLsaClose.Call(uintptr(policy)) //nolint:errcheck
	list := make([]lsaUnicodeString, len(rights))
	for i, r := range rights {
		u := windows.StringToUTF16(r)
		list[i] = lsaUnicodeString{Length: uint16(2 * (len(u) - 1)), MaximumLength: uint16(2 * len(u)), Buffer: &u[0]}
	}
	st, _, _ = procLsaAddAccountRights.Call(uintptr(policy), uintptr(unsafe.Pointer(sid)), uintptr(unsafe.Pointer(&list[0])), uintptr(len(list)))
	if st != 0 {
		return lsaErr("LsaAddAccountRights", st)
	}
	return nil
}

func lsaErr(op string, status uintptr) error {
	code, _, _ := procLsaNtStatusToWinError.Call(status)
	return fmt.Errorf("%s: %w", op, syscall.Errno(code))
}

func deleteUser(name string, removeHome bool) error {
	if removeHome {
		return errors.New("removing the profile is not supported on Windows; delete it in System Properties")
	}
	r, _, _ := procNetUserDel.Call(0, uintptr(unsafe.Pointer(utf16(name))))
	if r == nerrUserNotFound {
		return fmt.Errorf("user %q does not exist", name)
	}
	if err := netErr("NetUserDel", r); err != nil {
		return err
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, specialAccountsKey, registry.SET_VALUE); err == nil {
		k.DeleteValue(name) //nolint:errcheck
		k.Close()
	}
	return nil
}

func localGroups(name string) ([]string, error) {
	var (
		buf          *byte
		read, totals uint32
	)
	r, _, _ := procNetUserGetLocalGroups.Call(0, uintptr(unsafe.Pointer(utf16(name))), 0, 0,
		uintptr(unsafe.Pointer(&buf)), maxPreferredLength, uintptr(unsafe.Pointer(&read)), uintptr(unsafe.Pointer(&totals)))
	if err := netErr("NetUserGetLocalGroups", r); err != nil {
		return nil, err
	}
	defer windows.NetApiBufferFree(buf)
	entries := unsafe.Slice((*localGroupUsersInfo0)(unsafe.Pointer(buf)), read)
	groups := make([]string, 0, read)
	for _, e := range entries {
		groups = append(groups, windows.UTF16PtrToString(e.Name))
	}
	return groups, nil
}

func isBuiltinUsers(group string) bool {
	sid, _, _, err := windows.LookupSID("", group)
	return err == nil && sid.String() == builtinUsersSID
}

// setGroups makes name's local groups exactly groups, leaving the built-in
// Users group (which every account belongs to) alone.
func setGroups(name string, groups []string) error {
	current, err := localGroups(name)
	if err != nil {
		return err
	}
	member := localGroupMembersInfo3{DomainAndName: utf16(name)}
	for _, g := range groups {
		if slices.ContainsFunc(current, func(c string) bool { return strings.EqualFold(c, g) }) {
			continue
		}
		r, _, _ := procNetLocalGroupAddMembers.Call(0, uintptr(unsafe.Pointer(utf16(g))), 3, uintptr(unsafe.Pointer(&member)), 1)
		if r != errMemberInAlias {
			if err := netErr("adding to "+g, r); err != nil {
				return err
			}
		}
	}
	for _, c := range current {
		if slices.ContainsFunc(groups, func(g string) bool { return strings.EqualFold(c, g) }) || isBuiltinUsers(c) {
			continue
		}
		r, _, _ := procNetLocalGroupDelMembers.Call(0, uintptr(unsafe.Pointer(utf16(c))), 3, uintptr(unsafe.Pointer(&member)), 1)
		if r != errMemberNotInAlias {
			if err := netErr("removing from "+c, r); err != nil {
				return err
			}
		}
	}
	return nil
}

// logonWorker gets a primary token for the managed user without any stored
// secret: it sets a fresh random password, logs on as a batch job with it and
// forgets it. It also loads the user's profile so the worker has a home
// directory and registry hive. Call release when the worker has exited.
func logonWorker(name string) (tok windows.Token, release func(), err error) {
	pw := randomPassword()
	info := userInfo1003{Password: utf16(pw)}
	r, _, _ := procNetUserSetInfo.Call(0, uintptr(unsafe.Pointer(utf16(name))), 1003, uintptr(unsafe.Pointer(&info)), 0)
	if err := netErr("NetUserSetInfo", r); err != nil {
		return 0, nil, err
	}
	ok, _, e := procLogonUserW.Call(uintptr(unsafe.Pointer(utf16(name))), uintptr(unsafe.Pointer(utf16("."))),
		uintptr(unsafe.Pointer(utf16(pw))), logon32LogonBatch, logon32ProviderDflt, uintptr(unsafe.Pointer(&tok)))
	if ok == 0 {
		return 0, nil, fmt.Errorf("LogonUser %s: %w", name, e)
	}
	pi := profileInfo{Flags: piNoUI, UserName: utf16(name)}
	pi.Size = uint32(unsafe.Sizeof(pi))
	ok, _, e = procLoadUserProfileW.Call(uintptr(tok), uintptr(unsafe.Pointer(&pi)))
	if ok == 0 {
		tok.Close()
		return 0, nil, fmt.Errorf("LoadUserProfile %s: %w", name, e)
	}
	return tok, func() {
		procUnloadUserProfile.Call(uintptr(tok), uintptr(pi.Profile)) //nolint:errcheck
		tok.Close()
	}, nil
}
