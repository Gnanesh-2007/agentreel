package proxy_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"net/http/httptest"

	"github.com/Gnanesh-2007/agentreel/internal/fakellm"
	"github.com/Gnanesh-2007/agentreel/internal/firewall"
	"github.com/Gnanesh-2007/agentreel/internal/pricing"
	"github.com/Gnanesh-2007/agentreel/internal/proxy"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
)

const secretValue = "hunter2hunter2"

func detector(t *testing.T) *firewall.Detector {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("DB_PASSWORD="+secretValue+"\nPORT=8080\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := firewall.New()
	if _, n := d.AddEnvDir(dir); n != 1 {
		t.Fatalf("detector setup: %d secrets", n)
	}
	return d
}

// guardRig is a proxy in front of a fake upstream with a custom config.
func guardRig(t *testing.T, fake *fakellm.Server, mod func(*proxy.Config)) (*rig, *proxy.Proxy) {
	t.Helper()
	up := httptest.NewServer(fake.Handler())
	t.Cleanup(up.Close)
	run, _ := runstore.Create(t.TempDir())
	cfg := proxy.Config{Run: run, OpenAIUpstream: up.URL, AnthropicUpstream: up.URL}
	mod(&cfg)
	p, err := proxy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ps := httptest.NewServer(p)
	t.Cleanup(ps.Close)
	return &rig{run: run, proxy: ps, fake: fake}, p
}

// A price of $1 per token makes costs easy to reason about: the fake bills 10 input tokens
// per message plus one output token per reply word.
var dollarPerToken = &pricing.Table{Fallback: pricing.Price{Input: 1e6, Output: 1e6}}

const oneMsg = `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

func TestSpendCapStopsTheAgent(t *testing.T) {
	fake := &fakellm.Server{Replies: []string{"a b c"}} // $13 per call: 10 in + 3 out
	tripped := make(chan string, 3)
	r, p := guardRig(t, fake, func(c *proxy.Config) {
		c.Prices = dollarPerToken
		c.Budget = &proxy.Budget{MaxUSD: 20, OnTrip: func(msg string) { tripped <- msg }}
	})

	if s, _ := r.post(t, "/v1/chat/completions", oneMsg, nil); s != 200 {
		t.Fatalf("call 1 status %d", s)
	}
	if p.Tripped() != "" {
		t.Fatal("$13 of $20 must not trip the cap")
	}
	if s, _ := r.post(t, "/v1/chat/completions", oneMsg, nil); s != 200 {
		t.Fatalf("call 2 status %d: the call that crosses the cap is still answered", s)
	}
	select {
	case msg := <-tripped:
		if !strings.Contains(msg, "$26") || !strings.Contains(msg, "$20 limit") {
			t.Errorf("trip message = %q", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cap was crossed but OnTrip never ran")
	}

	status, body := r.post(t, "/v1/chat/completions", oneMsg, nil)
	if status != 402 || !strings.Contains(body, "spend cap reached") {
		t.Errorf("after the cap every LLM request must be refused: %d %s", status, body)
	}
	if fake.Calls() != 2 {
		t.Errorf("refused request reached the upstream: %d calls", fake.Calls())
	}
	select {
	case <-tripped:
		t.Error("OnTrip must run only once")
	default:
	}
	if p.Spent() != 26 {
		t.Errorf("spent = %v", p.Spent())
	}
	evs, _ := r.run.Events()
	if len(evs) != 2 || evs[0].CostUSD != 13 || evs[1].CostUSD != 13 {
		t.Errorf("per-step cost not recorded: %+v", evs)
	}
}

func TestNoCapMeansNoLimitButStillCounts(t *testing.T) {
	r, p := guardRig(t, &fakellm.Server{Replies: []string{"a"}}, func(c *proxy.Config) { c.Prices = dollarPerToken })
	for i := 0; i < 3; i++ {
		r.post(t, "/v1/chat/completions", oneMsg, nil)
	}
	if p.Tripped() != "" || p.Spent() != 33 {
		t.Errorf("tripped=%q spent=%v", p.Tripped(), p.Spent())
	}
}

func TestStreamWithoutUsageIsEstimatedNotFree(t *testing.T) {
	fake := &fakellm.Server{Replies: []string{strings.Repeat("word ", 40)}, OmitUsage: true}
	r, _ := guardRig(t, fake, func(c *proxy.Config) { c.Prices = dollarPerToken })
	r.post(t, "/v1/chat/completions", `{"model":"m","stream":true,"messages":[{"role":"user","content":"a prompt that is long enough to count"}]}`, nil)
	evs, _ := r.run.Events()
	if len(evs) != 1 || evs[0].CostUSD <= 0 || !strings.Contains(evs[0].CostNote, "tokens estimated") {
		t.Errorf("a stream with no usage block must not look free: %+v", evs)
	}
}

func TestUnknownModelsAreFlaggedKnownOnesAreNot(t *testing.T) {
	r, _ := guardRig(t, &fakellm.Server{Replies: []string{"ok"}}, func(c *proxy.Config) {}) // built-in prices
	r.post(t, "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, nil)
	r.post(t, "/v1/chat/completions", `{"model":"mystery-model","messages":[{"role":"user","content":"hi"}]}`, nil)
	evs, _ := r.run.Events()
	if evs[0].CostNote != "" || evs[0].CostUSD <= 0 {
		t.Errorf("known model: %+v", evs[0])
	}
	if !strings.Contains(evs[1].CostNote, "fallback price") || evs[1].CostUSD <= evs[0].CostUSD {
		t.Errorf("unknown model must use the (higher) fallback and say so: %+v", evs[1])
	}
}

func TestFirewallBlocksSecretsAndKeepsThemOutOfTheCassette(t *testing.T) {
	fake := &fakellm.Server{Replies: []string{"ok"}}
	r, p := guardRig(t, fake, func(c *proxy.Config) { c.Guard, c.GuardMode = detector(t), "block" })

	status, body := r.post(t, "/v1/chat/completions",
		`{"model":"m","messages":[{"role":"user","content":"here is my .env: DB_PASSWORD=`+secretValue+`"}]}`,
		map[string]string{"Authorization": "Bearer sk-ant-api03-FAKEFAKEFAKEFAKEFAKEFAKE"})
	if status != 403 || !strings.Contains(body, "DB_PASSWORD") {
		t.Errorf("want 403 naming the secret's variable, got %d %s", status, body)
	}
	if strings.Contains(body, secretValue) {
		t.Error("the error message must not repeat the secret")
	}
	if fake.Calls() != 0 {
		t.Error("a blocked request must not reach the upstream")
	}
	if p.Blocked() != 1 {
		t.Errorf("blocked = %d", p.Blocked())
	}

	evs, _ := r.run.Events()
	if len(evs) != 1 || evs[0].Origin != "blocked" || evs[0].Status != 403 || len(evs[0].Findings) != 1 {
		t.Fatalf("event: %+v", evs)
	}
	if strings.Contains(evs[0].Findings[0], secretValue) {
		t.Errorf("finding leaks the secret: %q", evs[0].Findings[0])
	}
	assertNoSecretOnDisk(t, r.run.Dir)

	// The agent's own API key travels in a header, which is never scanned, and a clean prompt passes.
	status, _ = r.post(t, "/v1/chat/completions", oneMsg,
		map[string]string{"Authorization": "Bearer sk-ant-api03-FAKEFAKEFAKEFAKEFAKEFAKE"})
	if status != 200 {
		t.Errorf("clean request with an API key header was refused: %d", status)
	}
}

func assertNoSecretOnDisk(t *testing.T, dir string) {
	t.Helper()
	filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, _ := os.ReadFile(path); strings.Contains(string(b), secretValue) {
				t.Errorf("secret found on disk in %s", path)
			}
		}
		return nil
	})
}

func TestFirewallScansTheURLToo(t *testing.T) {
	fake := &fakellm.Server{Replies: []string{"ok"}}
	r, _ := guardRig(t, fake, func(c *proxy.Config) { c.Guard, c.GuardMode = detector(t), "block" })
	status, _ := r.post(t, "/v1/chat/completions?api-version="+secretValue, oneMsg, nil)
	if status != 403 || fake.Calls() != 0 {
		t.Errorf("secret in the query string: status %d, upstream calls %d", status, fake.Calls())
	}
	assertNoSecretOnDisk(t, r.run.Dir)
}

func TestWarnModeForwardsButStillRedactsTheRecording(t *testing.T) {
	fake := &fakellm.Server{Replies: []string{"ok"}}
	r, p := guardRig(t, fake, func(c *proxy.Config) { c.Guard, c.GuardMode = detector(t), "warn" })
	status, _ := r.post(t, "/v1/chat/completions",
		`{"model":"m","messages":[{"role":"user","content":"pw `+secretValue+`"}]}`, nil)
	if status != 200 || fake.Calls() != 1 || p.Blocked() != 0 {
		t.Errorf("warn mode must let the request through: status %d, calls %d, blocked %d", status, fake.Calls(), p.Blocked())
	}
	evs, _ := r.run.Events()
	if len(evs[0].Findings) != 1 {
		t.Errorf("warn mode should still report: %+v", evs[0])
	}
	assertNoSecretOnDisk(t, r.run.Dir)
	ex, _ := r.run.LoadExchange(evs[0].Cassette)
	if !strings.Contains(string(ex.Request.Body), "[REDACTED:DB_PASSWORD]") {
		t.Errorf("recorded request should show the redaction marker: %s", ex.Request.Body)
	}
}

func TestForkMatchesRecordingsThatWereRedacted(t *testing.T) {
	det := detector(t)
	step1 := `{"model":"gpt-x","messages":[{"role":"user","content":"deploy with ` + secretValue + `"}]}`
	step2 := `{"model":"gpt-x","messages":[{"role":"user","content":"again"}]}`

	src, _ := guardRig(t, &fakellm.Server{Replies: []string{"recorded one", "recorded two"}},
		func(c *proxy.Config) { c.Guard, c.GuardMode = det, "warn" })
	src.post(t, "/v1/chat/completions", step1, nil)
	src.post(t, "/v1/chat/completions", step2, nil)
	assertNoSecretOnDisk(t, src.run.Dir)

	// The replaying agent still sends the real secret; the recording holds [REDACTED:...].
	fakeLive := &fakellm.Server{Replies: []string{"LIVE"}}
	fork, fp := guardRig(t, fakeLive, func(c *proxy.Config) {
		c.Guard, c.GuardMode = det, "warn"
		c.Fork = &proxy.ForkConfig{
			Source: src.run, ForkStep: 2,
			Redact: func(b []byte) []byte { out, _ := det.RedactJSON(b); return out },
		}
	})
	_, got1 := fork.post(t, "/v1/chat/completions", step1, nil)
	if fp.Fatal() != "" {
		t.Fatalf("a redacted recording must still match the live request: %s", fp.Fatal())
	}
	if !strings.Contains(got1, "recorded one") || fakeLive.Calls() != 0 {
		t.Errorf("step 1 should replay from the recording: calls=%d body=%s", fakeLive.Calls(), got1)
	}
	_, got2 := fork.post(t, "/v1/chat/completions", step2, nil)
	if !strings.Contains(got2, "LIVE") || fakeLive.Calls() != 1 {
		t.Errorf("fork step goes live: calls=%d body=%s", fakeLive.Calls(), got2)
	}
	assertNoSecretOnDisk(t, fork.run.Dir)
}
