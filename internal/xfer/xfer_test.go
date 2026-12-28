package xfer

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/nedanwr/fleet/internal/tools"
)

func TestMatcher(t *testing.T) {
	m, err := NewMatcher([]string{"*.secret"})
	if err != nil {
		t.Fatal(err)
	}
	m = m.With("", []byte(`
# comment
*.log
!keep.log
/build
node_modules/
docs/**/draft.md
a/**
\#hash
trailing
[Tt]emp?
报告.txt
?录.md
\测试
!保留.log
`)).With("sub", []byte("local.txt\n/anchored\n"))
	cases := []struct {
		rel   string
		dir   bool
		want  bool
		label string
	}{
		{"x.log", false, true, "glob at root"},
		{"deep/x.log", false, true, "glob at depth"},
		{"keep.log", false, false, "negation"},
		{"build", true, true, "anchored dir"},
		{"src/build", true, false, "anchored only at root"},
		{"node_modules", true, true, "dir-only pattern"},
		{"node_modules", false, false, "dir-only pattern skips files"},
		{"x/node_modules", true, true, "dir-only at depth"},
		{"docs/draft.md", false, true, "** matches zero dirs"},
		{"docs/a/b/draft.md", false, true, "** matches several dirs"},
		{"a/x/y", false, true, "trailing **"},
		{"a", true, false, "trailing ** excludes the dir itself"},
		{"#hash", false, true, "escaped #"},
		{"trailing", false, true, "trailing spaces trimmed"},
		{"Temp1", false, true, "character class"},
		{"temp12", false, false, "? is one character"},
		{"报告.txt", false, true, "non-ASCII literal"},
		{"目录.md", false, true, "? is one non-ASCII character"},
		{"测试", false, true, "escaped non-ASCII"},
		{"保留.log", false, false, "non-ASCII negation"},
		{"sub/local.txt", false, true, "nested rules"},
		{"local.txt", false, false, "nested rules stay in their dir"},
		{"sub/anchored", false, true, "anchored to the nested dir"},
		{"sub/deeper/anchored", false, false, "anchored not at depth"},
		{"k.secret", false, true, "extra patterns"},
	}
	for _, c := range cases {
		if got := m.Match(c.rel, c.dir); got != c.want {
			t.Errorf("%s: Match(%q, dir=%v) = %v, want %v", c.label, c.rel, c.dir, got, c.want)
		}
	}
	if !m.Ignored("build/out/x.o") || m.Ignored("src/main.go") {
		t.Error("Ignored should follow ignored parents")
	}
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScan(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitignore", "*.o\nout/\n")
	write(t, root, ".git/info/exclude", "local-only\n")
	write(t, root, ".git/HEAD", "ref")
	write(t, root, "main.go", "package main")
	write(t, root, "main.o", "obj")
	write(t, root, "out/bin", "bin")
	write(t, root, "local-only", "x")
	write(t, root, "pkg/.gitignore", "gen.go\n")
	write(t, root, "pkg/gen.go", "generated")
	write(t, root, "pkg/lib.go", "package pkg")
	write(t, root, "skip.tmp", "x")
	var cache HashCache
	man, err := Scan(root, []string{"*.tmp"}, &cache)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range man.Entries {
		got = append(got, e.Path)
		if e.Hash == "" {
			t.Errorf("%s has no hash", e.Path)
		}
	}
	want := []string{".gitignore", "main.go", "pkg/.gitignore", "pkg/lib.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("entries %v, want %v", got, want)
	}
	if !strings.Contains(man.Ignore[""], "local-only") || man.Ignore["pkg"] != "gen.go\n" {
		t.Fatalf("ignore rules %q", man.Ignore)
	}
	// The receiver applies the same rules from the manifest.
	m, _ := NewMatcher(man.Exclude)
	var seen []string
	Walk(root, m, MapRules(man.Ignore), func(rel string, d os.DirEntry) error {
		if !d.IsDir() {
			seen = append(seen, rel)
		}
		return nil
	})
	if !slices.Equal(seen, []string{".gitignore", "main.go", "pkg/.gitignore", "pkg/lib.go"}) {
		t.Fatalf("walk with manifest rules: %v", seen)
	}
}

func TestSafeRel(t *testing.T) {
	for _, bad := range []string{"", "/etc/passwd", "../x", "a/../../x", "..", ".", "a\x00b"} {
		if _, err := SafeRel(bad); err == nil {
			t.Errorf("SafeRel(%q) accepted", bad)
		}
	}
	if got, err := SafeRel("a/./b//c"); err != nil || got != "a/b/c" {
		t.Errorf("SafeRel cleaned to %q, %v", got, err)
	}
}

func TestPackExtract(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write(t, src, "a/b.txt", "hello")
	write(t, src, "run.sh", "#!/bin/sh\n")
	os.Chmod(filepath.Join(src, "run.sh"), 0o755)

	var buf bytes.Buffer
	pk, err := NewPacker(&buf, tools.SyncApplyHeader{Remove: []string{"gone"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"a/b.txt", "run.sh"} {
		if _, err := pk.Add(rel, filepath.Join(src, rel)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pk.Add("missing", filepath.Join(src, "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
	// A link is sent as one, unless a file with a hash turned into it. Nor
	// is a file sent in place of a planned link.
	if link := filepath.Join(src, "link"); os.Symlink("run.sh", link) == nil {
		_, err := pk.AddFrom("link", link, 0, tools.SyncEntry{Link: "run.sh"})
		if _, herr := pk.AddFrom("link", link, 0, tools.SyncEntry{Hash: "hash"}); err != nil || herr == nil {
			t.Fatalf("link: %v; in place of a file: %v", err, herr)
		}
	}
	if _, err := pk.AddFrom("run.sh", filepath.Join(src, "run.sh"), 0, tools.SyncEntry{Link: "a"}); err == nil {
		t.Fatal("a file sent in place of a link")
	}
	pk.Close()

	var hdr tools.SyncApplyHeader
	tr, err := Unpack(&buf, &hdr, 1<<20)
	if err != nil || len(hdr.Remove) != 1 {
		t.Fatalf("header %+v, %v", hdr, err)
	}
	var cache HashCache
	x := &Extractor{Root: dst, Cache: &cache}
	for {
		th, err := tr.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if _, err := x.Extract(th.Name, th, tr); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "a", "b.txt")); string(b) != "hello" {
		t.Fatalf("content %q", b)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(filepath.Join(dst, "run.sh")); fi.Mode().Perm() != 0o755 {
			t.Fatalf("mode %v", fi.Mode())
		}
	}
	if err := x.Remove("a/b.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "a")); !os.IsNotExist(err) {
		t.Fatal("empty parent directory not pruned")
	}

	// A directory download never writes a marker, which an older node may
	// send, nor a link that may lead outside: via escapes through r, alias
	// through a link that was there.
	os.Symlink(t.TempDir(), filepath.Join(dst, "existing"))
	pk, _ = NewPacker(&buf, tools.DownloadHeader{Dir: true})
	for _, rel := range []string{"sub/.fleet-sync", "sub/.FLEET-SYNC", "sub/.Fleet-Sync/cache.txt", "sub/run.sh"} {
		pk.Add(rel, filepath.Join(src, "run.sh"))
	}
	for _, l := range [][2]string{{"sub/up", "../run.sh"}, {"sub/r", ".."}, {"sub/abs", "/etc"}, {"sub/out", "../.."}, {"sub/via", "r/.."}, {"sub/alias", "../existing/report"}} {
		pk.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: l[0], Linkname: l[1], Format: tar.FormatPAX})
	}
	pk.Close()
	files, skipped, _, err := ExtractDownload(&buf, dst, 1<<20, nil)
	des, _ := os.ReadDir(filepath.Join(dst, "sub"))
	if err != nil || len(des) != len(files) || len(files)+len(skipped) != 7 || runtime.GOOS != "windows" && len(files) != 3 {
		t.Fatalf("extracted %v, skipped %v, %v; sub holds %v", files, skipped, err, des)
	}

	// Such a link makes no directory, so a file in the way stops nothing.
	dst = t.TempDir()
	write(t, dst, "sub", "file")
	pk, _ = NewPacker(&buf, tools.DownloadHeader{Dir: true})
	pk.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: "sub/l", Linkname: "/etc/hosts", Format: tar.FormatPAX})
	pk.Add("ok", filepath.Join(src, "run.sh"))
	pk.Close()
	if files, skipped, _, err := ExtractDownload(&buf, dst, 1<<20, nil); err != nil || len(files) != 1 || len(skipped) != 1 {
		t.Fatalf("extracted %v, skipped %v, %v", files, skipped, err)
	}
}

func TestExtractRefusesSymlinkParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	dst, outside := t.TempDir(), t.TempDir()
	os.Symlink(outside, filepath.Join(dst, "link"))
	x := &Extractor{Root: dst}
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: "link/evil", Size: 4, Mode: 0o644}
	if _, err := x.Extract("link/evil", hdr, strings.NewReader("evil")); err == nil {
		t.Fatal("wrote through a symlink")
	}
	if err := x.Remove("link/x"); err == nil {
		t.Fatal("removed through a symlink")
	}
	// A link goes only into a directory still there since mkdirs saw it.
	x.Extract("d/f", &tar.Header{Typeflag: tar.TypeReg, Mode: 0o644}, strings.NewReader(""))
	os.RemoveAll(filepath.Join(dst, "d"))
	os.Symlink(outside, filepath.Join(dst, "d"))
	if _, err := x.Extract("d/l", &tar.Header{Typeflag: tar.TypeSymlink, Linkname: "f"}, nil); err == nil {
		t.Fatal("linked through a swapped directory")
	}
	if des, _ := os.ReadDir(outside); len(des) != 0 {
		t.Fatal("file escaped the destination")
	}
}

