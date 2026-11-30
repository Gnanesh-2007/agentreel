package snapshot

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
)

// Plan is what a restore would do to the workspace.
type Plan struct {
	Withheld  []string // files whose content was left out of an imported bundle (they stay as they are)
	Write     []Entry  // files to create or overwrite
	Delete    []string // files present now but absent from the snapshot
	Unchanged int
}

func (p *Plan) Empty() bool { return len(p.Write) == 0 && len(p.Delete) == 0 }

// PlanRestore compares the live workspace with a manifest. Ignored paths are never touched,
// and neither are files the snapshot had to omit for size.
func (s *Snapshotter) PlanRestore(m *Manifest) (*Plan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	files, err := s.walkWorkspace()
	if err != nil {
		return nil, err
	}
	current := make(map[string]string, len(files)) // path -> hash ("" = oversize, leave alone)
	for _, f := range files {
		if f.info.Size() > s.opts.MaxFileSize {
			current[f.rel] = ""
			continue
		}
		data, err := os.ReadFile(f.abs)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		current[f.rel] = hashBytes(data)
	}

	plan := &Plan{}
	want := m.index()
	for _, e := range m.Entries {
		if e.Omitted {
			continue
		}
		if cur, ok := current[e.Path]; ok && cur == e.Hash {
			plan.Unchanged++
			continue
		}
		if !s.store.HasBlob(e.Hash) && s.store.IsWithheld(e.Hash) {
			plan.Withheld = append(plan.Withheld, e.Path)
			continue
		}
		plan.Write = append(plan.Write, e)
	}
	for p, h := range current {
		if _, ok := want[p]; !ok && h != "" {
			plan.Delete = append(plan.Delete, p)
		}
	}
	sort.Strings(plan.Delete)
	return plan, nil
}

// ApplyRestore performs a plan: deletions first (so file/directory swaps work), then writes.
func (s *Snapshotter) ApplyRestore(p *Plan) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	root := s.opts.Workspace
	for _, rel := range p.Delete {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
			return err
		}
		// Prune directories the deletion left empty (os.Remove refuses non-empty ones).
		for dir := filepath.Dir(abs); dir != root && len(dir) > len(root); dir = filepath.Dir(dir) {
			if os.Remove(dir) != nil {
				break
			}
		}
	}
	for _, e := range p.Write {
		data, err := s.store.GetBlob(e.Hash)
		if err != nil {
			return err
		}
		abs := filepath.Join(root, filepath.FromSlash(e.Path))
		perm := os.FileMode(e.Mode)
		if runtime.GOOS == "windows" {
			perm = 0o644
		}
		if err := writeAtomic(abs, data, perm); err != nil {
			return err
		}
	}
	// Restored files get fresh mtimes; the hash cache keys on mtime so it self-invalidates.
	return nil
}
