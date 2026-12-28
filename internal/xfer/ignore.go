// Package xfer moves file trees between the plane and nodes: gitignore-aware
// scanning with cached content hashes for fleet_sync, and a gzip-compressed
// tar stream with a JSON header that both sides pack and safely unpack.
package xfer

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// IgnoreFile is the per-directory ignore file Scan honours.
const IgnoreFile = ".gitignore"

// Marker is the file fleet_sync keeps at the root of a destination it
// created. Only a marked (or empty) destination has files deleted from it.
// Only a node writes one: a file of that name, at any depth, is never sent.
const Marker = ".fleet-sync"

// Parts is the directory beside the marker where a node keeps files whose
// transfer was cut off. As with the marker, that name is never sent.
const Parts = ".fleet-parts"

// IsMarker reports whether name, or any part of it as a slash-separated
// path, is the marker or Parts: in any letter case and, as Windows drops
// trailing dots and spaces, with them there.
func IsMarker(name string) bool {
	return slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool {
		if runtime.GOOS == "windows" {
			part = strings.TrimRight(part, ". ")
		}
		return strings.EqualFold(part, Marker) || strings.EqualFold(part, Parts)
	})
}

// pattern is one compiled gitignore line.
type pattern struct {
	base    string // directory of the ignore file, slash-separated; "" for the root
	re      *regexp.Regexp
	negate  bool
	dirOnly bool
}

// Matcher decides whether a path is ignored, following gitignore rules: the
// last matching pattern wins, patterns from deeper ignore files come later,
// and extra patterns (from the request) come last of all.
type Matcher struct {
	pats  []pattern
	extra []pattern
}

// NewMatcher returns a matcher with extra patterns relative to the root,
// which override every ignore file.
func NewMatcher(extra []string) (*Matcher, error) {
	m := &Matcher{}
	for _, line := range extra {
		p, ok, err := compile("", line)
		if err != nil {
			return nil, err
		}
		if ok {
			m.extra = append(m.extra, p)
		}
	}
	return m, nil
}

// With returns a matcher that also holds the rules in text, read from the
// ignore file in directory base. m is not changed. Invalid lines are
// skipped, as git does.
func (m *Matcher) With(base string, text []byte) *Matcher {
	var add []pattern
	sc := bufio.NewScanner(bytes.NewReader(text))
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	for sc.Scan() {
		if p, ok, err := compile(base, sc.Text()); err == nil && ok {
			add = append(add, p)
		}
	}
	if len(add) == 0 {
		return m
	}
	return &Matcher{pats: append(slices.Clip(m.pats), add...), extra: m.extra}
}

// Match reports whether rel (slash-separated, relative to the root) is
// ignored by its own name. It does not look at parent directories; see
// Ignored.
func (m *Matcher) Match(rel string, isDir bool) bool {
	ignored := false
	for _, set := range [][]pattern{m.pats, m.extra} {
		for _, p := range set {
			sub := rel
			if p.base != "" {
				var ok bool
				if sub, ok = strings.CutPrefix(rel, p.base+"/"); !ok {
					continue
				}
			}
			if p.dirOnly && !isDir {
				continue
			}
			if p.re.MatchString(sub) {
				ignored = !p.negate
			}
		}
	}
	return ignored
}

// Ignored reports whether rel, a file, is ignored by its own name or by
// any parent directory's.
func (m *Matcher) Ignored(rel string) bool {
	for i := 0; i < len(rel); i++ {
		if rel[i] == '/' && m.Match(rel[:i], true) {
			return true
		}
	}
	return m.Match(rel, false)
}

