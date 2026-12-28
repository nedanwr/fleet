package xfer

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"

	"github.com/nedanwr/fleet/internal/tools"
)

// A transfer stream is gzip-compressed and holds a JSON header (one line)
// followed by a tar archive. Both are optional for the reader: a stream may
// carry only a header (a sync manifest).

// Packer writes a transfer stream.
type Packer struct {
	// Parts, if set, sends the size bytes of f from off on, whose entry has
	// just gone out without them. The receiver reads nothing else meanwhile,
	// so set it for the last files only, those of PartsFrom bytes or more.
	Parts func(f *os.File, off, size int64) error

	gz *gzip.Writer
	tw *tar.Writer
}

// NewPacker starts a stream on w with header encoded as JSON.
func NewPacker(w io.Writer, header any) (*Packer, error) {
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	if err := json.NewEncoder(gz).Encode(header); err != nil {
		return nil, err
	}
	return &Packer{gz: gz, tw: tar.NewWriter(gz)}, nil
}

// ErrUnreadable wraps a failure to open a file Add was given. Nothing was
// written for it, so the stream is still good and the caller may carry on.
var ErrUnreadable = errors.New("unreadable")

// Add archives the file or symlink at full under the name rel
// (slash-separated). It returns the content bytes written. A file that
// changes size while it is read is an error, and leaves the stream broken.
func (p *Packer) Add(rel, full string) (int64, error) {
	return p.AddFrom(rel, full, 0, tools.SyncEntry{})
}

// Records AddFrom tags a file with, for an Extractor with Resume.
const (
	paxHash   = "FLEET.hash"
	paxOffset = "FLEET.offset"
)

// AddFrom is Add for the planned entry want: a regular file goes from byte
// off on, tagged with off and the hash of the whole file. A file that is now
// a link, or a link that is now a file, is an error.
func (p *Packer) AddFrom(rel, full string, off int64, want tools.SyncEntry) (int64, error) {
	hash := want.Hash
	unreadable := func(err error) (int64, error) { return 0, fmt.Errorf("%w: %v", ErrUnreadable, err) }
	fi, err := os.Lstat(full)
	if err != nil {
		return unreadable(err)
	}
	switch {
	case hash != "" && !fi.Mode().IsRegular(), want.Link != "" && fi.Mode()&fs.ModeSymlink == 0:
		return 0, fmt.Errorf("%s changed while it was sent", full)
	case fi.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(full)
		if err != nil {
			return unreadable(err)
		}
		return 0, p.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: rel,
			Linkname: filepath.ToSlash(target), Mode: 0o777, Format: tar.FormatPAX})
	case !fi.Mode().IsRegular():
		return unreadable(fmt.Errorf("%s is not a regular file", full))
	}
	f, err := os.Open(full)
	if err != nil {
		return unreadable(err)
	}
	defer f.Close()
	size := fi.Size() - off
	if _, err := f.Seek(off, io.SeekStart); err != nil || size < 0 {
		return 0, fmt.Errorf("%s changed while it was sent", full)
	}
	mode := int64(0o644)
	if Executable(fi.Mode()) {
		mode = 0o755
	}
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: rel, Size: size, Mode: mode,
		ModTime: fi.ModTime(), Format: tar.FormatPAX, PAXRecords: map[string]string{}}
	if hash != "" {
		hdr.PAXRecords[paxHash], hdr.PAXRecords[paxOffset] = hash, strconv.FormatInt(off, 10)
	}
	if p.Parts != nil && size > 0 {
		hdr.Size, hdr.PAXRecords[paxParts] = 0, strconv.FormatInt(size, 10)
		if err := errors.Join(p.tw.WriteHeader(hdr), p.gz.Flush()); err != nil {
			return 0, err
		}
		return size, p.Parts(f, off, size)
	}
	if err := p.tw.WriteHeader(hdr); err != nil {
		return 0, err
	}
	n, err := io.CopyN(p.tw, f, size)
	if err != nil {
		return n, fmt.Errorf("%s changed while it was sent: %w", full, err)
	}
	return n, nil
}

