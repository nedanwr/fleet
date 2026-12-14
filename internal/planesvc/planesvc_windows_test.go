package planesvc

import (
	"encoding/xml"
	"io"
	"strings"
	"testing"
)

func TestParseQuery(t *testing.T) {
	for _, tc := range []struct {
		name, out, detail string
		running           bool
	}{
		{"english running", `"HOST","\Fleet\S-1-5-21-1\fleet-plane","N/A","Running","Background only","12/12/2026 9:00:00 AM","267009","HOST\a","C:\fleet\fleet-plane.exe serve"`, "running", true},
		{"german running", `"HOST","\Fleet\S-1-5-21-1\fleet-plane","Nicht zutreffend","Wird ausgeführt","Nur Hintergrund","12.12.2026 09:00:00","267009","HOST\a","C:\fleet\fleet-plane.exe serve"`, "wird ausgeführt", true},
		{"running, a timed start refused", `"HOST","\Fleet\S-1-5-21-1\fleet-plane","12/12/2026 9:05:00 AM","Running","Background only","12/12/2026 9:00:00 AM","-2147020576","HOST\a","C:\fleet\fleet-plane.exe serve"`, "running", true},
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

// The plane must come back after it exits, and run agent commands at normal
// priority (the task default is below normal).
func TestTaskXMLRestartsAtNormalPriority(t *testing.T) {
	var task struct {
		Interval string `xml:"Triggers>TimeTrigger>Repetition>Interval"`
		Priority string `xml:"Settings>Priority"`
	}
	d := xml.NewDecoder(strings.NewReader(TaskXML(Spec{Exe: `C:\fleet\fleet-plane.exe`, Args: []string{"serve"}, Log: `C:\a & b\plane.log`}, `HOST\a`)))
	d.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil } // the header says UTF-16
	if err := d.Decode(&task); err != nil {
		t.Fatal(err)
	}
	if task.Interval != "PT5M" || task.Priority != "4" {
		t.Errorf("got interval %q priority %q, want PT5M and 4", task.Interval, task.Priority)
	}
}

func TestTaskMissing(t *testing.T) {
	if !taskMissing(`\Fleet\S-1-5-21-0\no-such-task`) {
		t.Error("an unregistered task is not reported missing")
	}
	if taskMissing(`\Microsoft\Windows`) { // a folder every install has
		t.Error("a registered path is reported missing")
	}
}
