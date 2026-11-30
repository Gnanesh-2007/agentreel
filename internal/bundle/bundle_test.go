package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Gnanesh-2007/agentreel/internal/firewall"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
	"github.com/Gnanesh-2007/agentreel/internal/snapshot"
)

const (
	fakeAWS  = "AKIAIOSFODNN7EXAMPLE"
	testRun  = "20260101-120000-abcdef"
	fixtureT = "tiny_agent.py"
)

type fixture struct {
	dir, ws string // .agentreel dir and workspace
	run     *runstore.Run
	store   *snapshot.Store
	snap    *snapshot.Snapshotter
}

func put(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newFixture records a tiny two-step run by hand: a workspace that changes between steps,
// snapshots of it, and a cassette per step. responseText is what the model "said" at step 1.
func newFixture(t *testing.T, responseText string, extraFiles map[string]string) *fixture {
	t.Helper()
	dir, ws := filepath.Join(t.TempDir(), ".agentreel"), t.TempDir()
	put(t, ws, "app.py", "def add(a, b):\n    return a + b\n")
	put(t, ws, fixtureT, "print('agent')\n")
	for k, v := range extraFiles {
		put(t, ws, k, v)
	}
	store := snapshot.NewStore(dir)
	snap := snapshot.New(store, snapshot.Options{Workspace: ws})

	run := &runstore.Run{Dir: filepath.Join(dir, "runs", testRun), ID: testRun}
	if err := os.MkdirAll(filepath.Join(run.Dir, "cassette"), 0o755); err != nil {
		t.Fatal(err)
	}
	s0, _, err := snap.Take()
	if err != nil {
		t.Fatal(err)
	}
	for i, text := range []string{responseText, "second reply"} {
		before, _, err := snap.Take()
		if err != nil {
			t.Fatal(err)
		}
		ex := &runstore.Exchange{
			Request:  runstore.Request{Method: "POST", Path: "/v1/chat/completions", Body: json.RawMessage(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)},
			Response: runstore.Response{Status: 200, Body: json.RawMessage(`{"choices":[{"message":{"content":` + quote(text) + `}}]}`)},
		}
		rel, err := run.WriteExchange(i+1, ex)
		if err != nil {
			t.Fatal(err)
		}
		if err := run.AppendEvent(runstore.Event{Seq: i + 1, Step: i + 1, Type: "llm_exchange", Model: "gpt-x", Cassette: rel, SnapshotBefore: before, InputTokens: 10, OutputTokens: 2, CostUSD: 0.01}); err != nil {
			t.Fatal(err)
		}
		put(t, ws, "app.py", "def add(a, b):\n    return a - b # edit "+string(rune('0'+i))+"\n") // the agent edits a file
	}
	final, _, _ := snap.Take()
	err = run.WriteMeta(runstore.Meta{
		ID: testRun, Command: []string{"python", filepath.Join(ws, fixtureT)}, Cwd: ws, Workspace: ws,
		InitialSnapshot: s0, FinalSnapshot: final,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{dir: dir, ws: ws, run: run, store: store, snap: snap}
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func (f *fixture) export(t *testing.T, allow bool, d *firewall.Detector) ([]byte, *Manifest, error) {
	t.Helper()
	var buf bytes.Buffer
	m, err := Export(ExportOptions{Run: f.run, Store: f.store, Detector: d, AllowRedacted: allow, AgentreelVersion: "test", Out: &buf})
	return buf.Bytes(), m, err
}

func TestRoundTripRestoresTheExactDisk(t *testing.T) {
	f := newFixture(t, "first reply", nil)
	data, m, err := f.export(t, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Steps != 2 || m.Snapshots < 2 || m.Models[0] != "gpt-x" || m.InputTokens != 20 || m.CostUSD != 0.02 {
		t.Errorf("manifest = %+v", m)
	}
	if got, err := ReadManifest(bytes.NewReader(data)); err != nil || got.RunID != testRun {
		t.Errorf("ReadManifest: %v %+v", err, got)
	}

	// A different machine: empty store, different workspace.
	dir2, ws2 := filepath.Join(t.TempDir(), ".agentreel"), t.TempDir()
	res, err := Import(bytes.NewReader(data), dir2, ImportOptions{Workspace: ws2})
	if err != nil {
		t.Fatal(err)
	}
	run2, err := runstore.Open(dir2, res.RunID)
	if err != nil {
		t.Fatal(err)
	}
	meta, _ := run2.ReadMeta()
	if !meta.Imported || meta.Workspace != ws2 || meta.Cwd != ws2 || meta.OrigWorkspace != f.ws {
		t.Errorf("imported meta = %+v", meta)
	}
	if got := strings.Join(meta.Command, " "); got != "python "+fixtureT {
		t.Errorf("the command must not keep the exporter's absolute path: %q", got)
	}
	evs1, _ := f.run.Events()
	evs2, _ := run2.Events()
	if len(evs2) != 2 || evs2[1].SnapshotBefore != evs1[1].SnapshotBefore {
		t.Errorf("events changed in transit: %+v", evs2)
	}
	ex1, _ := f.run.LoadExchange(evs1[0].Cassette)
	ex2, err := run2.LoadExchange(evs2[0].Cassette)
	if err != nil || string(ex1.Response.Body) != string(ex2.Response.Body) {
		t.Errorf("cassette changed: %v", err)
	}

	// Restoring the run's initial snapshot on the new machine reproduces the original starting disk.
	store2 := snapshot.NewStore(dir2)
	m0, err := store2.GetManifest(meta.InitialSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	snap2 := snapshot.New(store2, snapshot.Options{Workspace: ws2})
	plan, err := snap2.PlanRestore(m0)
	if err != nil {
		t.Fatal(err)
	}
	if err := snap2.ApplyRestore(plan); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(ws2, "app.py")); string(got) != "def add(a, b):\n    return a + b\n" {
		t.Errorf("restored app.py = %q", got)
	}
	if id, _, _ := snap2.Take(); id != meta.InitialSnapshot {
		t.Error("the restored workspace does not hash to the recorded initial snapshot")
	}

	if _, err := Import(bytes.NewReader(data), dir2, ImportOptions{Workspace: ws2}); !errors.Is(err, ErrExists) {
		t.Errorf("importing twice should report ErrExists, got %v", err)
	}
}

func TestExportBlocksOnSecretsUnlessAllowed(t *testing.T) {
	f := newFixture(t, "your key is "+fakeAWS, map[string]string{"config.py": "KEY = '" + fakeAWS + "'\n", "notes.txt": "nothing secret"})

	_, _, err := f.export(t, false, nil)
	var se *SecretsError
	if !errors.As(err, &se) {
		t.Fatalf("want SecretsError, got %v", err)
	}
	if len(se.Redactions) != 1 || !strings.HasPrefix(se.Redactions[0].Where, "cassette/") || len(se.Withheld) != 1 || se.Withheld[0].Paths[0] != "config.py" {
		t.Errorf("report = %+v", se)
	}
	for _, r := range se.Redactions {
		if strings.Contains(strings.Join(r.Findings, " "), fakeAWS) {
			t.Error("report leaks the secret")
		}
	}

	data, m, err := f.export(t, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Withheld) != 1 || len(m.Redactions) != 1 {
		t.Errorf("manifest should record what was removed: %+v", m)
	}
	if bytes.Contains(archiveText(t, data), []byte(fakeAWS)) {
		t.Fatal("the secret is in the bundle")
	}

	// Import: the redacted cassette is there, and the withheld file is flagged instead of failing.
	dir2, ws2 := filepath.Join(t.TempDir(), ".agentreel"), t.TempDir()
	res, err := Import(bytes.NewReader(data), dir2, ImportOptions{Workspace: ws2})
	if err != nil {
		t.Fatal(err)
	}
	run2, _ := runstore.Open(dir2, res.RunID)
	evs, _ := run2.Events()
	ex, _ := run2.LoadExchange(evs[0].Cassette)
	if !strings.Contains(string(ex.Response.Body), "[REDACTED:AWS access key id]") {
		t.Errorf("response not redacted: %s", ex.Response.Body)
	}
	meta, _ := run2.ReadMeta()
	store2 := snapshot.NewStore(dir2)
	m0, _ := store2.GetManifest(meta.InitialSnapshot)
	plan, err := snapshot.New(store2, snapshot.Options{Workspace: ws2}).PlanRestore(m0)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Withheld) != 1 || plan.Withheld[0] != "config.py" {
		t.Errorf("restore should skip the withheld file and say so: %+v", plan.Withheld)
	}
	for _, e := range plan.Write {
		if e.Path == "config.py" {
			t.Error("a withheld file must not be in the write list")
		}
	}
}

// archiveText returns every entry of a bundle, decompressed, concatenated.
func archiveText(t *testing.T, data []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	var all bytes.Buffer
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		all.WriteString(h.Name + "\n")
		blob := new(bytes.Buffer)
		blob.ReadFrom(tr)
		if strings.HasPrefix(h.Name, "objects/") { // stored gzip: look inside
			if z, err := gzip.NewReader(blob); err == nil {
				inner := new(bytes.Buffer)
				inner.ReadFrom(z)
				all.Write(inner.Bytes())
			}
			continue
		}
		all.Write(blob.Bytes())
	}
	return all.Bytes()
}

func TestSecretInCommandLineIsRedacted(t *testing.T) {
	f := newFixture(t, "ok", nil)
	meta, _ := f.run.ReadMeta()
	meta.Command = []string{"python", "agent.py", "--key", fakeAWS}
	f.run.WriteMeta(meta)
	if _, _, err := f.export(t, false, nil); err == nil {
		t.Fatal("a secret in the command line must block export")
	}
	data, m, err := f.export(t, true, nil)
	if err != nil || strings.Contains(strings.Join(m.Command, " "), fakeAWS) || bytes.Contains(archiveText(t, data), []byte(fakeAWS)) {
		t.Errorf("command line leaked: %v %v", err, m.Command)
	}
}

// ---- hostile bundles ----

type rawEntry struct {
	name string
	data []byte
	typ  byte
	link string
}

// forge builds an archive from a good bundle's entries, letting a test change them.
func forge(t *testing.T, good []byte, edit func(entries []rawEntry) []rawEntry) []byte {
	t.Helper()
	zr, _ := gzip.NewReader(bytes.NewReader(good))
	tr := tar.NewReader(zr)
	var entries []rawEntry
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		b := new(bytes.Buffer)
		b.ReadFrom(tr)
		entries = append(entries, rawEntry{name: h.Name, data: b.Bytes(), typ: tar.TypeReg})
	}
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for _, e := range edit(entries) {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.data)), Typeflag: typ, Linkname: e.link})
		tw.Write(e.data)
	}
	tw.Close()
	gz.Close()
	return out.Bytes()
}

