package xfer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/tools"
)

// HashCache remembers file hashes by path, size and modification time, so
// a re-scan only reads files that changed. It is safe for concurrent use.
type HashCache struct {
	mu sync.Mutex
	m  map[string]cached
}

type cached struct {
	size  int64
	mtime time.Time
	hash  string
}

// maxCached bounds the cache; past it, the cache starts over.
const maxCached = 1 << 20

// Hash returns the hash of the regular file at path, whose current info is
// fi, reading it only if it changed since it was last hashed.
func (c *HashCache) Hash(path string, fi fs.FileInfo) (string, error) {
	c.mu.Lock()
	e, ok := c.m[path]
	c.mu.Unlock()
	if ok && e.size == fi.Size() && e.mtime.Equal(fi.ModTime()) {
		return e.hash, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	sum := HashString(h.Sum(nil))
	c.Put(path, fi, sum)
	return sum, nil
}

// Put records hash for the file at path with info fi.
func (c *HashCache) Put(path string, fi fs.FileInfo, hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= maxCached {
		c.m = map[string]cached{}
	}
	c.m[path] = cached{size: fi.Size(), mtime: fi.ModTime(), hash: hash}
}

// Forget drops the hash recorded for path, so Hash reads the file again.
func (c *HashCache) Forget(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, path)
}

// HashString formats a SHA-256 sum the way manifests carry it: the first
// 128 bits in hex, plenty to detect changes.
func HashString(sum []byte) string { return hex.EncodeToString(sum[:16]) }

// Executable reports whether a file mode has an execute bit. Windows has
// none, so files from a Windows source are never executable.
func Executable(m fs.FileMode) bool { return m&0o111 != 0 }

// Scan builds the manifest of the tree at root: every file and symlink that
// the tree's ignore files, .git/info/exclude and the exclude patterns leave
// in, with content hashes. The manifest also carries the ignore rules, so
// the receiver can apply them to its copy.
func Scan(root string, exclude []string, cache *HashCache) (*tools.SyncManifest, error) {
	m, err := NewMatcher(exclude)
	if err != nil {
		return nil, err
	}
	man := &tools.SyncManifest{Ignore: map[string]string{}, Exclude: exclude}
	disk := DiskRules(root)
	rules := func(dir string) []byte {
		b := disk(dir)
		if len(b) > 0 {
			man.Ignore[dir] = string(b)
		}
		return b
	}
	type todo struct {
		i    int
		path string
		fi   fs.FileInfo
	}
	var files []todo
	err = Walk(root, m, rules, func(rel string, d fs.DirEntry) error {
		if d.IsDir() {
			return nil
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		fi, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // vanished since it was listed
		} else if err != nil {
			return err
		}
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(full)
			if err != nil {
				return nil
			}
			man.Entries = append(man.Entries, tools.SyncEntry{Path: rel, Link: filepath.ToSlash(target)})
		case fi.Mode().IsRegular():
			files = append(files, todo{len(man.Entries), full, fi})
			man.Entries = append(man.Entries, tools.SyncEntry{Path: rel, Size: fi.Size(), Exec: Executable(fi.Mode())})
		}
		return nil // sockets, devices and pipes are not synced
	})
	if err != nil {
		return nil, err
	}
	// Hash in parallel: a cold scan of a large tree is bound by reads.
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
		next  = make(chan todo)
	)
	for range max(2, runtime.NumCPU()) {
		wg.Go(func() {
			for t := range next {
				h, err := cache.Hash(t.path, t.fi)
				mu.Lock()
				if err != nil && first == nil {
					first = err
				}
				man.Entries[t.i].Hash = h
				mu.Unlock()
			}
		})
	}
	for _, t := range files {
		next <- t
	}
	close(next)
	wg.Wait()
	if first != nil {
		return nil, first
	}
	sort.Slice(man.Entries, func(a, b int) bool { return man.Entries[a].Path < man.Entries[b].Path })
	return man, nil
}
