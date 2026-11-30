package snapshot

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"
)

type ChangeKind string

const (
	Added    ChangeKind = "added"
	Modified ChangeKind = "modified"
	Deleted  ChangeKind = "deleted"
)

type Change struct {
	Path string
	Kind ChangeKind
	Old  Entry
	New  Entry
}

// Compare lists what changed going from manifest a to manifest b, sorted by path.
func Compare(a, b *Manifest) []Change {
	ai, bi := a.index(), b.index()
	var out []Change
	for p, be := range bi {
		ae, ok := ai[p]
		switch {
		case !ok:
			out = append(out, Change{Path: p, Kind: Added, New: be})
		case !sameContent(ae, be):
			out = append(out, Change{Path: p, Kind: Modified, Old: ae, New: be})
		}
	}
	for p, ae := range ai {
		if _, ok := bi[p]; !ok {
			out = append(out, Change{Path: p, Kind: Deleted, Old: ae})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func sameContent(a, b Entry) bool {
	if a.Omitted || b.Omitted {
		return a.Omitted == b.Omitted && a.Size == b.Size // best we can know without the bytes
	}
	return a.Hash == b.Hash
}

func isBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
}

func splitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	// Normalize CRLF first, otherwise the last line keeps a stray "\r" and shows as changed.
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// FileDiff renders one change as a unified diff using the stored blobs.
func (s *Store) FileDiff(c Change) (string, error) {
	var oldData, newData []byte
	var err error
	if c.Kind != Added {
		if c.Old.Omitted {
			return fmt.Sprintf("(%s: file larger than the snapshot limit, content not stored)\n", c.Path), nil
		}
		if oldData, err = s.GetBlob(c.Old.Hash); errors.Is(err, ErrWithheld) {
			return fmt.Sprintf("(%s: content withheld from the bundle because it contained a secret)\n", c.Path), nil
		} else if err != nil {
			return "", err
		}
	}
	if c.Kind != Deleted {
		if c.New.Omitted {
			return fmt.Sprintf("(%s: file larger than the snapshot limit, content not stored)\n", c.Path), nil
		}
		if newData, err = s.GetBlob(c.New.Hash); errors.Is(err, ErrWithheld) {
			return fmt.Sprintf("(%s: content withheld from the bundle because it contained a secret)\n", c.Path), nil
		} else if err != nil {
			return "", err
		}
	}
	if isBinary(oldData) || isBinary(newData) {
		return fmt.Sprintf("Binary files differ: %s (%d -> %d bytes)\n", c.Path, len(oldData), len(newData)), nil
	}
	from, to := "a/"+c.Path, "b/"+c.Path
	if c.Kind == Added {
		from = "/dev/null"
	}
	if c.Kind == Deleted {
		to = "/dev/null"
	}
	return UnifiedDiff(from, to, splitLines(oldData), splitLines(newData)), nil
}

type op struct {
	kind byte // ' ', '-', '+'
	text string
}

const maxDiffCells = 4_000_000

// UnifiedDiff produces a unified diff with 3 lines of context.
func UnifiedDiff(fromName, toName string, a, b []string) string {
	// Trim the common prefix and suffix so the quadratic part only sees the changed middle.
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	ma, mb := a[pre:len(a)-suf], b[pre:len(b)-suf]
	if len(ma)*len(mb) > maxDiffCells {
		return fmt.Sprintf("--- %s\n+++ %s\n(too large to diff line by line: %d -> %d lines)\n", fromName, toName, len(a), len(b))
	}

	var ops []op
	for _, l := range a[:pre] {
		ops = append(ops, op{' ', l})
	}
	ops = append(ops, lcsOps(ma, mb)...)
	for _, l := range a[len(a)-suf:] {
		ops = append(ops, op{' ', l})
	}

	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s\n", fromName, toName)

	// aBefore[i] / bBefore[i] = number of old / new lines consumed before ops[i].
	aBefore, bBefore := make([]int, len(ops)+1), make([]int, len(ops)+1)
	for i, o := range ops {
		aBefore[i+1], bBefore[i+1] = aBefore[i], bBefore[i]
		if o.kind != '+' {
			aBefore[i+1]++
		}
		if o.kind != '-' {
			bBefore[i+1]++
		}
	}

	const ctx = 3
	for idx := 0; idx < len(ops); {
		if ops[idx].kind == ' ' {
			idx++
			continue
		}
		// Changes separated by at most 2*ctx unchanged lines share one hunk.
		first, last := idx, idx
		for k := idx; k < len(ops); k++ {
			if ops[k].kind != ' ' {
				last = k
			} else if k-last > 2*ctx {
				break
			}
		}
		start, end := max(0, first-ctx), min(len(ops), last+1+ctx)
		nA, nB := aBefore[end]-aBefore[start], bBefore[end]-bBefore[start]
		fmt.Fprintf(&out, "@@ -%s +%s @@\n", rng(aBefore[start]+1, nA), rng(bBefore[start]+1, nB))
		for _, o := range ops[start:end] {
			out.WriteByte(o.kind)
			out.WriteString(o.text)
			out.WriteByte('\n')
		}
		idx = last + 1
	}
	return out.String()
}

func rng(start, n int) string {
	if n == 1 {
		return fmt.Sprint(start)
	}
	if n == 0 {
		start-- // unified diff convention for empty ranges
	}
	return fmt.Sprintf("%d,%d", start, n)
}

// lcsOps is a plain longest-common-subsequence edit script (inputs are already trimmed and bounded).
func lcsOps(a, b []string) []op {
	n, m := len(a), len(b)
	t := make([][]int32, n+1)
	for i := range t {
		t[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				t[i][j] = t[i+1][j+1] + 1
			} else {
				t[i][j] = max(t[i+1][j], t[i][j+1])
			}
		}
	}
	var out []op
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			out = append(out, op{' ', a[i]})
			i++
			j++
		case t[i+1][j] >= t[i][j+1]:
			out = append(out, op{'-', a[i]})
			i++
		default:
			out = append(out, op{'+', b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, op{'-', a[i]})
	}
	for ; j < m; j++ {
		out = append(out, op{'+', b[j]})
	}
	return out
}
