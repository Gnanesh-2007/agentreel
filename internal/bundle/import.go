package bundle

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/Gnanesh-2007/agentreel/internal/runstore"
	"github.com/Gnanesh-2007/agentreel/internal/snapshot"
)

// A bundle is untrusted input: it may come from a GitHub issue. Everything is validated, nothing
// in it is ever used as a filesystem path, and the run only becomes visible once it is complete.
const (
	maxEntries   = 500_000
	maxTextEntry = 256 << 20 // manifest, meta, events, cassette and snapshot entries
	maxObject    = 1 << 30   // one compressed file content
	maxTotal     = 16 << 30  // everything read from the archive
)

var reHash64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

type ImportOptions struct {
	// Workspace is the directory the run will be forked in on this machine.
	Workspace string
}

type ImportResult struct {
	Manifest *Manifest
	RunID    string
}

func openArchive(r io.Reader) (*tar.Reader, func(), error) {
	zr, err := gzip.NewReader(bufio.NewReader(r))
	if err != nil {
		return nil, nil, fmt.Errorf("not a .agenttrace file (not gzip): %w", err)
	}
	return tar.NewReader(zr), func() { zr.Close() }, nil
}

func readManifestEntry(tr *tar.Reader) (*Manifest, error) {
	h, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("not a .agenttrace file: %w", err)
	}
	if h.Name != "manifest.json" {
		return nil, fmt.Errorf("not a .agenttrace file: first entry is %q, expected manifest.json", h.Name)
	}
	data, err := readLimited(tr, h.Size, maxTextEntry)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("manifest.json: %w", err)
	}
	if m.Format != Format {
		return nil, fmt.Errorf("not a .agenttrace file (format %q)", m.Format)
	}
	if m.FormatVersion > FormatVersion {
		return nil, fmt.Errorf("this bundle is format version %d; this agentreel reads up to %d. Upgrade agentreel", m.FormatVersion, FormatVersion)
	}
	if !reRunID.MatchString(m.RunID) {
		return nil, fmt.Errorf("manifest has an invalid run id %q", m.RunID)
	}
	return &m, nil
}

// ReadManifest returns the manifest of a bundle without unpacking the rest.
func ReadManifest(r io.Reader) (*Manifest, error) {
	tr, closeFn, err := openArchive(r)
	if err != nil {
		return nil, err
	}
	defer closeFn()
	return readManifestEntry(tr)
}