// A link replaces a file only once it exists, a directory link is replaced,
// and Keep leaves a file that is in the way of a directory.
func TestExtractKeepsWhatItCannotReplace(t *testing.T) {
	dst := t.TempDir()
	for _, n := range []string{"f", "g"} {
		os.WriteFile(filepath.Join(dst, n), []byte("old"), 0o644)
	}
	x := &Extractor{Root: dst, Keep: true}
	_, err := x.Extract("f", &tar.Header{Typeflag: tar.TypeSymlink, Linkname: "g"}, nil)
	fi, lerr := os.Lstat(filepath.Join(dst, "f"))
	switch {
	case lerr != nil:
		t.Fatalf("f is gone (extract: %v)", err)
	case err == nil && fi.Mode()&fs.ModeSymlink == 0:
		t.Fatal("link not created")
	case errors.Is(err, ErrSymlinkUnsupported) && !fi.Mode().IsRegular():
		t.Fatal("file removed for a link that could not be made")
	case err != nil && !errors.Is(err, ErrSymlinkUnsupported):
		t.Fatal(err)
	}
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: "g/x", Size: 1, Mode: 0o644}
	if _, err := x.Extract("g/x", hdr, strings.NewReader("x")); err == nil {
		t.Fatal("file replaced by a directory")
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "g")); string(b) != "old" {
		t.Fatalf("g = %q", b)
	}

	// A link to a directory is replaced, by a link and then by a file.
	os.Mkdir(filepath.Join(dst, "d"), 0o755)
	link := &tar.Header{Typeflag: tar.TypeSymlink, Linkname: "d"}
	if _, err := x.Extract("l", link, nil); errors.Is(err, ErrSymlinkUnsupported) {
		return
	}
	if _, err := x.Extract("l", link, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Extract("l", &tar.Header{Typeflag: tar.TypeReg, Size: 1}, strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "l")); string(b) != "x" {
		t.Fatalf("l = %q", b)
	}
}

