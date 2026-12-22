package install

import (
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestEditPath(t *testing.T) {
	const key, dir = `Software\FleetPathTest`, `C:\Program Files\Fleet`
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.ALL_ACCESS)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.DeleteKey(registry.CURRENT_USER, key)
	defer k.Close()
	if _, err := editPath(registry.CURRENT_USER, key, dir, true); err == nil {
		t.Error("wrote a Path it could not read")
	}
	const old = `%SystemRoot%\system32;C:\Tools\`
	for _, c := range []struct {
		from, want string
		add        bool
	}{
		{old, old + ";" + dir, true},
		{old + ";", old + ";" + dir, true},
		{`c:\program files\fleet\;` + old, `c:\program files\fleet\;` + old, true},
		{`c:\program files\fleet\;` + old, old, false},
		{old, old, false},
		{old + `;"C:\Program Files\Fleet\"`, old + `;"C:\Program Files\Fleet\"`, true},
		{old + `;"C:\Program Files\Fleet\"`, old, false},
	} {
		k.SetExpandStringValue("Path", c.from)
		changed, err := editPath(registry.CURRENT_USER, key, dir, c.add)
		got, typ, _ := k.GetStringValue("Path")
		if err != nil || got != c.want || typ != registry.EXPAND_SZ || changed != (c.from != c.want) {
			t.Errorf("%q, add %v: got %q (type %d, changed %v, %v), want %q", c.from, c.add, got, typ, changed, err, c.want)
		}
	}
	k.SetStringValue("Path", `C:\Tools`)
	_, err = editPath(registry.CURRENT_USER, key, dir, true)
	if got, typ, _ := k.GetStringValue("Path"); err != nil || got != `C:\Tools;`+dir || typ != registry.SZ {
		t.Errorf("REG_SZ: got %q (type %d, %v)", got, typ, err)
	}
}
