package planesvc

import "testing"

func TestParseQuery(t *testing.T) {
	for _, tc := range []struct {
		name, out, detail string
		running           bool
	}{
		{"english running", `"HOST","\Fleet\S-1-5-21-1\fleet-plane","N/A","Running","Background only","12/12/2026 9:00:00 AM","267009","HOST\a","C:\fleet\fleet-plane.exe serve"`, "running", true},
		{"german running", `"HOST","\Fleet\S-1-5-21-1\fleet-plane","Nicht zutreffend","Wird ausgeführt","Nur Hintergrund","12.12.2026 09:00:00","267009","HOST\a","C:\fleet\fleet-plane.exe serve"`, "wird ausgeführt", true},
		{"german stopped", `"HOST","\Fleet\S-1-5-21-1\fleet-plane","Nicht zutreffend","Bereit","Nur Hintergrund","12.12.2026 09:00:00","1","HOST\a","C:\fleet\fleet-plane.exe serve"`, "bereit", false},
		{"never run", `"HOST","\Fleet\S-1-5-21-1\fleet-plane","N/A","Ready","Background only","N/A","267011","HOST\a","C:\fleet\fleet-plane.exe serve"`, "ready", false},
		{"short row", `"HOST","\Fleet\S-1-5-21-1\fleet-plane","N/A"`, "", false},
	} {
		running, detail := parseQuery(tc.out)
		if running != tc.running || detail != tc.detail {
			t.Errorf("%s: got %v %q, want %v %q", tc.name, running, detail, tc.running, tc.detail)
		}
	}
}