// Close ends the archive and the stream. It does not close the writer.
func (p *Packer) Close() error {
	if err := p.tw.Close(); err != nil {
		return err
	}
	return p.gz.Close()
}

// Unpack reads a stream's header into header and returns a reader for the
// tar archive that follows. limit bounds the uncompressed size, so a small
// stream cannot inflate without end.
func Unpack(r io.Reader, header any, limit int64) (*tar.Reader, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("transfer stream: %w", err)
	}
	br := bufio.NewReader(&limitReader{r: gz, n: limit})
	line, err := br.ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("transfer header: %w", err)
	}
	if err := json.Unmarshal(line, header); err != nil {
		return nil, fmt.Errorf("transfer header: %w", err)
	}
	return tar.NewReader(br), nil
}

// ErrTooLarge is returned when a stream exceeds its size limit.
var ErrTooLarge = errors.New("transfer exceeds its size limit")

type limitReader struct {
	r io.Reader
	n int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		// Allow the reader to see a clean EOF right at the limit.
		var one [1]byte
		if n, _ := l.r.Read(one[:]); n > 0 {
			return 0, ErrTooLarge
		}
		return 0, io.EOF
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

// SafeRel checks a slash-separated relative path from the other side and
// returns it cleaned. It refuses absolute paths, parent references and
// names this OS cannot hold safely.
func SafeRel(rel string) (string, error) {
	bad := func(why string) (string, error) { return "", fmt.Errorf("unsafe path %q: %s", rel, why) }
	switch {
	case rel == "":
		return bad("empty")
	case strings.ContainsRune(rel, 0):
		return bad("NUL byte")
	case strings.HasPrefix(rel, "/"):
		return bad("absolute")
	case runtime.GOOS == "windows" && strings.ContainsAny(rel, `\:`):
		return bad(`backslash or colon`)
	}
	clean := path.Clean(rel)
	if clean == "." || !filepath.IsLocal(filepath.FromSlash(clean)) {
		return bad("outside the destination or a reserved name")
	}
	return clean, nil
}

// linkInside reports whether a symlink at rel (clean) to target stays under
// the root. ".." may only lead target: it then climbs the real directories
// above the link, never out of one reached through another link.
func linkInside(rel, target string) bool {
	t := filepath.ToSlash(target)
	if path.IsAbs(t) || filepath.VolumeName(target) != "" {
		return false
	}
	up, down := strings.Count(rel, "/"), false
	for _, c := range strings.Split(t, "/") {
		switch {
		case c == "..":
			if down || up == 0 {
				return false
			}
			up--
		case c != "" && c != ".":
			down = true
		}
	}
	return true
}

// Extractor writes archive entries under a root directory. It never writes
// through a symlink: parent directories are checked component by component.
type Extractor struct {
	Root string
	// Cache, if set, learns the hash of every file written.
	Cache *HashCache
	// Keep refuses to replace a file that is in the way of a directory.
	Keep bool
	// Contain refuses, with ErrLinkOutside, a link that may lead outside
	// the root.
	Contain bool
	// Resume checks files against the hash AddFrom gave them, and keeps one
	// that is cut off in Parts, for a later AddFrom to continue.
	Resume bool
	// Fetch gets the content of files that travel apart from the stream.
	Fetch FetchFunc
	dirs  map[string]bool // verified directories, relative to Root
}

// Written describes one extracted entry.
type Written struct {
	Rel   string
	Path  string
	Bytes int64
	Link  bool
}

// ErrSymlinkUnsupported is returned when the OS refuses to create a
// symlink (Windows without developer mode or the privilege).
var ErrSymlinkUnsupported = errors.New("cannot create symlinks here")

// ErrLinkOutside is returned, with Contain, for a link that may lead
// outside the root.
var ErrLinkOutside = errors.New("may lead outside")

// Extract writes the entry hdr, whose content r yields, as rel under the
// root. Regular files are written beside their target and renamed into
// place, so readers never see a partial file.
func (x *Extractor) Extract(rel string, hdr *tar.Header, r io.Reader) (Written, error) {
	rel, err := SafeRel(rel)
	if err != nil {
		return Written{}, err
	}
	outside := func() (Written, error) {
		return Written{}, fmt.Errorf("%s: a symlink to %s, which %w %s", rel, hdr.Linkname, ErrLinkOutside, x.Root)
	}
	// Before mkdirs, so a link refused here makes no directory.
	if x.Contain && hdr.Typeflag == tar.TypeSymlink && !linkInside(rel, hdr.Linkname) {
		return outside()
	}
	full := filepath.Join(x.Root, filepath.FromSlash(rel))
	if err := x.mkdirs(path.Dir(rel)); err != nil {
		return Written{}, err
	}
	// place moves the finished tmp to full, replacing an empty directory or,
	// on Windows, a link: it cannot rename over a directory link.
	place := func(tmp string) error {
		fi, err := os.Lstat(full)
		if err == nil && (fi.IsDir() || runtime.GOOS == "windows" && fi.Mode()&fs.ModeSymlink != 0) {
			if err := os.Remove(full); err != nil {
				return fmt.Errorf("%s: a directory is in the way", rel)
			}
		}
		return os.Rename(tmp, full)
	}
	switch hdr.Typeflag {
	case tar.TypeSymlink:
		// mkdirs may have checked the parent long before, and the target may
		// pass through a link that was already there.
		dir, err := x.resolve(filepath.Dir(full))
		if err != nil {
			return Written{}, fmt.Errorf("%s: %w", rel, err)
		}
		if x.Contain && !x.existsInside(filepath.Join(dir, filepath.FromSlash(hdr.Linkname))) {
			return outside()
		}
		// Made beside the target first, so a link the OS refuses leaves
		// what was there.
		tmp := filepath.Join(filepath.Dir(full), ".fleet-link-"+rand.Text())
		if err := os.Symlink(filepath.FromSlash(hdr.Linkname), tmp); err != nil {
			if runtime.GOOS == "windows" {
				return Written{}, fmt.Errorf("%s: %w (%v)", rel, ErrSymlinkUnsupported, err)
			}
			return Written{}, err
		}
		if err := place(tmp); err != nil {
			os.Remove(tmp) //nolint:errcheck // best effort
			return Written{}, err
		}
		return Written{Rel: rel, Path: full, Link: true}, nil
	case tar.TypeReg:
	default:
		return Written{}, fmt.Errorf("%s: unsupported entry type %q", rel, hdr.Typeflag)
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), "."+filepath.Base(full)+".fleet-*")
	if err != nil {
		return Written{}, err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after the rename
	var hash string
	var off int64
	if x.Resume {
		hash = hdr.PAXRecords[paxHash]
		off, _ = strconv.ParseInt(hdr.PAXRecords[paxOffset], 10, 64) // a bad one fails the hash check
	}
	if off != 0 {
		tmp.Close()
		part := PartPath(x.Root, rel, hash)
		if fi, err := os.Lstat(part); err != nil || fi.Size() != off || os.Rename(part, tmp.Name()) != nil {
			return Written{}, fmt.Errorf("%s: its partial file changed; sync again", rel)
		}
		if tmp, err = os.OpenFile(tmp.Name(), os.O_RDWR, 0); err != nil {
			return Written{}, err
		}
		tmp.Seek(off, io.SeekStart) //nolint:errcheck // the hash check would tell
	}
	h := sha256.New()
	var n int64
	size, apart, err := partsSize(hdr)
	if apart && err == nil {
		hdr.Size = size
		if n, err = x.Fetch(size, io.NewOffsetWriter(tmp, off)); err != nil {
			tmp.Truncate(off + n) //nolint:errcheck // the hash check would tell
		}
	} else if err == nil {
		n, err = io.Copy(io.MultiWriter(tmp, h), r)
	}
	if err == nil && (off != 0 || apart && hash != "") {
		h.Reset()
		_, err = io.Copy(h, io.NewSectionReader(tmp, 0, off+n))
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		if hash != "" && off+n > 0 {
			keepPart(tmp.Name(), x.Root, rel, hash)
		}
		return Written{}, err
	}
	if n != hdr.Size {
		return Written{}, fmt.Errorf("%s: got %d bytes, expected %d", rel, n, hdr.Size)
	}
	sum := HashString(h.Sum(nil))
	if hash != "" && sum != hash {
		return Written{}, fmt.Errorf("%s: what arrived does not match the source's hash; sync again", rel)
	}
	if runtime.GOOS != "windows" {
		mode := fs.FileMode(0o644)
		if hdr.Mode&0o111 != 0 {
			mode = 0o755
		}
		if err := os.Chmod(tmp.Name(), mode); err != nil {
			return Written{}, err
		}
	}
	if err := place(tmp.Name()); err != nil {
		return Written{}, err
	}
	if x.Resume {
		if part := PartPath(x.Root, rel, hash); part != "" {
			os.RemoveAll(filepath.Dir(part))        //nolint:errcheck // best effort
			os.Remove(filepath.Join(x.Root, Parts)) //nolint:errcheck // once empty
		}
	}
	if x.Cache != nil {
		if fi, err := os.Stat(full); err == nil {
			x.Cache.Put(full, fi, sum)
		}
	}
	return Written{Rel: rel, Path: full, Bytes: n}, nil
}

// PartPath returns where under root the start of file rel with content hash
// is kept, or "" if root has no Parts directory that only this user can use.
func PartPath(root, rel, hash string) string {
	dir := filepath.Join(root, Parts)
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() {
		return ""
	}
	// Uid is in Unix's Stat_t only. Windows has the folder's permissions.
	uid := reflect.ValueOf(fi.Sys()).Elem().FieldByName("Uid")
	if uid.IsValid() && (fi.Mode().Perm() != 0o700 || uid.Uint() != uint64(os.Geteuid())) {
		return ""
	}
	name := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return HashString(sum[:])
	}
	return filepath.Join(dir, name(rel), name(hash))
}

