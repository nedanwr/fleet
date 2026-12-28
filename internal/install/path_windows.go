package install

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const machineEnv = `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`

var procSendMessageTimeout = windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW")

// AddToPath appends dir to the machine's PATH, and to this process's, which
// elevated commands inherit. It reports whether the machine's changed. SYSTEM
// searches that PATH too, so only administrators may be able to write to dir.
func AddToPath(dir string) (bool, error) {
	if p := os.Getenv("PATH"); !slices.ContainsFunc(filepath.SplitList(p), isDir(dir)) {
		os.Setenv("PATH", p+";"+dir)
	}
	return editPath(registry.LOCAL_MACHINE, machineEnv, dir, true)
}

// RemoveFromPath undoes AddToPath.
func RemoveFromPath(dir string) error {
	removed, err := editPath(registry.LOCAL_MACHINE, machineEnv, dir, false)
	if removed {
		AnnouncePath()
	}
	return err
}

// AnnouncePath tells Explorer about a changed PATH, so new terminals get it.
// It can wait a second per open window: too slow for a service's start.
func AnnouncePath() {
	// HWND_BROADCAST, WM_SETTINGCHANGE, SMTO_ABORTIFHUNG
	procSendMessageTimeout.Call(0xffff, 0x1a, 0, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("Environment"))), 2, 1000, 0) //nolint:errcheck
}

func isDir(dir string) func(string) bool {
	return func(entry string) bool {
		return strings.EqualFold(strings.TrimRight(strings.Trim(entry, `"`), `\`), dir)
	}
}

func editPath(root registry.Key, key, dir string, add bool) (bool, error) {
	k, err := registry.OpenKey(root, key, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return false, err
	}
	defer k.Close()
	old, typ, err := k.GetStringValue("Path")
	if err != nil {
		return false, err
	}
	entries := strings.Split(old, ";")
	if slices.ContainsFunc(entries, isDir(dir)) == add {
		return false, nil
	}
	path := strings.TrimSuffix(old, ";") + ";" + dir
	if !add {
		path = strings.Join(slices.DeleteFunc(entries, isDir(dir)), ";")
	}
	set := k.SetStringValue
	if typ == registry.EXPAND_SZ {
		set = k.SetExpandStringValue
	}
	if err := set("Path", path); err != nil {
		return false, err
	}
	return true, nil
}
