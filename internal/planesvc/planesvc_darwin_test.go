package planesvc

import "testing"

func TestParsePrint(t *testing.T) {
	out := "gui/501/io.github.nedanwr.fleet-plane = {\n\tstate = running\n\targuments = {\n\t\t--state\n\t}\n\tlast exit code = (never exited)\n\tevent sources = {\n\t\tstate = active\n\t}\n}"
	if running, detail := parsePrint(out); !running || detail != "running" {
		t.Errorf("running job: got %v %q", running, detail)
	}
	out = "\tstate = not running\n\tlast exit code = 1\n\t\tstate = active\n"
	if running, detail := parsePrint(out); running || detail != "not running, last exit code 1" {
		t.Errorf("stopped job: got %v %q", running, detail)
	}
}
