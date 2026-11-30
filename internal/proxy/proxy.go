// Package proxy is the recording reverse proxy that sits between an agent and its LLM provider.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Gnanesh-2007/agentreel/internal/firewall"
	"github.com/Gnanesh-2007/agentreel/internal/pricing"
	"github.com/Gnanesh-2007/agentreel/internal/provider"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
)

type Config struct {
	Run               *runstore.Run
	OpenAIUpstream    string // e.g. https://api.openai.com
	AnthropicUpstream string // e.g. https://api.anthropic.com
	// Snapshot, if set, is called when an LLM request arrives, before it is forwarded, and
	// returns the workspace snapshot id for "state before this step". Errors are logged, not fatal.
	Snapshot func() (string, error)
	// Fork, if set, makes the proxy serve steps before ForkStep from a recorded run instead of
	// calling the upstream, then go live. See fork.go.
	Fork *ForkConfig
	// Prices converts tokens to dollars (default: the built-in approximate table).
	Prices *pricing.Table
	// Budget, if set, is the hard spend cap.
	Budget *Budget
	// Guard, if set, scans outgoing requests for secrets. GuardMode is "block" (refuse the
	// request) or "warn" (let it through, log it). The cassette is redacted in both modes.
	Guard     *firewall.Detector
	GuardMode string
	Logf      func(format string, args ...any)
}

type Proxy struct {
	cfg       Config
	openai    *httputil.ReverseProxy
	anthropic *httputil.ReverseProxy

	mu       sync.Mutex
	laneBusy []bool
	laneStep []int

	// fork state (nil/zero when not forking)
	fork      *ForkConfig
	srcEvents map[int]runstore.Event // source run, lane 0, by step
	diverged  atomic.Bool
	fatalMu   sync.Mutex
	fatal     string
	blocked   int // guarded by fatalMu

	bs budgetState
}

type ctxKey struct{}

// call is the per-request state shared between ServeHTTP, ModifyResponse and the error handler.
type call struct {
	seq, step, lane int
	kind            provider.Kind
	start           time.Time
	req             runstore.Request
	reqBody         []byte
	snapBefore      string
	origin          string // "", "replayed", "forked", "live" (only set when forking)
	override        string
	drift           []string
	findings        []string
	done            sync.Once
}

func New(cfg Config) (*Proxy, error) {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.Prices == nil {
		cfg.Prices = pricing.Default()
	}
	p := &Proxy{cfg: cfg, fork: cfg.Fork}
	p.bs.warned = map[string]bool{}
	if cfg.Fork != nil {
		if err := p.initFork(); err != nil {
			return nil, err
		}
	}
	var err error
	if p.openai, err = p.newReverseProxy(cfg.OpenAIUpstream); err != nil {
		return nil, fmt.Errorf("openai upstream: %w", err)
	}
	if p.anthropic, err = p.newReverseProxy(cfg.AnthropicUpstream); err != nil {
		return nil, fmt.Errorf("anthropic upstream: %w", err)
	}
	return p, nil
}

func (p *Proxy) newReverseProxy(upstream string) (*httputil.ReverseProxy, error) {
	target, err := url.Parse(upstream)
	if err != nil || target.Scheme == "" || target.Host == "" {
		return nil, fmt.Errorf("invalid upstream URL %q", upstream)
	}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// Ask for an uncompressed body so what we record is what we can read.
			pr.Out.Header.Set("Accept-Encoding", "identity")
		},
		FlushInterval:  -1, // flush every write: SSE must not be buffered
		ModifyResponse: p.modifyResponse,
		ErrorHandler:   p.errorHandler,
	}, nil
}

func (p *Proxy) pick(r *http.Request, kind provider.Kind) *httputil.ReverseProxy {
	if kind == provider.Anthropic || r.Header.Get("anthropic-version") != "" {
		return p.anthropic
	}
	return p.openai
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	kind, record := provider.Detect(r.Method, r.URL.Path)
	rp := p.pick(r, kind)
	if !record {
		rp.ServeHTTP(w, r)
		return
	}

	if msg := p.Tripped(); msg != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = fmt.Fprintf(w, `{"error":{"type":"agentreel_budget","message":"agentreel: %s"}}`, msg)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "agentreel: reading request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))

	c := &call{kind: kind, start: time.Now(), reqBody: body}
	c.seq, c.lane, c.step = p.acquire()
	if p.cfg.Snapshot != nil {
		id, err := p.cfg.Snapshot()
		if err != nil {
			p.cfg.Logf("agentreel: snapshot before step %d failed: %v", c.step, err)
		}
		c.snapBefore = id
	}
	c.req = runstore.Request{
		Method:  r.Method,
		Path:    r.URL.Path,
		Query:   r.URL.RawQuery,
		Headers: scrubHeaders(r.Header),
	}
	setBody(&c.req.Body, &c.req.BodyRaw, body)

	if p.fork != nil && p.handleFork(w, r, c) {
		return // answered from the recording (or failed); nothing goes upstream
	}
	if p.guard(w, c) {
		return // blocked: nothing goes upstream
	}
	rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, c)))
}

