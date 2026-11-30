// Package bundle reads and writes .agenttrace files: one self-contained, portable archive of a
// recorded run (its events, cassette, workspace snapshots and the file contents they refer to).
//
// Layout of the gzip-compressed tar, manifest first so it can be inspected without reading the rest:
//
//	manifest.json                 what is inside, totals, redaction report
//	meta.json                     the run's metadata with machine-specific paths removed
//	events.jsonl                  one line per LLM exchange
//	cassette/NNNN.json            the exchanges, secrets redacted
//	snapshots/<sha256>.json       workspace manifests the run refers to
//	objects/ab/cdef...            file contents (compressed), by SHA-256
package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Gnanesh-2007/agentreel/internal/firewall"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
	"github.com/Gnanesh-2007/agentreel/internal/snapshot"
)

const (
	Format        = "agenttrace"
	FormatVersion = 1
)

var (
	reRunID    = regexp.MustCompile(`^\d{8}-\d{6}-[0-9a-f]{6}$`)
	reCassette = regexp.MustCompile(`^cassette/\d{4,}\.json$`)
	reSnapshot = regexp.MustCompile(`^snapshots/([0-9a-f]{64})\.json$`)
	reObject   = regexp.MustCompile(`^objects/([0-9a-f]{2})/([0-9a-f]{62})$`)
)

// Manifest describes a bundle. It is the first entry of the archive.
type Manifest struct {
	Format           string    `json:"format"`
	FormatVersion    int       `json:"format_version"`
	AgentreelVersion string    `json:"agentreel_version"`
	CreatedAt        time.Time `json:"created_at"`

	RunID     string   `json:"run_id"`
	ParentRun string   `json:"parent_run,omitempty"`
	ForkStep  int      `json:"fork_step,omitempty"`
	Command   []string `json:"command"`

	// Where the run was recorded. Recorded prompts contain these paths; replay needs them to
	// recognise the same prompts on another machine.
	OriginWorkspace string `json:"origin_workspace,omitempty"`
	OriginCwd       string `json:"origin_cwd,omitempty"`

	Steps        int      `json:"steps"` // LLM exchanges
	Models       []string `json:"models,omitempty"`
	InputTokens  int      `json:"input_tokens"`
	OutputTokens int      `json:"output_tokens"`
	CostUSD      float64  `json:"cost_usd"`

	Snapshots int `json:"snapshots"`
	Blobs     int `json:"blobs"`

	Redactions []Redaction `json:"redactions,omitempty"`
	Withheld   []Withheld  `json:"withheld,omitempty"`
	Notes      []string    `json:"notes,omitempty"`
}

// Redaction says where secrets were replaced. It never contains the secret itself.
type Redaction struct {
	Where    string   `json:"where"`
	Findings []string `json:"findings"`
}

// Withheld is a file whose content was left out because it contained a secret.
type Withheld struct {
	Hash     string   `json:"hash"`
	Paths    []string `json:"paths"`
	Findings []string `json:"findings"`
}

// SecretsError is returned by Export when secrets were found and redaction was not allowed.
type SecretsError struct {
	Redactions []Redaction
	Withheld   []Withheld
}

func (e *SecretsError) Error() string {
	return fmt.Sprintf("%d place(s) contain secrets", len(e.Redactions)+len(e.Withheld))
}

type ExportOptions struct {
	Run              *runstore.Run
	Store            *snapshot.Store
	Detector         *firewall.Detector // nil: known key formats only
	AllowRedacted    bool               // export anyway, redacting and withholding what was found
	AgentreelVersion string
	Out              io.Writer
}

type entry struct {
	name string
	data []byte
	path string // copy from this file instead (large blobs)
	size int64
}

func isBinary(b []byte) bool { return bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 }

