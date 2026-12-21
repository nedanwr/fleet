package plane

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base32"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/tools"
)

// Output trimming defaults: streams over DefaultOutputLimit bytes come back
// as head and tail plus a handle, and the full text stays on the plane for
// DefaultOutputRetention.
const (
	DefaultOutputLimit     = 8 << 10
	DefaultOutputRetention = 24 * time.Hour
)

var handleEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

func newHandle() string {
	b := make([]byte, 7)
	rand.Read(b) //nolint:errcheck // never fails
	return "o-" + strings.ToLower(handleEncoding.EncodeToString(b))
}

// storeOutput keeps data for later fleet_output calls and returns its handle.
func (p *Plane) storeOutput(ctx context.Context, nodeID string, data []byte) (string, error) {
	now := p.now()
	p.mu.Lock()
	prune := now.Sub(p.lastPrune) > 10*time.Minute
	if prune {
		p.lastPrune = now
	}
	p.mu.Unlock()
	if prune {
		if n, err := p.store.PruneOutputs(ctx, now); err != nil {
			p.log.Warn("pruning stored output", "err", err)
		} else if n > 0 {
			p.log.Debug("pruned stored output", "count", n)
		}
	}
	h := newHandle()
	if err := p.store.PutOutput(ctx, h, nodeID, data, now, now.Add(p.retention)); err != nil {
		return "", err
	}
	return h, nil
}

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

// clean strips terminal escapes, which cost tokens and carry nothing for an
// agent.
func clean(b []byte) []byte {
	if bytes.IndexByte(b, 0x1b) < 0 {
		return b
	}
	return ansiRE.ReplaceAll(b, nil)
}

// cutHead returns at most n bytes from the start of b, ending at a line
// break when one is reasonably close.
func cutHead(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	h := b[:n]
	if i := bytes.LastIndexByte(h, '\n'); i >= n/2 {
		return h[:i+1]
	}
	i := len(h) - 1
	for i > 0 && !utf8.RuneStart(h[i]) {
		i--
	}
	if !utf8.FullRune(h[i:]) {
		h = h[:i]
	}
	return h
}

// cutTail returns at most n bytes from the end of b, starting after a line
// break when one is reasonably close.
func cutTail(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	t := b[len(b)-n:]
	if i := bytes.IndexByte(t, '\n'); i >= 0 && i < n/2 {
		return t[i+1:]
	}
	for len(t) > 0 && !utf8.RuneStart(t[0]) {
		t = t[1:]
	}
	return t
}

// renderStreamLimit formats one output stream for an agent. Over limit, the
// full stream is stored (if keep) and only its head and tail are shown. cut
// says where data may stop partway through a secret value, and gap where
// the node dropped its middle (StepResult.StdoutGap).
func (p *Plane) renderStreamLimit(ctx context.Context, w *strings.Builder, nodeID, label string, data []byte, keep bool, limit, cut int, gap []int) {
	// Redact before trimming, so no value is cut in half, and before storing.
	// Pieces around a gap are scrubbed alone, then again joined, in case the
	// gap split a value too finely for either.
	if len(gap) == 2 && 0 <= gap[0] && gap[0] <= gap[1] && gap[1] <= len(data) {
		data = slices.Concat(p.scrubCut(ctx, clean(data[:gap[0]]), cut&cutStart|cutEnd),
			p.scrubCut(ctx, data[gap[0]:gap[1]], cutStart|cutEnd), p.scrubCut(ctx, clean(data[gap[1]:]), cut&cutEnd|cutStart))
	}
	data = p.scrubCut(ctx, clean(data), cut)
	if len(data) == 0 {
		return
	}
	if len(data) <= limit {
		writeBlock(w, label, data)
		return
	}
	headN := limit / 4
	head, tail := cutHead(data, headN), cutTail(data, limit-headN)
	omitted := len(data) - len(head) - len(tail)
	name := label
	if name == "" {
		name = "stdout"
	}
	note := fmt.Sprintf("%s: %s bytes, showing the first %s and last %s", name, num(len(data)), num(len(head)), num(len(tail)))
	if keep {
		if h, err := p.storeOutput(ctx, nodeID, data); err != nil {
			p.log.Error("storing output", "err", err)
			note += " (the full output could not be stored)"
		} else {
			note += fmt.Sprintf(`; full output: fleet_output handle=%q`, h)
		}
	}
	fmt.Fprintf(w, "[%s]\n", note)
	w.Write(head)
	if !bytes.HasSuffix(head, []byte("\n")) {
		w.WriteByte('\n')
	}
	fmt.Fprintf(w, "… %s bytes omitted …\n", num(omitted))
	w.Write(tail)
	if !bytes.HasSuffix(tail, []byte("\n")) {
		w.WriteByte('\n')
	}
}

func writeBlock(w *strings.Builder, label string, data []byte) {
	if label != "" {
		fmt.Fprintf(w, "[%s]\n", label)
	}
	w.Write(data)
	if !bytes.HasSuffix(data, []byte("\n")) {
		w.WriteByte('\n')
	}
}