func readLimited(r io.Reader, declared, limit int64) ([]byte, error) {
	if declared < 0 || declared > limit {
		return nil, fmt.Errorf("archive entry of %d bytes exceeds the %d byte limit", declared, limit)
	}
	data, err := io.ReadAll(io.LimitReader(r, declared+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != declared {
		return nil, fmt.Errorf("archive entry is truncated or longer than declared")
	}
	return data, nil
}

// Import unpacks a bundle into dir (the .agentreel directory): file contents and snapshots go into
// the shared store, the run under dir/runs/<id>. It returns ErrExists if the run is already there.
func Import(r io.Reader, dir string, opts ImportOptions) (*ImportResult, error) {
	tr, closeFn, err := openArchive(r)
	if err != nil {
		return nil, err
	}
	defer closeFn()
	m, err := readManifestEntry(tr)
	if err != nil {
		return nil, err
	}
	final := filepath.Join(dir, "runs", m.RunID)
	if _, err := os.Stat(final); err == nil {
		return &ImportResult{Manifest: m, RunID: m.RunID}, ErrExists
	}

	store := snapshot.NewStore(dir)
	var (
		metaRaw, eventsRaw []byte
		cassettes          = map[string][]byte{}
		manifests          = map[string]*snapshot.Manifest{}
		seen               = map[string]bool{"manifest.json": true}
		total              int64
	)
	for n := 0; ; n++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading bundle: %w", err)
		}
		if n > maxEntries {
			return nil, fmt.Errorf("bundle has too many entries")
		}
		if h.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("bundle entry %q is not a regular file", h.Name)
		}
		if seen[h.Name] {
			return nil, fmt.Errorf("bundle entry %q appears twice", h.Name)
		}
		seen[h.Name] = true
		if total += h.Size; total > maxTotal {
			return nil, fmt.Errorf("bundle is larger than the %d byte limit", int64(maxTotal))
		}

		switch name := h.Name; {
		case name == "meta.json":
			if metaRaw, err = readLimited(tr, h.Size, maxTextEntry); err != nil {
				return nil, err
			}
		case name == "events.jsonl":
			if eventsRaw, err = readLimited(tr, h.Size, maxTextEntry); err != nil {
				return nil, err
			}
		case reCassette.MatchString(name):
			if cassettes[name], err = readLimited(tr, h.Size, maxTextEntry); err != nil {
				return nil, err
			}
		case reObject.MatchString(name):
			mm := reObject.FindStringSubmatch(name)
			data, err := readLimited(tr, h.Size, maxObject)
			if err != nil {
				return nil, err
			}
			if err := store.PutRawBlob(mm[1]+mm[2], data); err != nil {
				return nil, err
			}
		case reSnapshot.MatchString(name):
			id := reSnapshot.FindStringSubmatch(name)[1]
			data, err := readLimited(tr, h.Size, maxTextEntry)
			if err != nil {
				return nil, err
			}
			var sm snapshot.Manifest
			if err := json.Unmarshal(data, &sm); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			if sm.ID() != id {
				return nil, fmt.Errorf("%s does not match its name (tampered or corrupt)", name)
			}
			for _, e := range sm.Entries {
				if err := validEntry(e); err != nil {
					return nil, fmt.Errorf("%s: %w", name, err)
				}
			}
			manifests[id] = &sm
		default:
			return nil, fmt.Errorf("bundle contains an unexpected entry %q", name)
		}
	}

	// The bundle must be complete and consistent before anything of the run becomes visible.
	if metaRaw == nil || eventsRaw == nil {
		return nil, fmt.Errorf("bundle is missing meta.json or events.jsonl")
	}
	var meta runstore.Meta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return nil, fmt.Errorf("meta.json: %w", err)
	}
	if meta.ID != m.RunID {
		return nil, fmt.Errorf("meta.json is for run %s, manifest says %s", meta.ID, m.RunID)
	}
	var events []runstore.Event
	sc := bufio.NewScanner(bytes.NewReader(eventsRaw))
	sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var e runstore.Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("events.jsonl: %w", err)
		}
		if _, ok := cassettes[e.Cassette]; !ok {
			return nil, fmt.Errorf("event %d refers to %q, which is not in the bundle", e.Seq, e.Cassette)
		}
		events = append(events, e)
	}
	needed := map[string]bool{}
	for _, id := range []string{meta.InitialSnapshot, meta.FinalSnapshot} {
		if id != "" {
			needed[id] = true
		}
	}
	for _, e := range events {
		if e.SnapshotBefore != "" {
			needed[e.SnapshotBefore] = true
		}
	}
	for id := range needed {
		if manifests[id] == nil {
			return nil, fmt.Errorf("bundle is incomplete: snapshot %s is missing", id[:12])
		}
	}

	withheld := map[string]bool{}
	for _, w := range m.Withheld {
		if !reHash64.MatchString(w.Hash) {
			return nil, fmt.Errorf("manifest lists an invalid withheld hash")
		}
		withheld[w.Hash] = true
	}
	for id, sm := range manifests {
		for _, e := range sm.Entries {
			if e.Omitted || e.Hash == "" || store.HasBlob(e.Hash) {
				continue
			}
			if !withheld[e.Hash] {
				return nil, fmt.Errorf("bundle is incomplete: content of %s (snapshot %s) is missing", e.Path, id[:12])
			}
		}
	}

	// Commit: store the snapshots, then publish the run directory atomically.
	for _, sm := range manifests {
		if _, err := store.PutManifest(sm); err != nil {
			return nil, err
		}
	}
	for h := range withheld {
		if !store.HasBlob(h) {
			if err := store.MarkWithheld(h); err != nil {
				return nil, err
			}
		}
	}

	meta.Imported, meta.OrigWorkspace, meta.OrigCwd = true, m.OriginWorkspace, m.OriginCwd
	meta.Workspace, meta.Cwd = opts.Workspace, opts.Workspace
	metaOut, _ := json.MarshalIndent(meta, "", "  ")

	runsDir := filepath.Join(dir, "runs")
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		return nil, err
	}
	rnd := make([]byte, 4)
	_, _ = rand.Read(rnd)
	tmp := filepath.Join(runsDir, ".import-"+hex.EncodeToString(rnd))
	if err := os.MkdirAll(filepath.Join(tmp, "cassette"), 0o755); err != nil {
		return nil, err
	}
	cleanup := func() { os.RemoveAll(tmp) }
	write := func(rel string, data []byte) error {
		return os.WriteFile(filepath.Join(tmp, filepath.FromSlash(rel)), data, 0o644)
	}
	for name, data := range cassettes {
		if err := write(name, data); err != nil {
			cleanup()
			return nil, err
		}
	}
	if err := write("events.jsonl", eventsRaw); err != nil {
		cleanup()
		return nil, err
	}
	if err := write("meta.json", metaOut); err != nil {
		cleanup()
		return nil, err
	}
	if err := os.Rename(tmp, final); err != nil {
		cleanup()
		if _, statErr := os.Stat(final); statErr == nil {
			return &ImportResult{Manifest: m, RunID: m.RunID}, ErrExists
		}
		return nil, err
	}
	return &ImportResult{Manifest: m, RunID: m.RunID}, nil
}

// validEntry rejects snapshot entries that could escape the workspace when restored.
func validEntry(e snapshot.Entry) error {
	p := e.Path
	if p == "" || p[0] == '/' || p[0] == '\\' || filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
		return fmt.Errorf("snapshot path %q is absolute", p)
	}
	for _, part := range splitPath(p) {
		if part == ".." || part == "." || part == "" {
			return fmt.Errorf("snapshot path %q escapes the workspace", p)
		}
	}
	if !e.Omitted && !reHash64.MatchString(e.Hash) {
		return fmt.Errorf("snapshot entry %q has an invalid hash", p)
	}
	return nil
}

func splitPath(p string) []string {
	var parts []string
	cur := ""
	for _, r := range p {
		if r == '/' || r == '\\' {
			parts = append(parts, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	return append(parts, cur)
}