// keepPart moves tmp to its PartPath, in place of any other start of rel. If
// it can't, as from another filesystem, the next sync starts over.
func keepPart(tmp, root, rel, hash string) {
	os.Mkdir(filepath.Join(root, Parts), 0o700) //nolint:errcheck // PartPath checks
	if part := PartPath(root, rel, hash); part != "" {
		os.RemoveAll(filepath.Dir(part))    //nolint:errcheck // best effort
		os.Mkdir(filepath.Dir(part), 0o700) //nolint:errcheck // best effort
		os.Rename(tmp, part)                //nolint:errcheck // best effort
	}
}

// resolve resolves the existing path p and fails if it leads outside the
// root.
func (x *Extractor) resolve(p string) (string, error) {
	root, err := filepath.EvalSymlinks(x.Root)
	if err != nil {
		return "", err
	}
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(root, r); err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s leads outside %s", p, x.Root)
	}
	return r, nil
}

// existsInside reports whether p, as far as it exists, resolves under the
// root.
func (x *Extractor) existsInside(p string) bool {
	_, err := x.resolve(p)
	for errors.Is(err, fs.ErrNotExist) && filepath.Dir(p) != p {
		p = filepath.Dir(p)
		_, err = x.resolve(p)
	}
	return err == nil
}

// MkdirAll is os.MkdirAll, but names a file that is in the way: on Windows,
// os's error for one says "not found".
func MkdirAll(dir string) error {
	err := os.MkdirAll(dir, 0o755)
	var pe *fs.PathError
	if errors.As(err, &pe) {
		if fi, serr := os.Stat(pe.Path); serr == nil && !fi.IsDir() {
			return fmt.Errorf("a file is in the way: %s", pe.Path)
		}
	}
	return err
}

