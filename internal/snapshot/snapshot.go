package snapshot

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const DefaultMaxFileSize = 25 << 20

type Options struct {
	Workspace   string
	MaxFileSize int64    // files larger than this are listed as omitted (default 25 MB)
	ExtraIgnore []string // gitignore-syntax lines, e.g. "/some/dir" to keep the store out of the snapshot
}

type Snapshotter struct {
	store *Store
	opts  Options

	mu    sync.Mutex // serializes Take/Restore
	cache map[string]cacheEntry
}

type cacheEntry struct {
	size  int64
	mtime int64
	hash  string
}

func New(store *Store, opts Options) *Snapshotter {
	if opts.MaxFileSize <= 0 {
		opts.MaxFileSize = DefaultMaxFileSize
	}
	return &Snapshotter{store: store, opts: opts, cache: map[string]cacheEntry{}}
}

func (s *Snapshotter) Store() *Store { return s.store }

type walked struct {
	rel  string
	abs  string
	info fs.FileInfo
}

// walkWorkspace visits every regular, non-ignored file in lexical order.
// Symlinks and special files are skipped.
func (s *Snapshotter) walkWorkspace() ([]walked, error) {
	var m matcher
	m.addLines("", defaultIgnore)
	m.addLines("", s.opts.ExtraIgnore)
	root := s.opts.Workspace

	var out []walked
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // vanished while walking
			}
			return err
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)

		if d.IsDir() {
			if rel == "." {
				m.addFile("", filepath.Join(path, ".gitignore"))
				m.addFile("", filepath.Join(path, ".agentreelignore"))
				return nil
			}
			if m.ignored(rel, true) {
				return filepath.SkipDir
			}
			m.addFile(rel, filepath.Join(path, ".gitignore"))
			return nil
		}
		if !d.Type().IsRegular() || m.ignored(rel, false) {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			if errors.Is(ierr, fs.ErrNotExist) {
				return nil
			}
			return ierr
		}
		out = append(out, walked{rel: rel, abs: path, info: info})
		return nil
	})
	return out, err
}

func normMode(info fs.FileInfo) uint32 {
	if info.Mode().Perm()&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// Take snapshots the workspace and returns the manifest id.
func (s *Snapshotter) Take() (string, *Manifest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	files, err := s.walkWorkspace()
	if err != nil {
		return "", nil, err
	}

	entries := make([]Entry, len(files))
	keep := make([]bool, len(files))
	var firstErr error
	var errMu sync.Mutex
	setErr := func(e error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		errMu.Unlock()
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	var cacheMu sync.Mutex
	for w := 0; w < runtime.NumCPU(); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				f := files[i]
				e := Entry{Path: f.rel, Mode: normMode(f.info), Size: f.info.Size()}
				if f.info.Size() > s.opts.MaxFileSize {
					e.Omitted = true
					entries[i], keep[i] = e, true
					continue
				}
				key, mt := f.rel, f.info.ModTime().UnixNano()
				cacheMu.Lock()
				c, hit := s.cache[key]
				cacheMu.Unlock()
				if hit && c.size == e.Size && c.mtime == mt && s.store.HasBlob(c.hash) {
					e.Hash = c.hash
				} else {
					data, rerr := os.ReadFile(f.abs)
					if errors.Is(rerr, fs.ErrNotExist) {
						continue // vanished since the walk
					}
					if rerr != nil {
						setErr(rerr)
						continue
					}
					e.Size = int64(len(data))
					e.Hash = hashBytes(data)
					if perr := s.store.PutBlob(e.Hash, data); perr != nil {
						setErr(perr)
						continue
					}
					cacheMu.Lock()
					s.cache[key] = cacheEntry{size: e.Size, mtime: mt, hash: e.Hash}
					cacheMu.Unlock()
				}
				entries[i], keep[i] = e, true
			}
		}()
	}
	for i := range files {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return "", nil, firstErr
	}

	m := &Manifest{Version: 1}
	for i, e := range entries {
		if keep[i] {
			m.Entries = append(m.Entries, e)
		}
	}
	sortEntries(m.Entries)
	id, err := s.store.PutManifest(m)
	return id, m, err
}

// underWorkspace reports whether abs is inside the workspace (used to keep the store out of it).
func UnderWorkspace(workspace, abs string) (rel string, ok bool) {
	r, err := filepath.Rel(workspace, abs)
	if err != nil || r == "." || strings.HasPrefix(r, "..") {
		return "", false
	}
	return filepath.ToSlash(r), true
}
