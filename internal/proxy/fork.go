package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Gnanesh-2007/agentreel/internal/override"
	"github.com/Gnanesh-2007/agentreel/internal/replay"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
)

// ForkConfig turns the proxy into a replayer: lane-0 steps 1..ForkStep-1 are answered from the
// Source run's cassette (no upstream call, no cost), step ForkStep is sent live with the
// overrides applied, and everything after that is live.
type ForkConfig struct {
	Source     *runstore.Run
	ForkStep   int
	Overrides  override.Options
	OnDiverge  string // "fail" (default) or "live"
	Realtime   bool   // replay SSE chunks with their original timing instead of back to back
	Normalizer *replay.Normalizer
	// RecordedNormalizer normalizes the recorded side when the run was recorded somewhere else
	// (an imported bundle): its prompts contain the original machine's workspace path.
	// Nil means the same Normalizer for both sides.
	RecordedNormalizer *replay.Normalizer
	// Redact is applied to the live request before matching it with the recording, because
	// recordings store requests with their secrets redacted.
	Redact func([]byte) []byte

	// Restore puts the workspace back to a snapshot and returns the paths it changed. It is
	// called when the disk state at the fork step differs from what was recorded.
	Restore func(snapshotID string) ([]string, error)
}

func (p *Proxy) initFork() error {
	f := p.fork
	if f.Normalizer == nil {
		f.Normalizer = &replay.Normalizer{}
	}
	if f.OnDiverge == "" {
		f.OnDiverge = "fail"
	}
	events, err := f.Source.Events()
	if err != nil {
		return err
	}
	p.srcEvents = map[int]runstore.Event{}
	for _, e := range events {
		if e.Lane == 0 {
			p.srcEvents[e.Step] = e
		}
	}
	if _, ok := p.srcEvents[f.ForkStep]; !ok {
		return fmt.Errorf("run %s has no step %d to fork from (it has %d steps)", f.Source.ID, f.ForkStep, len(p.srcEvents))
	}
	return nil
}

// Fatal returns the first replay-level failure (divergence, bad override), or "".
func (p *Proxy) Fatal() string {
	p.fatalMu.Lock()
	defer p.fatalMu.Unlock()
	return p.fatal
}

// Diverged reports whether replay switched to live early because the agent's requests no
// longer matched the recording (only with OnDiverge "live").
func (p *Proxy) Diverged() bool { return p.diverged.Load() }

func (p *Proxy) setFatal(msg string) {
	p.fatalMu.Lock()
	if p.fatal == "" {
		p.fatal = msg
	}
	p.fatalMu.Unlock()
}

// handleFork decides what happens to one request. It returns true when it already answered
// the client; false means "forward upstream" (possibly with a rewritten body).
func (p *Proxy) handleFork(w http.ResponseWriter, r *http.Request, c *call) bool {
	f := p.fork
	switch {
	case c.lane != 0:
		// Overlapping calls can't be matched to the recording reliably; send them live.
		c.origin = "live"
		return p.rewrite(w, r, c, false)
	case p.diverged.Load() || c.step > f.ForkStep:
		c.origin = "live"
		return p.rewrite(w, r, c, false)
	case c.step == f.ForkStep:
		p.checkDrift(c)
		c.origin = "forked"
		return p.rewrite(w, r, c, true)
	}
	return p.replayStep(w, r, c)
}

// checkDrift compares the disk the agent produced while replaying with the recorded disk at
// the fork step. If they differ (non-deterministic tools, clocks, network), restore the recording.
func (p *Proxy) checkDrift(c *call) {
	f := p.fork
	want := p.srcEvents[f.ForkStep].SnapshotBefore
	if want == "" || c.snapBefore == "" || c.snapBefore == want || f.Restore == nil {
		return
	}
	files, err := f.Restore(want)
	if err != nil {
		p.cfg.Logf("agentreel: restoring recorded disk state for step %d failed: %v", c.step, err)
		return
	}
	c.drift = files
	c.snapBefore = want
	p.cfg.Logf("agentreel: disk drifted from the recording before step %d; restored %d file(s)", c.step, len(files))
}

