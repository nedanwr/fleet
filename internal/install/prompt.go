package install

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// RunAsChoice is the answer to the run-identity question: a value for
// supervisor.ParseRunAs, and whether root was confirmed.
type RunAsChoice struct {
	RunAs     string
	AllowRoot bool
}

// AskRunAs asks the one install question: which identity agent work on this
// machine runs as. rootName is what the platform calls its superuser.
func AskRunAs(in io.Reader, out io.Writer, rootName string) (RunAsChoice, error) {
	r := bufio.NewReader(in)
	read := func() (string, error) {
		line, err := r.ReadString('\n')
		if err != nil && (line == "" || !errors.Is(err, io.EOF)) {
			if errors.Is(err, io.EOF) {
				return "", errors.New("no answer (end of input)")
			}
			return "", err
		}
		return strings.TrimSpace(line), nil
	}
	fmt.Fprintf(out, "\nWhich user should agent commands on this machine run as?\n"+
		"  1) a new 'fleet' user (recommended)\n"+
		"  2) an existing user\n"+
		"  3) %s: no privilege separation, strongly discouraged\n", rootName)
	for range 5 {
		fmt.Fprint(out, "Choose 1, 2 or 3 [1]: ")
		ans, err := read()
		if err != nil {
			return RunAsChoice{}, err
		}
		switch strings.ToLower(ans) {
		case "", "1", "fleet":
			return RunAsChoice{RunAs: "fleet"}, nil
		case "2":
			fmt.Fprint(out, "User name: ")
			name, err := read()
			if err != nil {
				return RunAsChoice{}, err
			}
			if name == "" {
				continue
			}
			return RunAsChoice{RunAs: name}, nil
		case "3", "root", "system":
			fmt.Fprintf(out, "Agent commands will be able to do anything on this machine. Type %q to confirm: ", rootName)
			confirm, err := read()
			if err != nil {
				return RunAsChoice{}, err
			}
			if strings.EqualFold(confirm, rootName) {
				return RunAsChoice{RunAs: "root", AllowRoot: true}, nil
			}
			fmt.Fprintln(out, "Not confirmed.")
		default:
			fmt.Fprintln(out, "Please answer 1, 2 or 3.")
		}
	}
	return RunAsChoice{}, errors.New("no valid answer")
}

// Terminal opens the controlling terminal for a question, even when stdin is
// a pipe (as in 'curl … | sh'). It fails when there is none, as under a
// non-interactive SSH session; callers then fall back to defaults.
func Terminal() (io.ReadCloser, io.WriteCloser, error) { return openTerminal() }
