package proxy_test

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Gnanesh-2007/agentreel/internal/fakellm"
	"github.com/Gnanesh-2007/agentreel/internal/override"
	"github.com/Gnanesh-2007/agentreel/internal/proxy"
	"github.com/Gnanesh-2007/agentreel/internal/replay"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
)

// stepBody builds the request an agent would send at step n: the conversation so far plus a
// volatile timestamp, which differs between recording and replay and must be normalized away.
func stepBody(n int, stamp string, stream bool) string {
	var msgs []string
	for i := 1; i <= n; i++ {
		msgs = append(msgs, fmt.Sprintf(`{"role":"user","content":"task part %d (now %s)"}`, i, stamp))
	}
	return fmt.Sprintf(`{"model":"gpt-x","stream":%v,"messages":[%s]}`, stream, strings.Join(msgs, ","))
}

// record runs three steps (the second one streamed) against a fresh fake and returns the run.
func record(t *testing.T, snaps ...string) *runstore.Run {
	t.Helper()
	var snapFn func() (string, error)
	if len(snaps) > 0 {
		i := 0
		snapFn = func() (string, error) { s := snaps[i]; i++; return s, nil }
	}
	fake := &fakellm.Server{Replies: []string{"first answer", "second answer here", "third answer"}}
	up := httptest.NewServer(fake.Handler())
	t.Cleanup(up.Close)
	run, _ := runstore.Create(t.TempDir())
	p, err := proxy.New(proxy.Config{Run: run, OpenAIUpstream: up.URL, AnthropicUpstream: up.URL, Snapshot: snapFn})
	if err != nil {
		t.Fatal(err)
	}
	ps := httptest.NewServer(p)
	defer ps.Close()
	r := &rig{run: run, proxy: ps, fake: fake}
	r.post(t, "/v1/chat/completions", stepBody(1, "2026-01-01T10:00:00Z", false), nil)
	r.post(t, "/v1/chat/completions", stepBody(2, "2026-01-01T10:00:05Z", true), nil)
	r.post(t, "/v1/chat/completions", stepBody(3, "2026-01-01T10:00:09Z", false), nil)
	return run
}

type forkRig struct {
	*rig
	p *proxy.Proxy
}

func newForkRig(t *testing.T, fc proxy.ForkConfig, snap func() (string, error), liveReplies ...string) *forkRig {
	t.Helper()
	fake := &fakellm.Server{Replies: liveReplies}
	up := httptest.NewServer(fake.Handler())
	t.Cleanup(up.Close)
	run, _ := runstore.Create(t.TempDir())
	p, err := proxy.New(proxy.Config{Run: run, OpenAIUpstream: up.URL, AnthropicUpstream: up.URL, Fork: &fc, Snapshot: snap})
	if err != nil {
		t.Fatal(err)
	}
	ps := httptest.NewServer(p)
	t.Cleanup(ps.Close)
	return &forkRig{rig: &rig{run: run, proxy: ps, fake: fake}, p: p}
}

func TestForkReplaysThenGoesLive(t *testing.T) {
	src := record(t)
	srcEvents, _ := src.Events()
	var recorded1, recorded2 string
	for _, e := range srcEvents {
		ex, _ := src.LoadExchange(e.Cassette)
		switch e.Step {
		case 1:
			recorded1 = string(ex.Response.Body)
		case 2:
			for _, c := range ex.Response.Chunks {
				recorded2 += string(c.Data)
			}
		}
	}

	r := newForkRig(t, proxy.ForkConfig{Source: src, ForkStep: 3, Overrides: override.Options{Model: "swapped"}}, nil, "LIVE answer")

	// Same conversation, different timestamps: must still match the recording.
	start := time.Now()
	_, got1 := r.post(t, "/v1/chat/completions", stepBody(1, "2027-05-05T01:02:03Z", false), nil)
	_, got2 := r.post(t, "/v1/chat/completions", stepBody(2, "2027-05-05T01:02:09Z", true), nil)
	replayTime := time.Since(start)

	if got1 != recorded1 {
		t.Errorf("step 1 not replayed byte-for-byte:\n%s\nvs\n%s", got1, recorded1)
	}
	if got2 != recorded2 {
		t.Errorf("step 2 stream not replayed byte-for-byte:\n%q\nvs\n%q", got2, recorded2)
	}
	if r.fake.Calls() != 0 {
		t.Fatalf("replayed steps must not reach the upstream, got %d calls", r.fake.Calls())
	}
	if replayTime > 500*time.Millisecond {
		t.Errorf("replay of two steps took %v", replayTime)
	}

	_, got3 := r.post(t, "/v1/chat/completions", stepBody(3, "2027-05-05T01:02:20Z", false), nil)
	if !strings.Contains(got3, "LIVE answer") || r.fake.Calls() != 1 {
		t.Errorf("fork step should go live: calls=%d body=%s", r.fake.Calls(), got3)
	}

	evs, _ := r.run.Events()
	if len(evs) != 3 {
		t.Fatalf("want 3 events, got %d", len(evs))
	}
	want := []string{"replayed", "replayed", "forked"}
	for i, e := range evs {
		if e.Origin != want[i] {
			t.Errorf("event %d origin = %q, want %q", i, e.Origin, want[i])
		}
	}
	if evs[0].InputTokens != 10 || evs[0].Model != "gpt-x-0001" {
		t.Errorf("replayed event should carry the recorded usage: %+v", evs[0])
	}
	if evs[2].Model != "swapped-0001" || evs[2].Override != "model=swapped" {
		t.Errorf("model override not applied to the live step: %+v", evs[2])
	}
	live, _ := r.run.LoadExchange(evs[2].Cassette)
	var sent struct{ Model string }
	if err := json.Unmarshal(live.Request.Body, &sent); err != nil || sent.Model != "swapped" {
		t.Errorf("recorded live request should be the rewritten one: %s", live.Request.Body)
	}
	if r.p.Fatal() != "" || r.p.Diverged() {
		t.Errorf("unexpected fatal/diverged: %q %v", r.p.Fatal(), r.p.Diverged())
	}
}