// Export writes the run as a .agenttrace archive.
func Export(o ExportOptions) (*Manifest, error) {
	if o.Detector == nil {
		o.Detector = firewall.New()
	}
	meta, err := o.Run.ReadMeta()
	if err != nil {
		return nil, fmt.Errorf("reading run metadata: %w", err)
	}
	if !reRunID.MatchString(meta.ID) {
		return nil, fmt.Errorf("run id %q is not exportable", meta.ID)
	}
	events, err := o.Run.Events()
	if err != nil {
		return nil, err
	}

	// Which snapshots and file contents does the run need?
	snapSet := map[string]bool{}
	for _, id := range []string{meta.InitialSnapshot, meta.FinalSnapshot} {
		if id != "" {
			snapSet[id] = true
		}
	}
	for _, e := range events {
		if e.SnapshotBefore != "" {
			snapSet[e.SnapshotBefore] = true
		}
	}
	snapIDs := sortedKeys(snapSet)
	manifests := map[string]*snapshot.Manifest{}
	blobPaths := map[string][]string{}
	for _, id := range snapIDs {
		m, err := o.Store.GetManifest(id)
		if err != nil {
			return nil, fmt.Errorf("run refers to snapshot %s which is missing from the store", id[:12])
		}
		manifests[id] = m
		for _, e := range m.Entries {
			if !e.Omitted && e.Hash != "" {
				blobPaths[e.Hash] = appendUnique(blobPaths[e.Hash], e.Path)
			}
		}
	}

	var files []entry
	var redactions []Redaction
	var withheld []Withheld
	m := &Manifest{
		Format: Format, FormatVersion: FormatVersion, AgentreelVersion: o.AgentreelVersion,
		CreatedAt: time.Now().UTC(), RunID: meta.ID, ParentRun: meta.ParentRun, ForkStep: meta.ForkStep,
		OriginWorkspace: meta.Workspace, OriginCwd: meta.Cwd,
		Steps: len(events), Snapshots: len(snapIDs),
	}
	models := map[string]bool{}
	for _, e := range events {
		m.InputTokens += e.InputTokens
		m.OutputTokens += e.OutputTokens
		m.CostUSD += e.CostUSD
		if e.Model != "" {
			models[e.Model] = true
		}
	}
	m.Models = sortedKeys(models)

	// Command line: make paths inside the workspace relative, and redact secrets.
	cmd, notes := portableCommand(meta)
	for i, a := range cmd {
		if red, f := o.Detector.RedactString(a); len(f) > 0 {
			cmd[i] = red
			redactions = append(redactions, Redaction{Where: fmt.Sprintf("command argument %d", i), Findings: firewall.Names(f)})
		}
	}
	m.Command, m.Notes = cmd, notes

	// Cassette: the proxy already redacted requests, but responses and older runs may still hold secrets.
	cassettes := make([]string, 0, len(events))
	for _, e := range events {
		cassettes = append(cassettes, e.Cassette)
	}
	sort.Strings(cassettes)
	for _, rel := range cassettes {
		if !reCassette.MatchString(rel) {
			return nil, fmt.Errorf("event refers to an unexpected cassette path %q", rel)
		}
		ex, err := o.Run.LoadExchange(rel)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", rel, err)
		}
		found := redactExchange(o.Detector, ex)
		if len(found) > 0 {
			redactions = append(redactions, Redaction{Where: rel, Findings: firewall.Names(found)})
			data, err := json.MarshalIndent(ex, "", "  ")
			if err != nil {
				return nil, err
			}
			files = append(files, entry{name: rel, data: data})
		} else {
			data, err := os.ReadFile(filepath.Join(o.Run.Dir, filepath.FromSlash(rel)))
			if err != nil {
				return nil, err
			}
			files = append(files, entry{name: rel, data: data})
		}
	}

	// File contents: scan text files; a file with a secret in it is left out of the bundle.
	hashes := sortedKeysSlice(blobPaths)
	for _, h := range hashes {
		data, err := o.Store.GetBlob(h)
		if err != nil {
			return nil, fmt.Errorf("file content %s (%s) is missing from the store: %w", h[:12], blobPaths[h][0], err)
		}
		if !isBinary(data) {
			if f := o.Detector.ScanString(string(data)); len(f) > 0 {
				withheld = append(withheld, Withheld{Hash: h, Paths: blobPaths[h], Findings: firewall.Names(f)})
				continue
			}
		}
		st, err := os.Stat(o.Store.RawBlobPath(h))
		if err != nil {
			return nil, err
		}
		files = append(files, entry{name: "objects/" + h[:2] + "/" + h[2:], path: o.Store.RawBlobPath(h), size: st.Size()})
		m.Blobs++
	}

	if (len(redactions) > 0 || len(withheld) > 0) && !o.AllowRedacted {
		return nil, &SecretsError{Redactions: redactions, Withheld: withheld}
	}
	m.Redactions, m.Withheld = redactions, withheld

	for _, id := range snapIDs {
		data, err := json.MarshalIndent(manifests[id], "", " ")
		if err != nil {
			return nil, err
		}
		files = append(files, entry{name: "snapshots/" + id + ".json", data: data})
	}
	eventsRaw, err := os.ReadFile(filepath.Join(o.Run.Dir, "events.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	files = append(files, entry{name: "events.jsonl", data: eventsRaw})

	pm := meta
	pm.Cwd, pm.Workspace, pm.Command = "", "", cmd
	metaJSON, _ := json.MarshalIndent(pm, "", "  ")
	files = append(files, entry{name: "meta.json", data: metaJSON})

	manifestJSON, _ := json.MarshalIndent(m, "", "  ")
	gz, _ := gzip.NewWriterLevel(o.Out, gzip.BestCompression)
	tw := tar.NewWriter(gz)
	if err := writeEntry(tw, entry{name: "manifest.json", data: manifestJSON}); err != nil {
		return nil, err
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].name < files[j].name })
	for _, f := range files {
		if err := writeEntry(tw, f); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return m, gz.Close()
}