// mkdirs creates directory rel under the root, refusing to pass through a
// symlink and replacing a file that is in the way.
func (x *Extractor) mkdirs(rel string) error {
	if x.dirs == nil {
		x.dirs = map[string]bool{}
	}
	if err := MkdirAll(x.Root); err != nil {
		return err
	}
	if rel == "." || rel == "" || x.dirs[rel] {
		return nil
	}
	cur := ""
	for _, part := range strings.Split(rel, "/") {
		cur = path.Join(cur, part)
		if x.dirs[cur] {
			continue
		}
		full := filepath.Join(x.Root, filepath.FromSlash(cur))
		fi, err := os.Lstat(full)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(full, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		case err != nil:
			return err
		case fi.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s is a symlink; refusing to write through it", cur)
		case !fi.IsDir() && x.Keep:
			return fmt.Errorf("%s is a file; refusing to replace it with a directory", cur)
		case !fi.IsDir():
			if err := os.Remove(full); err != nil {
				return err
			}
			if err := os.Mkdir(full, 0o755); err != nil {
				return err
			}
		}
		x.dirs[cur] = true
	}
	return nil
}

// Remove deletes the file or symlink rel under the root, then any parent
// directories it leaves empty (up to the root). A missing file is not an
// error, and Remove never follows a symlinked parent.
func (x *Extractor) Remove(rel string) error {
	rel, err := SafeRel(rel)
	if err != nil {
		return err
	}
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		fi, err := os.Lstat(filepath.Join(x.Root, filepath.FromSlash(d)))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s is not a directory; refusing to remove %s", d, rel)
		}
	}
	full := filepath.Join(x.Root, filepath.FromSlash(rel))
	fi, err := os.Lstat(full)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("%s is a directory", rel)
	}
	if err := os.Remove(full); err != nil {
		return err
	}
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		if os.Remove(filepath.Join(x.Root, filepath.FromSlash(d))) != nil {
			break // not empty
		}
		delete(x.dirs, d)
	}
	return nil
}