// compile turns one gitignore line into a pattern. ok is false for blank
// lines and comments.
func compile(base, line string) (pattern, bool, error) {
	line = strings.TrimSuffix(line, "\r")
	// Trailing spaces are dropped unless escaped.
	for strings.HasSuffix(line, " ") && !strings.HasSuffix(line, `\ `) {
		line = line[:len(line)-1]
	}
	if line == "" || strings.HasPrefix(line, "#") {
		return pattern{}, false, nil
	}
	p := pattern{base: base}
	switch {
	case strings.HasPrefix(line, "!"):
		p.negate, line = true, line[1:]
	case strings.HasPrefix(line, `\!`), strings.HasPrefix(line, `\#`):
		line = line[1:]
	}
	if strings.HasSuffix(line, "/") {
		p.dirOnly = true
		line = strings.TrimRight(line, "/")
	}
	if line == "" {
		return pattern{}, false, nil
	}
	// A slash anywhere but the end anchors the pattern to its directory;
	// otherwise it matches a name at any depth.
	if strings.Contains(line, "/") {
		line = strings.TrimPrefix(line, "/")
	} else {
		line = "**/" + line
	}
	var b strings.Builder
	b.WriteString("^")
	segs := strings.Split(line, "/")
	for i, s := range segs {
		last := i == len(segs)-1
		if s == "**" {
			if last {
				b.WriteString(".*")
			} else {
				b.WriteString("(?:[^/]*/)*")
			}
			continue
		}
		globSegment(&b, s)
		if !last {
			b.WriteString("/")
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return pattern{}, false, err
	}
	p.re = re
	return p, true, nil
}

// globSegment writes the regexp for one path segment of a glob.
func globSegment(b *strings.Builder, s string) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '*':
			b.WriteString("[^/]*")
		case '?':
			b.WriteString("[^/]")
		case '\\':
			if i+1 < len(s) {
				i++
				b.WriteString(regexp.QuoteMeta(s[i : i+1]))
			}
		case '[':
			j := i + 1
			if j < len(s) && (s[j] == '!' || s[j] == '^') {
				j++
			}
			if j < len(s) && s[j] == ']' { // a leading ] is literal
				j++
			}
			for j < len(s) && s[j] != ']' {
				j++
			}
			if j >= len(s) {
				b.WriteString(`\[`)
				continue
			}
			class := s[i+1 : j]
			i = j
			b.WriteByte('[')
			if strings.HasPrefix(class, "!") || strings.HasPrefix(class, "^") {
				b.WriteByte('^')
				class = class[1:]
			}
			for _, r := range class {
				if r == '\\' || r == '[' || r == ']' {
					b.WriteByte('\\')
				}
				b.WriteRune(r)
			}
			b.WriteByte(']')
		default: // raw bytes, so UTF-8 characters are written back whole
			b.WriteString(regexp.QuoteMeta(s[i : i+1]))
		}
	}
}

// RulesFunc returns the ignore rules for directory dir (slash-separated,
// relative to the root; "" is the root), or nil.
type RulesFunc func(dir string) []byte

// DiskRules reads rules from the tree at root: each directory's IgnoreFile,
// plus .git/info/exclude at the root (with lower precedence, as in git).
func DiskRules(root string) RulesFunc {
	return func(dir string) []byte {
		b, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(dir), IgnoreFile))
		if dir == "" {
			if ex, err := os.ReadFile(filepath.Join(root, ".git", "info", "exclude")); err == nil {
				b = append(append(ex, '\n'), b...)
			}
		}
		return b
	}
}

// MapRules serves rules collected by Scan, so a node applies the source's
// rules to its copy.
func MapRules(m map[string]string) RulesFunc {
	return func(dir string) []byte {
		if s, ok := m[dir]; ok {
			return []byte(s)
		}
		return nil
	}
}

// WalkFunc is called for every entry Walk does not ignore. rel is
// slash-separated and relative to the root. Directories are reported before
// their contents; returning fs.SkipDir for one skips it.
type WalkFunc func(rel string, d fs.DirEntry) error

// Walk walks root, skipping .git, the sync marker and everything m and the
// rules from rules ignore. Symlinks are reported, never followed.
// A directory it cannot read is an error, so that what it holds is never
// taken for gone; an ignored one is never opened.
func Walk(root string, m *Matcher, rules RulesFunc, fn WalkFunc) error {
	var walk func(dir string, m *Matcher) error
	walk = func(dir string, m *Matcher) error {
		if rules != nil {
			if text := rules(dir); len(text) > 0 {
				m = m.With(dir, text)
			}
		}
		des, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(dir)))
		if err != nil && dir != "" {
			return fmt.Errorf("%w; exclude /%s to leave it out", err, dir)
		} else if err != nil {
			return err
		}
		for _, d := range des {
			name := d.Name()
			if name == ".git" || IsMarker(name) {
				continue
			}
			rel := path.Join(dir, name)
			isDir := d.IsDir()
			if m.Match(rel, isDir) {
				continue
			}
			err := fn(rel, d)
			if errors.Is(err, fs.SkipDir) {
				continue
			} else if err != nil {
				return err
			}
			if isDir {
				if err := walk(rel, m); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk("", m)
}
