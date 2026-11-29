package plane

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// outputQuery selects part of a stored output for fleet_output.
type outputQuery struct {
	Handle     string `json:"handle"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	Offset     *int64 `json:"offset"`
	Length     int64  `json:"length"`
	Grep       string `json:"grep"`
	Context    int    `json:"context"`
	MaxMatches int    `json:"max_matches"`
}

func splitLines(data []byte) [][]byte {
	lines := bytes.SplitAfter(data, []byte("\n"))
	if n := len(lines); n > 0 && len(lines[n-1]) == 0 {
		lines = lines[:n-1]
	}
	return lines
}

// apply renders the selection, at most limit bytes of it.
func (q outputQuery) apply(data []byte, limit int) (string, error) {
	var w strings.Builder
	switch {
	case q.Grep != "":
		re, err := regexp.Compile(q.Grep)
		if err != nil {
			return "", fmt.Errorf("bad grep pattern: %v", err)
		}
		return grep(splitLines(data), re, min(max0(q.Context), 10), q.MaxMatches, limit), nil

	case q.Offset != nil:
		off := *q.Offset
		if off < 0 || off > int64(len(data)) {
			return "", fmt.Errorf("offset %d is outside the output (%s bytes)", off, num(len(data)))
		}
		n := q.Length
		if n <= 0 || n > int64(limit) {
			n = int64(limit)
		}
		end := min(off+n, int64(len(data)))
		fmt.Fprintf(&w, "[bytes %d-%d of %s]\n", off, end, num(len(data)))
		w.Write(data[off:end])
		if end < int64(len(data)) {
			fmt.Fprintf(&w, "\n[more: offset=%d]\n", end)
		}
		return w.String(), nil
	}

	lines := splitLines(data)
	total := len(lines)
	if total == 0 {
		return "[empty output]\n", nil
	}
	start := q.StartLine
	switch {
	case start < 0:
		start = max0(total+start) + 1
	case start == 0:
		start = 1
	}
	if start > total {
		return "", fmt.Errorf("start_line %d is past the end (%d lines)", start, total)
	}
	end := q.EndLine
	if end <= 0 || end > total {
		end = total
	}
	if end < start {
		return "", errors.New("end_line is before start_line")
	}
	var body strings.Builder
	shown := start - 1
	for i := start - 1; i < end; i++ {
		if body.Len()+len(lines[i]) > limit && i > start-1 {
			break
		}
		body.Write(lines[i])
		shown = i + 1
	}
	fmt.Fprintf(&w, "[lines %d-%d of %d]\n", start, shown, total)
	w.WriteString(body.String())
	if !strings.HasSuffix(body.String(), "\n") {
		w.WriteByte('\n')
	}
	if shown < end {
		fmt.Fprintf(&w, "[more: start_line=%d]\n", shown+1)
	}
	return w.String(), nil
}

func max0(n int) int { return max(n, 0) }

func grep(lines [][]byte, re *regexp.Regexp, ctxLines, maxMatches, limit int) string {
	if maxMatches <= 0 {
		maxMatches = 100
	}
	var (
		body    strings.Builder
		matches int
		last    = -1 // last line index written
		capped  bool
		total   int
	)
	text := func(i int) []byte { return bytes.TrimRight(lines[i], "\r\n") }
	for i := range lines {
		if !re.Match(text(i)) {
			continue
		}
		total++
		if matches >= maxMatches || capped {
			continue
		}
		lo, hi := max0(i-ctxLines), min(len(lines)-1, i+ctxLines)
		if last >= 0 && lo > last+1 && ctxLines > 0 {
			body.WriteString("--\n")
		}
		for j := max(lo, last+1); j <= hi; j++ {
			sep := "-"
			if re.Match(text(j)) {
				sep = ":"
			}
			line := string(text(j))
			if body.Len()+len(line) > limit {
				capped = true
				break
			}
			fmt.Fprintf(&body, "%d%s %s\n", j+1, sep, line)
			last = j
		}
		matches++
	}
	if total == 0 {
		return fmt.Sprintf("[no lines match %q in %d lines]\n", re.String(), len(lines))
	}
	head := fmt.Sprintf("[%d matching lines of %d", total, len(lines))
	if total > matches || capped {
		head += fmt.Sprintf("; showing the first %d", matches)
	}
	return head + "]\n" + body.String()
}