func TestForkReplaysARecordingMadeOnAnotherMachine(t *testing.T) {
	// Recorded where the workspace was C:\Users\alice\proj.
	fake := &fakellm.Server{Replies: []string{"recorded"}}
	up := httptest.NewServer(fake.Handler())
	t.Cleanup(up.Close)
	srcRun, _ := runstore.Create(t.TempDir())
	sp, _ := proxy.New(proxy.Config{Run: srcRun, OpenAIUpstream: up.URL, AnthropicUpstream: up.URL})
	sps := httptest.NewServer(sp)
	t.Cleanup(sps.Close)
	body := func(ws string) string {
		return `{"model":"m","messages":[{"role":"user","content":"cwd=` + strings.ReplaceAll(ws, `\`, `\\`) + `\\src"}]}`
	}
	(&rig{run: srcRun, proxy: sps, fake: fake}).post(t, "/v1/chat/completions", body(`C:\Users\alice\proj`), nil)
	srcRun2 := srcRun
	// A second step so that step 1 is replayed and step 2 is the fork step.
	(&rig{run: srcRun2, proxy: sps, fake: fake}).post(t, "/v1/chat/completions", `{"model":"m","messages":[]}`, nil)

	// Replayed on a machine where the same project lives in /home/bob/work.
	live := &fakellm.Server{Replies: []string{"LIVE"}}
	mk := func(recorded *replay.Normalizer) (*forkRig, *fakellm.Server) {
		r := newForkRig(t, proxy.ForkConfig{
			Source: srcRun, ForkStep: 2,
			Normalizer:         &replay.Normalizer{WorkspacePaths: []string{"/home/bob/work"}},
			RecordedNormalizer: recorded,
		}, nil, "LIVE")
		return r, live
	}

	r, _ := mk(&replay.Normalizer{WorkspacePaths: []string{`C:\Users\alice\proj`}})
	_, got := r.post(t, "/v1/chat/completions", body("/home/bob/work"), nil)
	if r.p.Fatal() != "" || !strings.Contains(got, "recorded") || r.fake.Calls() != 0 {
		t.Errorf("same prompt on another machine must match: fatal=%q calls=%d body=%s", r.p.Fatal(), r.fake.Calls(), got)
	}

	// Without telling it where the recording came from, the paths differ and replay must refuse.
	r2, _ := mk(nil)
	status, _ := r2.post(t, "/v1/chat/completions", body("/home/bob/work"), nil)
	if status != 409 {
		t.Errorf("want a divergence (409) without the recorded paths, got %d", status)
	}
}

func TestForkFailsLoudlyOnDivergence(t *testing.T) {
	src := record(t)
	r := newForkRig(t, proxy.ForkConfig{Source: src, ForkStep: 3}, nil, "LIVE")

	// The agent was edited: step 1 now asks something else.
	status, body := r.post(t, "/v1/chat/completions",
		`{"model":"gpt-x","messages":[{"role":"user","content":"a different task"}]}`, nil)
	if status != 409 {
		t.Errorf("want 409, got %d: %s", status, body)
	}
	if r.fake.Calls() != 0 {
		t.Error("a diverged request must not be sent upstream in fail mode")
	}
	f := r.p.Fatal()
	if !strings.Contains(f, "step 1 no longer matches") || !strings.Contains(f, "$.messages[0].content") {
		t.Errorf("fatal message should say where it diverged: %q", f)
	}
}

func TestForkOnDivergeLiveSwitchesToLive(t *testing.T) {
	src := record(t)
	r := newForkRig(t, proxy.ForkConfig{Source: src, ForkStep: 3, OnDiverge: "live"}, nil, "live-1", "live-2")

	r.post(t, "/v1/chat/completions", `{"model":"gpt-x","messages":[{"role":"user","content":"changed"}]}`, nil)
	// Step 2 would match the recording, but once diverged everything stays live.
	r.post(t, "/v1/chat/completions", stepBody(2, "2026-01-01T10:00:05Z", true), nil)

	if r.fake.Calls() != 2 || !r.p.Diverged() {
		t.Errorf("want 2 live calls after divergence, got %d (diverged=%v)", r.fake.Calls(), r.p.Diverged())
	}
	if r.p.Fatal() != "" {
		t.Errorf("live mode is not a failure: %q", r.p.Fatal())
	}
}

func TestForkRestoresRecordedDiskOnDrift(t *testing.T) {
	src := record(t, "S1", "S2", "S3")
	var restored []string
	snaps := []string{"X1", "X2", "X3"}
	i := 0
	snapFn := func() (string, error) { s := snaps[i]; i++; return s, nil }
	fc := proxy.ForkConfig{Source: src, ForkStep: 3, Restore: func(id string) ([]string, error) {
		restored = append(restored, id)
		return []string{"changed.txt"}, nil
	}}
	r := newForkRig(t, fc, snapFn, "LIVE")

	r.post(t, "/v1/chat/completions", stepBody(1, "t", false), nil)
	r.post(t, "/v1/chat/completions", stepBody(2, "t", true), nil)
	if len(restored) != 0 {
		t.Fatalf("restore must wait for the fork step, got %v", restored)
	}
	r.post(t, "/v1/chat/completions", stepBody(3, "t", false), nil)

	if len(restored) != 1 || restored[0] != "S3" {
		t.Errorf("want one restore to the recorded step-3 snapshot S3, got %v", restored)
	}
	evs, _ := r.run.Events()
	if len(evs[2].Drift) != 1 || evs[2].Drift[0] != "changed.txt" || evs[2].SnapshotBefore != "S3" {
		t.Errorf("drift not recorded on the fork step: %+v", evs[2])
	}
}

func TestForkNoDriftNoRestore(t *testing.T) {
	src := record(t, "S1", "S2", "S3")
	snaps := []string{"S1", "S2", "S3"} // identical disk states
	i := 0
	called := false
	fc := proxy.ForkConfig{Source: src, ForkStep: 3, Restore: func(string) ([]string, error) { called = true; return nil, nil }}
	r := newForkRig(t, fc, func() (string, error) { s := snaps[i]; i++; return s, nil }, "LIVE")
	for n := 1; n <= 3; n++ {
		r.post(t, "/v1/chat/completions", stepBody(n, "t", n == 2), nil)
	}
	if called {
		t.Error("restore must not run when the disk matches the recording")
	}
}

func TestForkOverrideThatCannotApplyIsReported(t *testing.T) {
	src := record(t)
	fc := proxy.ForkConfig{Source: src, ForkStep: 1, Overrides: override.Options{InjectError: "boom"}}
	r := newForkRig(t, fc, nil, "LIVE")
	status, _ := r.post(t, "/v1/chat/completions", stepBody(1, "t", false), nil)
	if status != 422 || !strings.Contains(r.p.Fatal(), "no tool result") || r.fake.Calls() != 0 {
		t.Errorf("status=%d fatal=%q calls=%d", status, r.p.Fatal(), r.fake.Calls())
	}
}

func TestForkRejectsStepThatDoesNotExist(t *testing.T) {
	src := record(t)
	run, _ := runstore.Create(t.TempDir())
	_, err := proxy.New(proxy.Config{
		Run: run, OpenAIUpstream: "http://x", AnthropicUpstream: "http://x",
		Fork: &proxy.ForkConfig{Source: src, ForkStep: 9, Normalizer: &replay.Normalizer{}},
	})
	if err == nil || !strings.Contains(err.Error(), "no step 9") {
		t.Errorf("err = %v", err)
	}
}
