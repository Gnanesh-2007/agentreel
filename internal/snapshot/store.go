// Package snapshot implements the content-addressed workspace snapshots described in docs/design.md.
package snapshot

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Entry is one file in a snapshot.
type Entry struct {
	Path    string `json:"path"` // slash-separated, relative to the workspace
	Hash    string `json:"hash,omitempty"`
	Mode    uint32 `json:"mode"`
	Size    int64  `json:"size"`
	Omitted bool   `json:"omitted,omitempty"` // too large to store; left alone on restore
}

// Manifest is a full snapshot: the sorted list of files and their content hashes.
type Manifest struct {
	Version int     `json:"version"`
	Entries []Entry `json:"entries"`
}

// ID is the SHA-256 of the canonical manifest, so identical workspaces share an id.
func (m *Manifest) ID() string {
	data, _ := json.Marshal(m)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (m *Manifest) index() map[string]Entry {
	idx := make(map[string]Entry, len(m.Entries))
	for _, e := range m.Entries {
		idx[e.Path] = e
	}
	return idx
}

// Store keeps blobs and manifests under a root directory (normally .agentreel).
//
//	<root>/objects/ab/cdef...   gzip(file bytes), named by SHA-256 of the raw bytes
//	<root>/snapshots/<id>.json  manifest
type Store struct {
	root  string
	putMu sync.Mutex // see PutBlob
}

func NewStore(root string) *Store { return &Store{root: root} }

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *Store) blobPath(hash string) string {
	return filepath.Join(s.root, "objects", hash[:2], hash[2:])
}

func (s *Store) HasBlob(hash string) bool {
	_, err := os.Stat(s.blobPath(hash))
	return err == nil
}

// writeAtomic writes via a temp file in the same directory, so readers never see a partial file.
func writeAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("writing %s: %v %v", path, werr, cerr)
	}
	_ = os.Chmod(tmp.Name(), perm)
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

func (s *Store) PutBlob(hash string, data []byte) error {
	if s.HasBlob(hash) {
		return nil // content-addressed: already stored
	}
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if _, err := zw.Write(data); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	// Workers may store identical content at once (two files with the same bytes). Renaming
	// onto a blob that another worker just created can fail on Windows, so serialize the write
	// and re-check: the loser of the race finds the blob already there.
	s.putMu.Lock()
	defer s.putMu.Unlock()
	if s.HasBlob(hash) {
		return nil
	}
	return writeAtomic(s.blobPath(hash), buf.Bytes(), 0o644)
}

func (s *Store) GetBlob(hash string) ([]byte, error) {
	f, err := os.Open(s.blobPath(hash))
	if err != nil {
		if os.IsNotExist(err) && s.IsWithheld(hash) {
			return nil, ErrWithheld
		}
		return nil, fmt.Errorf("blob %s missing from store: %w", hash[:12], err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	data, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	if hashBytes(data) != hash {
		return nil, fmt.Errorf("blob %s is corrupt", hash[:12])
	}
	return data, nil
}

// ErrWithheld means the content was left out of an imported bundle because it held a secret.
var ErrWithheld = errors.New("content withheld from the bundle because it contained a secret")

func (s *Store) withheldPath(hash string) string { return filepath.Join(s.root, "withheld", hash) }

// MarkWithheld records that a blob was deliberately left out of an imported bundle.
func (s *Store) MarkWithheld(hash string) error {
	return writeAtomic(s.withheldPath(hash), nil, 0o644)
}

func (s *Store) IsWithheld(hash string) bool {
	_, err := os.Stat(s.withheldPath(hash))
	return err == nil
}

// RawBlobPath is where a blob's stored (compressed) bytes live, for copying into a bundle.
func (s *Store) RawBlobPath(hash string) string { return s.blobPath(hash) }

// maxBlobSize bounds what an imported blob may expand to (a bundle is untrusted input).
const maxBlobSize = 1 << 30

// PutRawBlob stores already-compressed bytes under hash after checking that they really
// decompress to content with that hash.
func (s *Store) PutRawBlob(hash string, gz []byte) error {
	if len(hash) != 64 {
		return fmt.Errorf("bad blob name %q", hash)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return fmt.Errorf("blob %s is not valid gzip: %w", hash[:12], err)
	}
	data, err := io.ReadAll(io.LimitReader(zr, maxBlobSize+1))
	if err != nil {
		return fmt.Errorf("blob %s is corrupt: %w", hash[:12], err)
	}
	if len(data) > maxBlobSize {
		return fmt.Errorf("blob %s is larger than the %d byte limit", hash[:12], maxBlobSize)
	}
	if hashBytes(data) != hash {
		return fmt.Errorf("blob %s does not match its name", hash[:12])
	}
	s.putMu.Lock()
	defer s.putMu.Unlock()
	if s.HasBlob(hash) {
		return nil
	}
	return writeAtomic(s.blobPath(hash), gz, 0o644)
}

func (s *Store) PutManifest(m *Manifest) (string, error) {
	id := m.ID()
	path := filepath.Join(s.root, "snapshots", id+".json")
	if _, err := os.Stat(path); err == nil {
		return id, nil
	}
	data, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return "", err
	}
	return id, writeAtomic(path, data, 0o644)
}

// GetManifest accepts a full id or any unique prefix of at least 6 characters.
func (s *Store) GetManifest(id string) (*Manifest, error) {
	dir := filepath.Join(s.root, "snapshots")
	if len(id) < 64 {
		if len(id) < 6 {
			return nil, fmt.Errorf("snapshot id %q too short (need at least 6 characters)", id)
		}
		matches, _ := filepath.Glob(filepath.Join(dir, id+"*.json"))
		switch len(matches) {
		case 0:
			return nil, fmt.Errorf("snapshot %q not found", id)
		case 1:
			id = strings.TrimSuffix(filepath.Base(matches[0]), ".json")
		default:
			return nil, fmt.Errorf("snapshot id %q is ambiguous", id)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return nil, fmt.Errorf("snapshot %q not found", id)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func sortEntries(es []Entry) {
	sort.Slice(es, func(i, j int) bool { return es[i].Path < es[j].Path })
}