func writeEntry(tw *tar.Writer, e entry) error {
	size := int64(len(e.data))
	if e.path != "" {
		size = e.size
	}
	if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o644, Size: size, Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if e.path == "" {
		_, err := tw.Write(e.data)
		return err
	}
	f, err := os.Open(e.path)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := io.Copy(tw, f)
	if err == nil && n != size {
		err = fmt.Errorf("%s changed while exporting", e.path)
	}
	return err
}

// redactExchange removes secrets from a recorded exchange in place and reports what it found.
func redactExchange(d *firewall.Detector, ex *runstore.Exchange) []firewall.Finding {
	var all []firewall.Finding
	note := func(f []firewall.Finding) { all = append(all, f...) }

	jsonBody := func(b *json.RawMessage) {
		if len(*b) > 0 {
			if out, f := d.RedactJSON(*b); len(f) > 0 {
				*b = out
				note(f)
			}
		}
	}
	rawBody := func(b *[]byte) {
		if len(*b) > 0 {
			if s, f := d.RedactString(string(*b)); len(f) > 0 {
				*b = []byte(s)
				note(f)
			}
		}
	}
	jsonBody(&ex.Request.Body)
	rawBody(&ex.Request.BodyRaw)
	if s, f := d.RedactString(ex.Request.Query); len(f) > 0 {
		ex.Request.Query = s
		note(f)
	}
	jsonBody(&ex.Response.Body)
	rawBody(&ex.Response.BodyRaw)

	if len(ex.Response.Chunks) > 0 {
		var joined []byte
		for _, c := range ex.Response.Chunks {
			joined = append(joined, c.Data...)
		}
		// Look at the whole stream: a secret can be split across chunk boundaries.
		if s, f := d.RedactString(string(joined)); len(f) > 0 {
			last := ex.Response.Chunks[len(ex.Response.Chunks)-1].DtMs
			ex.Response.Chunks = []runstore.Chunk{{DtMs: last, Data: []byte(s)}}
			note(f)
		}
	}
	return dedupe(all)
}

func dedupe(fs []firewall.Finding) []firewall.Finding {
	seen := map[string]bool{}
	var out []firewall.Finding
	for _, f := range fs {
		if k := f.String(); !seen[k] {
			seen[k] = true
			out = append(out, f)
		}
	}
	return out
}

// portableCommand rewrites absolute paths inside the workspace as paths relative to the working
// directory, so the command can run from wherever the bundle is imported.
func portableCommand(meta runstore.Meta) (cmd []string, notes []string) {
	cmd = append([]string(nil), meta.Command...)
	base := meta.Cwd
	if base == "" {
		base = meta.Workspace
	}
	for i, a := range cmd {
		if !filepath.IsAbs(a) {
			continue
		}
		if rel, err := filepath.Rel(base, a); err == nil && base != "" && !strings.HasPrefix(rel, "..") {
			cmd[i] = filepath.ToSlash(rel)
			continue
		}
		notes = append(notes, fmt.Sprintf("command argument %d is an absolute path outside the workspace; it will only work on a machine that has it", i))
	}
	return cmd, notes
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedKeysSlice(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func appendUnique(s []string, v string) []string {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

// ErrExists means the run is already in the target directory.
var ErrExists = errors.New("run already exists")
