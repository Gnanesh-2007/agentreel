package proxy_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Gnanesh-2007/agentreel/internal/fakellm"
	"github.com/Gnanesh-2007/agentreel/internal/proxy"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
)

type rig struct {
	run   *runstore.Run
	proxy *httptest.Server
	fake  *fakellm.Server
}

func newRig(t *testing.T, delay time.Duration, replies ...string) *rig {
	t.Helper()
	fake := &fakellm.Server{Replies: replies, ChunkDelay: delay}
	up := httptest.NewServer(fake.Handler())
	t.Cleanup(up.Close)

	run, err := runstore.Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := proxy.New(proxy.Config{Run: run, OpenAIUpstream: up.URL, AnthropicUpstream: up.URL})
	if err != nil {
		t.Fatal(err)
	}
	ps := httptest.NewServer(p)
	t.Cleanup(ps.Close)
	return &rig{run: run, proxy: ps, fake: fake}
}

func (r *rig) post(t *testing.T, path, body string, hdr map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", r.proxy.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestRecordsNonStreamingOpenAI(t *testing.T) {
	r := newRig(t, 0, "hello there world")
	status, body := r.post(t, "/v1/chat/completions",
		`{"model":"gpt-x","messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"Authorization": "Bearer sk-SECRET"})
	if status != 200 || !strings.Contains(body, "hello there world") {
		t.Fatalf("client got %d %s", status, body)
	}

	evs, _ := r.run.Events()
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	e := evs[0]
	if e.Step != 1 || e.Lane != 0 || e.Provider != "openai" || e.Streamed {
		t.Errorf("bad event: %+v", e)
	}
	if e.Model != "gpt-x-0001" || e.InputTokens != 10 || e.OutputTokens != 3 {
		t.Errorf("bad usage: model=%q in=%d out=%d", e.Model, e.InputTokens, e.OutputTokens)
	}

	raw, _ := os.ReadFile(filepath.Join(r.run.Dir, e.Cassette))
	if bytes.Contains(raw, []byte("sk-SECRET")) || bytes.Contains(bytes.ToLower(raw), []byte("authorization")) {
		t.Error("credentials leaked into the cassette")
	}
	ex, err := r.run.LoadExchange(e.Cassette)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ex.Request.Body), `"gpt-x"`) || !strings.Contains(string(ex.Response.Body), "hello there world") {
		t.Errorf("cassette missing bodies: %s / %s", ex.Request.Body, ex.Response.Body)
	}
}

func TestRecordsStreamingOpenAIFaithfully(t *testing.T) {
	r := newRig(t, 5*time.Millisecond, "one two three four")
	_, got := r.post(t, "/v1/chat/completions", `{"model":"m","stream":true,"messages":[{"role":"user","content":"x"}]}`, nil)
	if !strings.HasSuffix(got, "data: [DONE]\n\n") {
		t.Fatalf("client did not get full stream: %q", got)
	}

	evs, _ := r.run.Events()
	if len(evs) != 1 || !evs[0].Streamed {
		t.Fatalf("bad events: %+v", evs)
	}
	if evs[0].InputTokens != 10 || evs[0].OutputTokens != 4 {
		t.Errorf("usage from SSE: in=%d out=%d", evs[0].InputTokens, evs[0].OutputTokens)
	}
	ex, _ := r.run.LoadExchange(evs[0].Cassette)
	var replay bytes.Buffer
	for _, c := range ex.Response.Chunks {
		replay.Write(c.Data)
	}
	if replay.String() != got {
		t.Errorf("replayed chunks differ from what the client saw:\n%q\nvs\n%q", replay.String(), got)
	}
	if len(ex.Response.Chunks) < 3 {
		t.Errorf("expected several chunks, got %d", len(ex.Response.Chunks))
	}
}

func TestRecordsAnthropicStreamingUsage(t *testing.T) {
	r := newRig(t, 0, "alpha beta gamma")
	_, got := r.post(t, "/v1/messages",
		`{"model":"claude-x","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"x"}]}`,
		map[string]string{"x-api-key": "sk-ant-SECRET", "anthropic-version": "2023-06-01"})
	if !strings.Contains(got, "message_stop") {
		t.Fatalf("stream incomplete: %q", got)
	}
	evs, _ := r.run.Events()
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	e := evs[0]
	if e.Provider != "anthropic" || e.Model != "claude-x" || e.InputTokens != 10 || e.OutputTokens != 3 {
		t.Errorf("bad event: %+v", e)
	}
	raw, _ := os.ReadFile(filepath.Join(r.run.Dir, e.Cassette))
	if bytes.Contains(raw, []byte("sk-ant-SECRET")) {
		t.Error("api key leaked into the cassette")
	}
}

func TestSequentialCallsAreSteps1ToN(t *testing.T) {
	r := newRig(t, 0, "a", "b", "c")
	for i := 0; i < 3; i++ {
		r.post(t, "/v1/chat/completions", `{"model":"m","messages":[]}`, nil)
	}
	evs, _ := r.run.Events()
	if len(evs) != 3 {
		t.Fatalf("want 3 events, got %d", len(evs))
	}
	for i, e := range evs {
		if e.Step != i+1 || e.Lane != 0 || e.Seq != i+1 {
			t.Errorf("event %d: step=%d lane=%d seq=%d", i, e.Step, e.Lane, e.Seq)
		}
	}
}

func TestOverlappingCallsUseSeparateLanes(t *testing.T) {
	r := newRig(t, 30*time.Millisecond, "one two three four five six")
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.post(t, "/v1/chat/completions", `{"model":"m","stream":true,"messages":[]}`, nil)
		}()
		time.Sleep(20 * time.Millisecond) // make the second call arrive while the first streams
	}
	wg.Wait()
	evs, _ := r.run.Events()
	if len(evs) != 2 {
		t.Fatalf("want 2 events, got %d", len(evs))
	}
	if evs[0].Lane == evs[1].Lane {
		t.Errorf("overlapping calls share lane %d", evs[0].Lane)
	}
	for _, e := range evs {
		if e.Step != 1 {
			t.Errorf("each lane starts at step 1, got %d on lane %d", e.Step, e.Lane)
		}
	}
}

func TestNonGenerationEndpointsPassThroughUnrecorded(t *testing.T) {
	r := newRig(t, 0)
	resp, err := http.Get(r.proxy.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "fake-model") {
		t.Errorf("pass-through failed: %s", b)
	}
	if evs, _ := r.run.Events(); len(evs) != 0 {
		t.Errorf("model listing should not be recorded, got %d events", len(evs))
	}
}

func TestUpstreamDownIsRecordedAs502(t *testing.T) {
	run, _ := runstore.Create(t.TempDir())
	p, _ := proxy.New(proxy.Config{Run: run, OpenAIUpstream: "http://127.0.0.1:1", AnthropicUpstream: "http://127.0.0.1:1"})
	ps := httptest.NewServer(p)
	defer ps.Close()

	resp, err := http.Post(ps.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("want 502, got %d", resp.StatusCode)
	}
	evs, _ := run.Events()
	if len(evs) != 1 || evs[0].Status != 502 || evs[0].Error == "" {
		t.Errorf("bad events: %+v", evs)
	}
}