// acquire assigns the arrival number, and the lowest free lane with its next step number.
// Sequential calls all land on lane 0; overlapping calls (fan-out, subagents) spill to lane 1, 2, ...
func (p *Proxy) acquire() (seq, lane, step int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seq = p.cfg.Run.NextSeq()
	for lane = 0; lane < len(p.laneBusy) && p.laneBusy[lane]; lane++ {
	}
	if lane == len(p.laneBusy) {
		p.laneBusy = append(p.laneBusy, false)
		p.laneStep = append(p.laneStep, 0)
	}
	p.laneBusy[lane] = true
	p.laneStep[lane]++
	return seq, lane, p.laneStep[lane]
}

func (p *Proxy) release(lane int) {
	p.mu.Lock()
	p.laneBusy[lane] = false
	p.mu.Unlock()
}

func (p *Proxy) modifyResponse(resp *http.Response) error {
	c, _ := resp.Request.Context().Value(ctxKey{}).(*call)
	if c == nil {
		return nil
	}
	streamed := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	status, hdr := resp.StatusCode, scrubHeaders(resp.Header)
	resp.Body = &recorder{
		rc:       resp.Body,
		streamed: streamed,
		start:    time.Now(),
		onDone: func(body []byte, chunks []runstore.Chunk, err error) {
			p.finish(c, status, hdr, streamed, body, chunks, err)
		},
	}
	return nil
}

func (p *Proxy) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	if c, _ := r.Context().Value(ctxKey{}).(*call); c != nil {
		msg := []byte("agentreel: upstream error: " + err.Error())
		p.finish(c, http.StatusBadGateway, nil, false, msg, nil, err)
	}
	http.Error(w, "agentreel: upstream error: "+err.Error(), http.StatusBadGateway)
}

// finish writes the cassette file and the event line. It runs at most once per call.
func (p *Proxy) finish(c *call, status int, hdr map[string][]string, streamed bool, body []byte, chunks []runstore.Chunk, callErr error) {
	c.done.Do(func() {
		defer p.release(c.lane)

		ex := &runstore.Exchange{
			Request:  c.req,
			Response: runstore.Response{Status: status, Headers: hdr, Streamed: streamed, Chunks: chunks},
		}
		if !streamed {
			setBody(&ex.Response.Body, &ex.Response.BodyRaw, body)
		}
		u := provider.Extract(c.reqBody, body, streamed)
		usd, costNote := p.cost(c, u, status, streamed, body)
		p.redactRequest(&ex.Request, c)

		rel, err := p.cfg.Run.WriteExchange(c.seq, ex)
		if err != nil {
			p.cfg.Logf("agentreel: writing cassette: %v", err)
			return
		}
		ev := runstore.Event{
			Seq: c.seq, Step: c.step, Lane: c.lane, Type: "llm_exchange",
			Provider: string(c.kind), Model: u.Model,
			Method: c.req.Method, Path: c.req.Path,
			Status: status, Streamed: streamed,
			InputTokens: u.Input, OutputTokens: u.Output,
			StartedAt: c.start, DurationMs: time.Since(c.start).Milliseconds(),
			Cassette: rel, SnapshotBefore: c.snapBefore,
			Origin: c.origin, Override: c.override, Drift: c.drift,
			CostUSD: usd, CostNote: costNote, Findings: c.findings,
		}
		if callErr != nil {
			ev.Error = callErr.Error()
		}
		if err := p.cfg.Run.AppendEvent(ev); err != nil {
			p.cfg.Logf("agentreel: writing event: %v", err)
		}
		p.charge(usd)
	})
}

// recorder tees an upstream body: bytes go to the client unchanged and into our buffers.
type recorder struct {
	rc       io.ReadCloser
	streamed bool
	start    time.Time
	onDone   func(body []byte, chunks []runstore.Chunk, err error)

	buf    bytes.Buffer
	chunks []runstore.Chunk
	err    error
	fin    sync.Once
}

func (r *recorder) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if n > 0 {
		r.buf.Write(p[:n])
		if r.streamed {
			r.chunks = append(r.chunks, runstore.Chunk{
				DtMs: time.Since(r.start).Milliseconds(),
				Data: append([]byte(nil), p[:n]...),
			})
		}
	}
	if err != nil {
		if !errors.Is(err, io.EOF) {
			r.err = err
		}
		r.finish()
	}
	return n, err
}

func (r *recorder) Close() error {
	err := r.rc.Close()
	// If EOF was already seen this is a no-op; otherwise the client went away or the proxy aborted.
	r.finishIncomplete()
	return err
}

func (r *recorder) finish() {
	r.fin.Do(func() { r.onDone(r.buf.Bytes(), r.chunks, r.err) })
}

func (r *recorder) finishIncomplete() {
	r.fin.Do(func() {
		r.onDone(r.buf.Bytes(), r.chunks, errors.New("response not fully read (client disconnected?)"))
	})
}

// Headers that carry credentials are never written to disk.
var secretHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"x-api-key":           true,
	"api-key":             true,
	"cookie":              true,
	"set-cookie":          true,
}

func scrubHeaders(h http.Header) map[string][]string {
	out := make(map[string][]string, len(h))
	for k, v := range h {
		if secretHeaders[strings.ToLower(k)] {
			continue
		}
		out[k] = append([]string(nil), v...)
	}
	return out
}

func nopCloser(b []byte) io.ReadCloser { return io.NopCloser(bytes.NewReader(b)) }

func setBody(raw *json.RawMessage, fallback *[]byte, body []byte) {
	if len(body) == 0 {
		return
	}
	if json.Valid(body) {
		*raw = append((*raw)[:0], body...)
		return
	}
	*fallback = append([]byte(nil), body...)
}
