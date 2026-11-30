package tools

import (
	"regexp"
	"testing"
)

// Wire method names: lowercase, dot-separated, under the fleet namespace.
var nameRE = regexp.MustCompile(`^fleet(\.[a-z][a-z_]*)+$`)

func TestCatalog(t *testing.T) {
	seen := map[string]bool{}
	for _, tool := range All {
		if !nameRE.MatchString(tool.Name) {
			t.Errorf("bad tool name %q", tool.Name)
		}
		if seen[tool.Name] {
			t.Errorf("duplicate tool %q", tool.Name)
		}
		seen[tool.Name] = true
		if tool.Summary == "" {
			t.Errorf("%s has no summary", tool.Name)
		}
		if got, ok := Lookup(tool.Name); !ok || got != tool {
			t.Errorf("Lookup(%q) failed", tool.Name)
		}
	}
	if _, ok := Lookup("fleet.nope"); ok {
		t.Error("Lookup found an unknown tool")
	}
}
