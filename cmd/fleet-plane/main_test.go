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