// rewrite applies the overrides to a live request.
func (p *Proxy) rewrite(w http.ResponseWriter, r *http.Request, c *call, forkStep bool) bool {
	o := p.fork.Overrides
	desc := o.Describe(forkStep)
	if desc == "" {
		return false
	}
	out, err := override.Apply(c.kind, c.reqBody, o, forkStep)
	if err != nil {
		msg := fmt.Sprintf("step %d: %v", c.step, err)
		p.setFatal(msg)
		p.failCall(w, c, http.StatusUnprocessableEntity, msg)
		return true
	}
	c.override = desc
	c.reqBody = out
	c.req.Body, c.req.BodyRaw = nil, nil
	setBody(&c.req.Body, &c.req.BodyRaw, out)
	r.Body = nopCloser(out)
	r.ContentLength = int64(len(out))
	r.Header.Del("Content-Length")
	return false
}

func (p *Proxy) replayStep(w http.ResponseWriter, r *http.Request, c *call) bool {
	f := p.fork
	src := p.srcEvents[c.step]
	ex, err := f.Source.LoadExchange(src.Cassette)
	if err != nil {
		msg := fmt.Sprintf("step %d: cannot read recording: %v", c.step, err)
		p.setFatal(msg)
		p.failCall(w, c, http.StatusInternalServerError, msg)
		return true
	}

	recNorm := f.RecordedNormalizer
	if recNorm == nil {
		recNorm = f.Normalizer
	}
	wantKey, wantNorm, werr := recNorm.Key(requestBody(ex.Request))
	got := c.reqBody
	if f.Redact != nil {
		got = f.Redact(got)
	}
	gotKey, gotNorm, gerr := f.Normalizer.Key(got)
	if werr != nil || gerr != nil || wantKey != gotKey {
		detail := "request is not valid JSON"
		if werr == nil && gerr == nil {
			detail = replay.FirstDiff(wantNorm, gotNorm)
		}
		msg := fmt.Sprintf("step %d no longer matches the recording %s", c.step, detail)
		if f.OnDiverge == "live" {
			p.diverged.Store(true)
			p.cfg.Logf("agentreel: %s; going live from this step", msg)
			c.origin = "live"
			c.override = "diverged from recording"
			return false
		}
		p.setFatal(msg)
		p.failCall(w, c, http.StatusConflict, msg+" (use --on-diverge live to continue live instead of failing)")
		return true
	}

	p.serveRecorded(w, c, ex)
	return true
}

func (p *Proxy) serveRecorded(w http.ResponseWriter, c *call, ex *runstore.Exchange) {
	h := w.Header()
	for k, vs := range ex.Response.Headers {
		switch http.CanonicalHeaderKey(k) {
		case "Content-Length", "Transfer-Encoding", "Connection", "Content-Encoding":
			continue
		}
		h[k] = append([]string(nil), vs...)
	}
	w.WriteHeader(ex.Response.Status)

	var body []byte
	if ex.Response.Streamed {
		flusher, _ := w.(http.Flusher)
		var prev int64
		for _, ch := range ex.Response.Chunks {
			if p.fork.Realtime && ch.DtMs > prev {
				time.Sleep(time.Duration(ch.DtMs-prev) * time.Millisecond)
			}
			prev = ch.DtMs
			_, _ = w.Write(ch.Data)
			if flusher != nil {
				flusher.Flush()
			}
			body = append(body, ch.Data...)
		}
	} else {
		body = responseBody(ex.Response)
		_, _ = w.Write(body)
	}
	c.origin = "replayed"
	p.finish(c, ex.Response.Status, ex.Response.Headers, ex.Response.Streamed, body, ex.Response.Chunks, nil)
}

// failCall answers the agent with a JSON error and records the failed exchange.
func (p *Proxy) failCall(w http.ResponseWriter, c *call, status int, msg string) {
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"type": "agentreel_error", "message": "agentreel: " + msg}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
	if c.origin == "" {
		c.origin = "failed"
	}
	p.finish(c, status, map[string][]string{"Content-Type": {"application/json"}}, false, body, nil, errors.New(msg))
}

func requestBody(r runstore.Request) []byte {
	if len(r.Body) > 0 {
		return r.Body
	}
	return r.BodyRaw
}

func responseBody(r runstore.Response) []byte {
	if len(r.Body) > 0 {
		return r.Body
	}
	return r.BodyRaw
}
