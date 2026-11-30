package snapshot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(root, rel string) bool {
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil
}

func newSnap(t *testing.T, opts ...func(*Options)) (*Snapshotter, string) {
	t.Helper()
	ws := t.TempDir()
	o := Options{Workspace: ws}
	for _, f := range opts {
		f(&o)
	}
	return New(NewStore(filepath.Join(t.TempDir(), "store")), o), ws
}

func paths(m *Manifest) []string {
	var out []string
	for _, e := range m.Entries {
		out = append(out, e.Path)
	}
	return out
}

func TestIgnoreRules(t *testing.T) {
	var m matcher
	m.addLines("", defaultIgnore)
	m.addLines("", strings.Split("*.log\nbuild/\n/secret.txt\ndocs/**/*.tmp\n!keep.log\n# comment\n*.py[co]", "\n"))
	m.addLines("sub", []string{"local.txt"})

	cases := []struct {
		rel   string
		isDir bool
		want  bool
	}{
		{"app.log", false, true},
		{"deep/dir/app.log", false, true},
		{"keep.log", false, false}, // re-included
		{"build", true, true},
		{"build", false, false}, // "build/" only matches directories
		{"src/build", true, true},
		{"secret.txt", false, true},
		{"x/secret.txt", false, false}, // anchored to root
		{"docs/a/b/x.tmp", false, true},
		{"docs/x.tmp", false, true},
		{"other/x.tmp", false, false},
		{"mod.pyc", false, true},
		{"node_modules", true, true},
		{".git", true, true},
		{"sub/local.txt", false, true},
		{"local.txt", false, false}, // rule belongs to sub/
		{"main.go", false, false},
	}
	for _, c := range cases {
		if got := m.ignored(c.rel, c.isDir); got != c.want {
			t.Errorf("ignored(%q, dir=%v) = %v, want %v", c.rel, c.isDir, got, c.want)
		}
	}
}

func TestTakeRespectsGitignoreAndNestedIgnore(t *testing.T) {
	s, ws := newSnap(t)
	write(t, ws, ".gitignore", "*.log\ndist/\n")
	write(t, ws, "main.go", "package main\n")
	write(t, ws, "app.log", "noise")
	write(t, ws, "dist/out.js", "x")
	write(t, ws, "node_modules/lib/index.js", "x")
	write(t, ws, ".git/HEAD", "ref")
	write(t, ws, "pkg/.gitignore", "gen.go\n")
	write(t, ws, "pkg/gen.go", "generated")
	write(t, ws, "pkg/real.go", "real")

	_, m, err := s.Take()
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(paths(m), ",")
	if got != ".gitignore,main.go,pkg/.gitignore,pkg/real.go" {
		t.Errorf("snapshot contains %s", got)
	}
}

func TestSecretFilesNeverEnterTheStore(t *testing.T) {
	s, ws := newSnap(t)
	write(t, ws, "app.py", "print('hi')")
	write(t, ws, ".env", "DB_PASSWORD=hunter2hunter2")
	write(t, ws, ".env.local", "TOKEN=abcdefgh12345")
	write(t, ws, ".env.example", "DB_PASSWORD=changeme")
	write(t, ws, "deploy/id_rsa", "-----BEGIN OPENSSH PRIVATE KEY-----")
	write(t, ws, "certs/server.pem", "-----BEGIN CERTIFICATE-----")

	_, m, err := s.Take()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(paths(m), ","); got != ".env.example,app.py" {
		t.Errorf("snapshot contains %s", got)
	}
	blobs, _ := filepath.Glob(filepath.Join(s.store.root, "objects", "*", "*"))
	for _, b := range blobs {
		hash := filepath.Base(filepath.Dir(b)) + filepath.Base(b)
		if data, err := s.store.GetBlob(hash); err != nil || strings.Contains(string(data), "hunter2") {
			t.Errorf("object store must hold no secret (blob %s, err %v)", hash[:8], err)
		}
	}

	// Opting back in works.
	write(t, ws, ".agentreelignore", "!.env\n")
	_, m, _ = s.Take()
	found := false
	for _, p := range paths(m) {
		found = found || p == ".env"
	}
	if !found {
		t.Errorf("!.env in .agentreelignore should re-include it: %v", paths(m))
	}
}