// ExtractDownload unpacks a download stream into dest and returns the
// paths written (relative to the returned root) and the symlinks skipped,
// with why.
func ExtractDownload(r io.Reader, dest string, limit int64, fetch FetchFunc) (files, skipped []string, root string, err error) {
	var hdr tools.DownloadHeader
	// This bounds the tar framing too; the content is counted below.
	tr, err := Unpack(r, &hdr, 2*limit+64<<20)
	if err != nil {
		return nil, nil, "", err
	}
	x := &Extractor{Root: dest, Keep: true, Contain: true, Fetch: fetch}
	name := func(rel string) string { return rel }
	if hdr.Dir {
		// Up front, so an empty directory is created and checked too.
		if err := MkdirAll(dest); err != nil {
			return nil, nil, "", err
		}
	} else {
		// A file goes to dest, or into dest if that is a directory. Its
		// name comes from the entry: hdr.Path is in the sender's OS form.
		name = func(rel string) string { return path.Base(rel) }
		if fi, err := os.Stat(dest); err != nil || !fi.IsDir() {
			x.Root = filepath.Dir(dest)
			name = func(string) string { return filepath.Base(dest) }
		}
		if _, err := os.Stat(x.Root); err != nil {
			return nil, nil, "", fmt.Errorf("%s does not exist", x.Root)
		}
	}
	root = dest
	var size int64
	for {
		th, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return files, skipped, root, err
		}
		apart, _, err := partsSize(th)
		if err != nil {
			return files, skipped, root, err
		}
		// The sending node may have read a file that grew.
		if size += th.Size; size > limit || apart > limit-size {
			return files, skipped, root, fmt.Errorf("%w: the files hold more than %d bytes", ErrTooLarge, limit)
		}
		size += apart
		if hdr.Dir && IsMarker(th.Name) {
			continue // an older node may send one; only fleet_sync writes it
		}
		wr, err := x.Extract(name(th.Name), th, tr)
		if errors.Is(err, ErrSymlinkUnsupported) || errors.Is(err, ErrLinkOutside) {
			skipped = append(skipped, err.Error())
			continue
		} else if err != nil {
			return files, skipped, root, err
		}
		files = append(files, wr.Rel)
		if !hdr.Dir {
			root = wr.Path
		}
	}
	return files, skipped, root, nil
}
