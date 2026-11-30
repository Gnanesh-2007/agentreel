// Package runstore persists a recorded agent run on disk.
//
// Layout of one run (see docs/design.md):
//
//	<root>/runs/<id>/meta.json      run metadata
//	<root>/runs/<id>/events.jsonl   one Event per LLM exchange, appended on completion
//	<root>/runs/<id>/cassette/NNNN.json   the full request/response of exchange NNNN
package runstore

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const FormatVersion = 1

// Meta describes a whole run.
type Meta struct {
	FormatVersion   int       `json:"format_version"`
	ID              string    `json:"id"`
	Command         []string  `json:"command"`
	Cwd             string    `json:"cwd"`
	Imported        bool      `json:"imported,omitempty"`       // came from a .agenttrace bundle
	OrigWorkspace   string    `json:"orig_workspace,omitempty"` // imported runs: where it was recorded (paths inside recorded prompts)
	OrigCwd         string    `json:"orig_cwd,omitempty"`
	ParentRun       string    `json:"parent_run,omitempty"`       // set when this run is a fork of another
	ForkStep        int       `json:"fork_step,omitempty"`        // the step it forked at (first live step)
	Workspace       string    `json:"workspace,omitempty"`        // directory that was snapshotted
	InitialSnapshot string    `json:"initial_snapshot,omitempty"` // state before the command started ("step 0")
	FinalSnapshot   string    `json:"final_snapshot,omitempty"`   // state after the command exited
	StartedAt       time.Time `json:"started_at"`
	EndedAt         time.Time `json:"ended_at,omitempty"`
	ExitCode        int       `json:"exit_code"`
}

// Event is the summary line of one LLM exchange.
type Event struct {
	Seq            int       `json:"seq"`  // arrival order across all lanes, 1-based
	Step           int       `json:"step"` // per-lane step number, 1-based
	Lane           int       `json:"lane"`
	Type           string    `json:"type"` // "llm_exchange"
	Provider       string    `json:"provider"`
	Model          string    `json:"model,omitempty"`
	Method         string    `json:"method"`
	Path           string    `json:"path"`
	Status         int       `json:"status"`
	Streamed       bool      `json:"streamed"`
	InputTokens    int       `json:"input_tokens"`
	OutputTokens   int       `json:"output_tokens"`
	StartedAt      time.Time `json:"started_at"`
	DurationMs     int64     `json:"duration_ms"`
	Cassette       string    `json:"cassette"`
	Origin         string    `json:"origin,omitempty"`          // fork runs only: replayed | forked | live | failed
	Override       string    `json:"override,omitempty"`        // what was changed in this request
	CostUSD        float64   `json:"cost_usd"`                  // estimated; 0 for replayed steps
	CostNote       string    `json:"cost_note,omitempty"`       // "tokens estimated", "fallback price"
	Findings       []string  `json:"findings,omitempty"`        // secrets the firewall found in the request (masked)
	Drift          []string  `json:"drift,omitempty"`           // files restored because the replayed disk differed from the recording
	SnapshotBefore string    `json:"snapshot_before,omitempty"` // workspace state when this request arrived
	Error          string    `json:"error,omitempty"`
}

// Chunk is one raw read from the upstream response body, kept for faithful SSE replay.
type Chunk struct {
	DtMs int64  `json:"dt_ms"` // ms since the response headers arrived
	Data []byte `json:"data"`  // base64 in JSON; chunk boundaries may split UTF-8
}

type Request struct {
	Method  string              `json:"method"`
	Path    string              `json:"path"`
	Query   string              `json:"query,omitempty"`
	Headers map[string][]string `json:"headers"`
	Body    json.RawMessage     `json:"body,omitempty"`     // set when the body is valid JSON
	BodyRaw []byte              `json:"body_raw,omitempty"` // otherwise
}

type Response struct {
	Status   int                 `json:"status"`
	Headers  map[string][]string `json:"headers"`
	Streamed bool                `json:"streamed"`
	Body     json.RawMessage     `json:"body,omitempty"`     // non-streamed, valid JSON
	BodyRaw  []byte              `json:"body_raw,omitempty"` // non-streamed, anything else
	Chunks   []Chunk             `json:"chunks,omitempty"`   // streamed
}