func TestImportRejectsHostileBundles(t *testing.T) {
	good, _, err := newFixture(t, "ok", nil).export(t, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	find := func(es []rawEntry, prefix string) int {
		for i, e := range es {
			if strings.HasPrefix(e.name, prefix) {
				return i
			}
		}
		t.Fatalf("no entry %s", prefix)
		return -1
	}
	cases := map[string]func([]rawEntry) []rawEntry{
		"path traversal": func(es []rawEntry) []rawEntry {
			return append(es, rawEntry{name: "../../evil.txt", data: []byte("x")})
		},
		"absolute path": func(es []rawEntry) []rawEntry {
			return append(es, rawEntry{name: "/etc/passwd", data: []byte("x")})
		},
		"unknown entry": func(es []rawEntry) []rawEntry {
			return append(es, rawEntry{name: "cassette/../../x.json", data: []byte("{}")})
		},
		"symlink": func(es []rawEntry) []rawEntry {
			return append(es, rawEntry{name: "cassette/0099.json", typ: tar.TypeSymlink, link: "/etc/passwd"})
		},
		"duplicate entry": func(es []rawEntry) []rawEntry { return append(es, es[len(es)-1]) },
		"manifest not first": func(es []rawEntry) []rawEntry {
			return append(es[1:], es[0])
		},
		"corrupt file content": func(es []rawEntry) []rawEntry {
			i := find(es, "objects/")
			es[i].data = es[i].data[:len(es[i].data)/2]
			return es
		},
		"content swapped for other content": func(es []rawEntry) []rawEntry {
			a, b := find(es, "objects/"), len(es)-1
			for ; b >= 0 && !strings.HasPrefix(es[b].name, "objects/"); b-- {
			}
			if a == b {
				t.Skip("only one object")
			}
			es[a].data = es[b].data
			return es
		},
		"tampered snapshot": func(es []rawEntry) []rawEntry {
			i := find(es, "snapshots/")
			es[i].data = bytes.Replace(es[i].data, []byte("app.py"), []byte("bpp.py"), 1)
			return es
		},
		"snapshot path escapes workspace": func(es []rawEntry) []rawEntry {
			// Build a manifest whose entry is ../x and name it by its own id, so only the path check can catch it.
			evil := snapshot.Manifest{Version: 1, Entries: []snapshot.Entry{{Path: "../escape.txt", Hash: strings.Repeat("a", 64), Mode: 0o644}}}
			data, _ := json.Marshal(evil)
			return append(es, rawEntry{name: "snapshots/" + evil.ID() + ".json", data: data})
		},
		"missing content": func(es []rawEntry) []rawEntry {
			i := find(es, "objects/")
			return append(es[:i], es[i+1:]...)
		},
		"missing cassette": func(es []rawEntry) []rawEntry {
			i := find(es, "cassette/")
			return append(es[:i], es[i+1:]...)
		},
		"run id with path characters": func(es []rawEntry) []rawEntry {
			var m Manifest
			json.Unmarshal(es[0].data, &m)
			m.RunID = "../../evil"
			es[0].data, _ = json.Marshal(m)
			return es
		},
		"newer format": func(es []rawEntry) []rawEntry {
			var m Manifest
			json.Unmarshal(es[0].data, &m)
			m.FormatVersion = 99
			es[0].data, _ = json.Marshal(m)
			return es
		},
		"wrong format": func(es []rawEntry) []rawEntry {
			var m Manifest
			json.Unmarshal(es[0].data, &m)
			m.Format = "zip"
			es[0].data, _ = json.Marshal(m)
			return es
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			dir, ws := filepath.Join(t.TempDir(), ".agentreel"), t.TempDir()
			_, err := Import(bytes.NewReader(forge(t, good, edit)), dir, ImportOptions{Workspace: ws})
			if err == nil {
				t.Fatal("hostile bundle was accepted")
			}
			t.Logf("rejected: %v", err)
			if ids, _ := runstore.List(dir); len(ids) != 0 {
				t.Errorf("a failed import left a run behind: %v", ids)
			}
			if entries, _ := os.ReadDir(filepath.Join(dir, "runs")); len(entries) != 0 {
				t.Errorf("a failed import left files behind: %v", entries)
			}
		})
	}
	if _, err := Import(strings.NewReader("this is not an archive"), t.TempDir(), ImportOptions{}); err == nil {
		t.Error("garbage accepted")
	}
}

func TestExportIsDeterministicForTheSameRun(t *testing.T) {
	f := newFixture(t, "ok", nil)
	a, ma, _ := f.export(t, false, nil)
	b, mb, _ := f.export(t, false, nil)
	zr1, _ := gzip.NewReader(bytes.NewReader(a))
	zr2, _ := gzip.NewReader(bytes.NewReader(b))
	t1, t2 := tar.NewReader(zr1), tar.NewReader(zr2)
	for {
		h1, e1 := t1.Next()
		h2, e2 := t2.Next()
		if e1 != nil || e2 != nil {
			if e1 != e2 {
				t.Fatal("different number of entries")
			}
			break
		}
		if h1.Name != h2.Name {
			t.Fatalf("entry order differs: %s vs %s", h1.Name, h2.Name)
		}
		if h1.Name == "manifest.json" {
			continue // carries the export time
		}
		b1, b2 := new(bytes.Buffer), new(bytes.Buffer)
		b1.ReadFrom(t1)
		b2.ReadFrom(t2)
		if !bytes.Equal(b1.Bytes(), b2.Bytes()) {
			t.Errorf("%s differs between two exports", h1.Name)
		}
	}
	_, _ = ma, mb
}
