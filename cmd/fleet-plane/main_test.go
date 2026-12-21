package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/nedanwr/fleet/internal/plane"
)

// TestSecretCLI checks the requests 'fleet plane secret' sends: the name may
// come before or after the flags, rm has an alias, and exactly one trailing
// newline is dropped from a piped value.
func TestSecretCLI(t *testing.T) {
	state, err := os.MkdirTemp("", "fp") // short: unix socket paths are limited
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(state)
	l, err := net.Listen("unix", plane.SocketPath(state))
	if err != nil {
		t.Fatal(err)
	}
	var got string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + string(b)
	})}
	go srv.Serve(l) //nolint:errcheck
	defer srv.Close()

	for _, c := range []struct{ args, stdin, want string }{
		{"set API_KEY --node x --state $S", "v\n", `PUT /admin/secrets/API_KEY {"scope":["x"],"value":"v"}`},
		{"set --state $S --node x API_KEY", "v\r\n", `PUT /admin/secrets/API_KEY {"scope":["x"],"value":"v"}`},
		{"set API_KEY --state $S --node x", "v", `PUT /admin/secrets/API_KEY {"scope":["x"],"value":"v"}`},
		{"set API_KEY --tag db --all --state $S", "v\n\n", `PUT /admin/secrets/API_KEY {"scope":["tag:db","*"],"value":"v\n"}`},
		{"rm API_KEY --state $S", "", "DELETE /admin/secrets/API_KEY "},
		{"delete API_KEY --state $S", "", "DELETE /admin/secrets/API_KEY "},
	} {
		r, w, _ := os.Pipe()
		w.WriteString(c.stdin) //nolint:errcheck
		w.Close()
		stdin := os.Stdin
		os.Stdin, got = r, ""
		err := secret(strings.Fields(strings.ReplaceAll(c.args, "$S", state)))
		os.Stdin = stdin
		r.Close()
		if err != nil || got != c.want {
			t.Errorf("secret %s: %v, sent %q, want %q", c.args, err, got, c.want)
		}
	}
}

// TestMoveHTTPS checks that 'service install' moves --https out of the
// service's arguments (new, or kept from a beta.5 service) into the stored
// setting, leaves the setting alone without it, and that a restart drops
// the flag however it was written.
func TestMoveHTTPS(t *testing.T) {
	for _, stored := range []bool{false, true} {
		for _, c := range []struct{ args, https string }{ // https "": keep the stored setting
			{"serve --state S", ""},
			{"serve --state S --hostname=box --verbose=true", ""},
			{"serve --state S --https=true --verbose=true", "true"},
			{"serve --state S --hostname=box --https=true --verbose=true", "true"},
			{"serve --state S --verbose=true --https=true", "true"},
			{"serve --state S --https=false --verbose=true", "false"},
		} {
			state := t.TempDir()
			if err := plane.StoreHTTPS(state, stored); err != nil {
				t.Fatal(err)
			}
			rest, err := moveHTTPS(state, strings.Fields(c.args))
			_, statErr := os.Stat(plane.HTTPSPath(state))
			want := c.https == "true" || c.https == "" && stored
			if err != nil || (statErr == nil) != want || strings.Contains(strings.Join(rest, " "), "https") {
				t.Errorf("stored %v, %q: %v, https %v, args %q", stored, c.args, err, statErr == nil, rest)
			}
		}
	}
	got, _ := cutHTTPS(strings.Fields("serve -https --https=false -https=1 --hostname https --verbose"))
	if strings.Join(got, " ") != "serve --hostname https --verbose" {
		t.Errorf("restart args: %q", got)
	}
}