// streams collects a call's stream frames by channel.
type streams map[proto.Channel]*bytes.Buffer

func (s streams) add(ch proto.Channel, data []byte) {
	b := s[ch]
	if b == nil {
		b = &bytes.Buffer{}
		s[ch] = b
	}
	b.Write(data)
}

func (s streams) get(ch proto.Channel) []byte {
	if b := s[ch]; b != nil {
		return b.Bytes()
	}
	return nil
}

// renderExec formats a command result: a status line per step, then its
// output. Running jobs show only recent output and store nothing.
func (p *Plane) renderExec(ctx context.Context, w *strings.Builder, nodeID string, res *tools.ExecResult, out streams) {
	keep := res.State != tools.JobRunning && res.Tail == 0
	cut := execCut(res)
	switch {
	case res.Job != "" && res.State == tools.JobRunning && res.Tail == 0:
		fmt.Fprintf(w, "job %s: started in the background. Check it with fleet_job (action \"wait\", id %q).\n", res.Job, res.Job)
	case res.Job != "" && res.State == tools.JobRunning:
		fmt.Fprintf(w, "job %s: still running after %s. Check it with fleet_job (action \"wait\", id %q); it keeps running meanwhile.\n",
			res.Job, ms(res.DurationMS), res.Job)
	case res.Job != "":
		fmt.Fprintf(w, "job %s: %s after %s\n", res.Job, stateText(res.State), ms(res.DurationMS))
	case res.State == tools.JobTimedOut || res.State == tools.JobCancelled:
		fmt.Fprintf(w, "%s after %s\n", stateText(res.State), ms(res.DurationMS))
	}
	for i, s := range res.Steps {
		fmt.Fprintf(w, "$ %s\n", p.commandLine(ctx, s.Command))
		fmt.Fprintf(w, "→ %s\n", stepStatus(s))
		label := func(name string) string {
			if res.Tail > 0 {
				return fmt.Sprintf("last %d lines of %s", res.Tail, name)
			}
			if name == "stdout" {
				return ""
			}
			return name
		}
		stdout := out.get(proto.StepChannel(proto.ChannelStdout, i))
		stderr := out.get(proto.StepChannel(proto.ChannelStderr, i))
		p.renderStreamLimit(ctx, w, nodeID, label("stdout"), stdout, keep, p.limit, cut, s.StdoutGap)
		p.renderStreamLimit(ctx, w, nodeID, label("stderr"), stderr, keep, p.limit, cut, s.StderrGap)
		if i < len(res.Steps)-1 {
			w.WriteByte('\n')
		}
	}
}

func stateText(s string) string {
	switch s {
	case tools.JobDone:
		return "finished"
	case tools.JobTimedOut:
		return "timed out (killed)"
	case tools.JobCancelled:
		return "cancelled (killed)"
	}
	return s
}

func stepStatus(s tools.StepResult) string {
	var parts []string
	switch {
	case s.Skipped:
		parts = append(parts, "skipped (an earlier step failed)")
	case s.Running && s.DurationMS == 0:
		parts = append(parts, "queued")
	case s.Running:
		parts = append(parts, "running for "+ms(s.DurationMS))
	case s.Error != "":
		parts = append(parts, "did not run: "+s.Error)
	case s.TimedOut:
		st := "timed out after " + ms(s.DurationMS)
		if !s.Elevated {
			// The supervisor kills an elevated command; that isn't confirmed here.
			st += " (killed)"
		}
		parts = append(parts, st)
	default:
		parts = append(parts, fmt.Sprintf("exit %d", s.ExitCode), ms(s.DurationMS))
	}
	if s.Elevated {
		parts = append(parts, "elevated")
	}
	return strings.Join(parts, " · ")
}

// execCut says where a command's output may stop partway through a value.
func execCut(res *tools.ExecResult) int {
	cut := 0
	if res.Tail > 0 {
		cut |= cutStart
	}
	if res.State != tools.JobDone { // running, killed, or timed out
		cut |= cutEnd
	}
	return cut
}

// commandLine shortens a command for a status line, redacting it first so
// no value is cut in half.
func (p *Plane) commandLine(ctx context.Context, c string) string {
	c = strings.TrimSpace(p.scrubString(ctx, c))
	first, rest, multi := strings.Cut(c, "\n")
	if len(first) > 300 {
		first = first[:300] + "…"
	}
	if multi {
		first += fmt.Sprintf(" …(+%d lines)", strings.Count(rest, "\n")+1)
	}
	return first
}

func ms(v int64) string {
	d := time.Duration(v) * time.Millisecond
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", v)
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	default:
		return d.Round(time.Second).String()
	}
}

// num formats n with thousands separators.
func num[T int | int64](n T) string {
	s := fmt.Sprint(n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	pre := len(s) % 3
	if pre > 0 {
		b.WriteString(s[:pre])
	}
	for i := pre; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}