// Exchange is the content of one cassette file.
type Exchange struct {
	Request  Request  `json:"request"`
	Response Response `json:"response"`
}

// Run is a handle to one run directory.
type Run struct {
	Dir string
	ID  string

	mu  sync.Mutex
	seq int
}

func newID() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// Create makes a fresh run directory under root.
func Create(root string) (*Run, error) {
	id := newID()
	dir := filepath.Join(root, "runs", id)
	if err := os.MkdirAll(filepath.Join(dir, "cassette"), 0o755); err != nil {
		return nil, err
	}
	return &Run{Dir: dir, ID: id}, nil
}

// List returns run ids oldest first.
func List(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, "runs"))
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") { // dot-directories are unfinished imports
			ids = append(ids, e.Name())
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// Open opens an existing run. id may be "" or "latest".
func Open(root, id string) (*Run, error) {
	if id == "" || id == "latest" {
		ids, err := List(root)
		if err != nil || len(ids) == 0 {
			return nil, fmt.Errorf("no recorded runs found under %s", filepath.Join(root, "runs"))
		}
		id = ids[len(ids)-1]
	}
	dir := filepath.Join(root, "runs", id)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("run %q not found", id)
	}
	return &Run{Dir: dir, ID: id}, nil
}

// NextSeq hands out 1-based, strictly increasing sequence numbers.
func (r *Run) NextSeq() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	return r.seq
}

// WriteExchange stores exchange number seq and returns its path relative to the run dir.
func (r *Run) WriteExchange(seq int, ex *Exchange) (string, error) {
	rel := fmt.Sprintf("cassette/%04d.json", seq)
	data, err := json.MarshalIndent(ex, "", "  ")
	if err != nil {
		return "", err
	}
	return rel, os.WriteFile(filepath.Join(r.Dir, filepath.FromSlash(rel)), data, 0o644)
}

// LoadExchange reads a cassette file by its run-relative path.
func (r *Run) LoadExchange(rel string) (*Exchange, error) {
	data, err := os.ReadFile(filepath.Join(r.Dir, filepath.FromSlash(rel)))
	if err != nil {
		return nil, err
	}
	var ex Exchange
	return &ex, json.Unmarshal(data, &ex)
}

// AppendEvent adds one line to events.jsonl.
func (r *Run) AppendEvent(e Event) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := os.OpenFile(filepath.Join(r.Dir, "events.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// Events returns all events ordered by arrival (Seq).
func (r *Run) Events() ([]Event, error) {
	f, err := os.Open(filepath.Join(r.Dir, "events.jsonl"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var e Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("events.jsonl: %w", err)
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, sc.Err()
}

func (r *Run) WriteMeta(m Meta) error {
	m.FormatVersion = FormatVersion
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(r.Dir, "meta.json"), data, 0o644)
}

func (r *Run) ReadMeta() (Meta, error) {
	var m Meta
	data, err := os.ReadFile(filepath.Join(r.Dir, "meta.json"))
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(data, &m)
}

// StepSnapshots returns the workspace snapshot ids before and after a lane-0 step.
// step 0 means "before the first step": (initial, first step's before).
// "After" step N is the state when step N+1 arrived, or the final snapshot for the last step.
func (r *Run) StepSnapshots(step int) (before, after string, err error) {
	meta, err := r.ReadMeta()
	if err != nil {
		return "", "", err
	}
	events, err := r.Events()
	if err != nil {
		return "", "", err
	}
	byStep := map[int]Event{}
	for _, e := range events {
		if e.Lane == 0 {
			byStep[e.Step] = e
		}
	}
	if step < 0 || (step > 0 && byStep[step].Seq == 0) {
		return "", "", fmt.Errorf("run %s has no step %d (lane 0 has %d steps)", r.ID, step, len(byStep))
	}
	if step == 0 {
		before = meta.InitialSnapshot
	} else {
		before = byStep[step].SnapshotBefore
	}
	if next, ok := byStep[step+1]; ok {
		after = next.SnapshotBefore
	} else {
		after = meta.FinalSnapshot
	}
	if before == "" || after == "" {
		return "", "", fmt.Errorf("run %s has no snapshots for step %d (recorded with -no-snapshots?)", r.ID, step)
	}
	return before, after, nil
}