func TestIdenticalWorkspacesShareIDAndBlobs(t *testing.T) {
	s, ws := newSnap(t)
	write(t, ws, "a.txt", "same")
	write(t, ws, "b.txt", "same")
	id1, _, err1 := s.Take()
	id2, _, err2 := s.Take()
	if err1 != nil || err2 != nil {
		t.Fatalf("Take failed: %v / %v", err1, err2)
	}
	if id1 != id2 {
		t.Error("unchanged workspace should produce the same snapshot id")
	}
	blobs, _ := filepath.Glob(filepath.Join(s.store.root, "objects", "*", "*"))
	if len(blobs) != 1 {
		t.Errorf("two identical files should be stored once, got %d blobs", len(blobs))
	}
}

func TestCompareAndFileDiff(t *testing.T) {
	s, ws := newSnap(t)
	write(t, ws, "keep.txt", "unchanged\n")
	write(t, ws, "edit.txt", "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n")
	write(t, ws, "gone.txt", "bye\n")
	_, before, _ := s.Take()

	write(t, ws, "edit.txt", "one\ntwo\nTHREE\nfour\nfive\nsix\nseven\neight\nnine\nten\neleven\n")
	os.Remove(filepath.Join(ws, "gone.txt"))
	write(t, ws, "new/added.txt", "hello\n")
	_, after, _ := s.Take()

	changes := Compare(before, after)
	var summary []string
	for _, c := range changes {
		summary = append(summary, string(c.Kind)+":"+c.Path)
	}
	if strings.Join(summary, ",") != "modified:edit.txt,deleted:gone.txt,added:new/added.txt" {
		t.Fatalf("changes = %v", summary)
	}

	d, err := s.store.FileDiff(changes[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--- a/edit.txt", "+++ b/edit.txt", "-three", "+THREE", "+eleven", " two"} {
		if !strings.Contains(d, want) {
			t.Errorf("diff missing %q:\n%s", want, d)
		}
	}
	if strings.Contains(d, "unchanged") {
		t.Error("diff leaked an unrelated file")
	}
	del, _ := s.store.FileDiff(changes[1])
	if !strings.Contains(del, "+++ /dev/null") || !strings.Contains(del, "-bye") {
		t.Errorf("bad delete diff:\n%s", del)
	}
	add, _ := s.store.FileDiff(changes[2])
	if !strings.Contains(add, "--- /dev/null") || !strings.Contains(add, "+hello") || !strings.Contains(add, "@@ -0,0 +1 @@") {
		t.Errorf("bad add diff:\n%s", add)
	}
}

func TestUnifiedDiffHunkMath(t *testing.T) {
	var a, b []string
	for i := 1; i <= 20; i++ {
		a = append(a, "line"+string(rune('a'+i)))
	}
	b = append(b, a...)
	b[1] = "CHANGED-EARLY"
	b[17] = "CHANGED-LATE"
	d := UnifiedDiff("a", "b", a, b)
	if strings.Count(d, "@@ -") != 2 {
		t.Errorf("distant changes should give two hunks:\n%s", d)
	}
	if !strings.Contains(d, "@@ -1,5 +1,5 @@") {
		t.Errorf("first hunk header wrong:\n%s", d)
	}
	if !strings.Contains(d, "@@ -15,6 +15,6 @@") {
		t.Errorf("second hunk header wrong:\n%s", d)
	}
}

func TestDiffIgnoresCRLFOnUnchangedLines(t *testing.T) {
	// Appending to a CRLF file (what Python text mode writes on Windows) must show one added line only.
	old := splitLines([]byte("step 1\r\n"))
	new := splitLines([]byte("step 1\r\nstep 2\r\n"))
	d := UnifiedDiff("a", "b", old, new)
	if strings.Contains(d, "-step 1") || !strings.Contains(d, "+step 2") {
		t.Errorf("unchanged CRLF line shown as changed:\n%s", d)
	}
	if got := splitLines([]byte("a\r\nb")); len(got) != 2 || got[1] != "b" {
		t.Errorf("splitLines = %q", got)
	}
}

func TestBinaryAndOmittedFiles(t *testing.T) {
	s, ws := newSnap(t, func(o *Options) { o.MaxFileSize = 100 })
	write(t, ws, "bin.dat", "a\x00b")
	write(t, ws, "huge.txt", strings.Repeat("x", 500))
	_, m1, _ := s.Take()
	write(t, ws, "bin.dat", "a\x00c")
	_, m2, _ := s.Take()

	var huge Entry
	for _, e := range m1.Entries {
		if e.Path == "huge.txt" {
			huge = e
		}
	}
	if !huge.Omitted || huge.Hash != "" {
		t.Errorf("oversize file should be omitted: %+v", huge)
	}
	ch := Compare(m1, m2)
	if len(ch) != 1 || ch[0].Path != "bin.dat" {
		t.Fatalf("changes = %+v", ch)
	}
	if d, _ := s.store.FileDiff(ch[0]); !strings.Contains(d, "Binary files differ") {
		t.Errorf("binary diff = %q", d)
	}
}

func TestRestoreRoundTrip(t *testing.T) {
	s, ws := newSnap(t)
	write(t, ws, ".gitignore", "cache/\n")
	write(t, ws, "keep.txt", "keep")
	write(t, ws, "edit.txt", "original")
	write(t, ws, "dir/gone.txt", "will be deleted")
	write(t, ws, "cache/big.bin", "ignored-original")
	id, m, _ := s.Take()

	// Agent goes wild.
	write(t, ws, "edit.txt", "mangled")
	os.RemoveAll(filepath.Join(ws, "dir"))
	write(t, ws, "extra/new.txt", "should vanish")
	write(t, ws, "stray.txt", "should vanish")
	write(t, ws, "cache/big.bin", "ignored-changed") // ignored: must survive the restore untouched

	plan, err := s.PlanRestore(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Write) != 2 || len(plan.Delete) != 2 || plan.Unchanged != 2 {
		t.Fatalf("plan = %d write, %d delete, %d unchanged", len(plan.Write), len(plan.Delete), plan.Unchanged)
	}
	if err := s.ApplyRestore(plan); err != nil {
		t.Fatal(err)
	}

	if read(t, ws, "edit.txt") != "original" || read(t, ws, "dir/gone.txt") != "will be deleted" {
		t.Error("files not restored")
	}
	if exists(ws, "stray.txt") || exists(ws, "extra/new.txt") {
		t.Error("added files not removed")
	}
	if exists(ws, "extra") {
		t.Error("empty directory left behind")
	}
	if read(t, ws, "cache/big.bin") != "ignored-changed" {
		t.Error("restore touched an ignored file")
	}
	id2, _, _ := s.Take()
	if id2 != id {
		t.Error("workspace after restore does not hash to the original snapshot")
	}
}

func TestRestoreLeavesOmittedFilesAlone(t *testing.T) {
	s, ws := newSnap(t, func(o *Options) { o.MaxFileSize = 100 })
	write(t, ws, "small.txt", "s")
	write(t, ws, "huge.bin", strings.Repeat("x", 500))
	_, m, _ := s.Take()
	write(t, ws, "huge.bin", strings.Repeat("y", 500))
	write(t, ws, "small.txt", "changed")

	plan, _ := s.PlanRestore(m)
	if len(plan.Delete) != 0 || len(plan.Write) != 1 {
		t.Fatalf("plan = %+v", plan)
	}
	_ = s.ApplyRestore(plan)
	if read(t, ws, "huge.bin") != strings.Repeat("y", 500) {
		t.Error("oversize file should be left as it is")
	}
}

func TestStoreRejectsCorruptBlobAndResolvesPrefixes(t *testing.T) {
	s, ws := newSnap(t)
	write(t, ws, "a.txt", "content")
	id, m, _ := s.Take()

	if got, err := s.store.GetManifest(id[:8]); err != nil || len(got.Entries) != 1 {
		t.Errorf("prefix lookup failed: %v", err)
	}
	if _, err := s.store.GetManifest("abc"); err == nil {
		t.Error("too-short prefix should be rejected")
	}
	if _, err := s.store.GetManifest("ffffff"); err == nil {
		t.Error("unknown id should be an error")
	}

	blob := s.store.blobPath(m.Entries[0].Hash)
	os.WriteFile(blob, []byte("garbage"), 0o644)
	if _, err := s.store.GetBlob(m.Entries[0].Hash); err == nil {
		t.Error("corrupt blob must not be returned")
	}
}