func TestUnpackLimit(t *testing.T) {
	var buf bytes.Buffer
	pk, _ := NewPacker(&buf, map[string]string{"pad": strings.Repeat("x", 10000)})
	pk.Close()
	var v map[string]string
	if _, err := Unpack(bytes.NewReader(buf.Bytes()), &v, 100); err == nil {
		t.Fatal("limit not enforced")
	}
	// A download counts every entry's bytes, kept or not, which a sender
	// may misstate.
	src := t.TempDir()
	write(t, src, "f", "ab")
	for _, limit := range []int64{3, 4} {
		var buf bytes.Buffer
		pk, _ := NewPacker(&buf, tools.DownloadHeader{Dir: true})
		pk.Add(".fleet-sync", filepath.Join(src, "f"))
		pk.Add("f", filepath.Join(src, "f"))
		pk.Close()
		if _, _, _, err := ExtractDownload(&buf, t.TempDir(), limit, nil); limit == 3 != errors.Is(err, ErrTooLarge) || limit == 4 && err != nil {
			t.Fatalf("limit %d: %v", limit, err)
		}
	}
}

// A sync's file that is cut off is kept to continue from, and is checked
// whole against the source's hash. A download does neither.
func TestExtractResume(t *testing.T) {
	dst := t.TempDir()
	name := strings.Repeat("n", 220) // as long as a sync could always write
	full, content := filepath.Join(dst, name), strings.Repeat("0123456789", 100)
	sum := sha256.Sum256([]byte(content))
	hash := HashString(sum[:])
	x := &Extractor{Root: dst, Resume: true}
	entry := func(off, end int) error {
		hdr := &tar.Header{Typeflag: tar.TypeReg, Size: int64(len(content) - off), Mode: 0o644,
			PAXRecords: map[string]string{paxHash: hash, paxOffset: strconv.Itoa(off)}}
		r := io.Reader(strings.NewReader(content[off:end]))
		if end < len(content) {
			r = io.MultiReader(r, iotest.ErrReader(errors.New("cut")))
		}
		_, err := x.Extract(name, hdr, r)
		return err
	}
	// holds fails unless dst has just these entries.
	holds := func(want ...string) {
		t.Helper()
		des, _ := os.ReadDir(dst)
		if !slices.EqualFunc(des, want, func(d fs.DirEntry, n string) bool { return d.Name() == n }) {
			t.Fatalf("holds %v, want %v", des, want)
		}
	}
	x.Resume = false
	if err := entry(0, 400); err == nil {
		t.Fatal("cut download accepted")
	}
	holds()
	x.Resume = true
	for _, cut := range [][2]int{{0, 400}, {400, 700}} { // cut off twice
		if err := entry(cut[0], cut[1]); err == nil {
			t.Fatal("cut transfer accepted")
		}
		holds(Parts)
		if fi, err := os.Stat(PartPath(dst, name, hash)); err != nil || fi.Size() != int64(cut[1]) {
			t.Fatalf("partial file: %v, %v", fi, err)
		}
	}
	if err := entry(700, 1000); err != nil {
		t.Fatal(err)
	}
	holds(name)
	if b, _ := os.ReadFile(full); string(b) != content {
		t.Fatalf("resumed to %d bytes", len(b))
	}

	// An outdated offset leaves what is kept; a start that is not the
	// source's is caught and dropped.
	part := func() string { b, _ := os.ReadFile(PartPath(dst, name, hash)); return string(b) }
	entry(0, 400)
	if err := entry(300, 1000); err == nil || part() != content[:400] {
		t.Fatalf("outdated offset: %v, kept %d bytes", err, len(part()))
	}
	os.WriteFile(PartPath(dst, name, hash), []byte(strings.Repeat("x", 400)), 0o644)
	if err := entry(400, 1000); err == nil || !strings.Contains(err.Error(), "does not match") || part() != "" {
		t.Fatalf("wrong start: %v", err)
	}
	if b, _ := os.ReadFile(full); string(b) != content {
		t.Fatal("a mismatch replaced the file")
	}
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}
