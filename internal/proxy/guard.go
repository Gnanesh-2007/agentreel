package proxy

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/Gnanesh-2007/agentreel/internal/firewall"
	"github.com/Gnanesh-2007/agentreel/internal/provider"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
)

// Budget is the hard spend cap. The cost of a call is only known once its response has
// finished, so the run can overshoot by the calls that were in flight when the cap was crossed.
type Budget struct {
	MaxUSD float64
	// OnTrip runs once, in its own goroutine, when spending reaches MaxUSD. The CLI uses it to
	// kill the agent's process tree. Afterwards the proxy refuses every new LLM request.
	OnTrip func(msg string)
}

type budgetState struct {
	mu      sync.Mutex
	spent   float64
	tripped string
	warned  map[string]bool // models priced with the fallback, warned about once
}

// Spent is the estimated dollars spent on live calls so far (replayed steps cost nothing).
func (p *Proxy) Spent() float64 {
	p.bs.mu.Lock()
	defer p.bs.mu.Unlock()
	return p.bs.spent
}

// Tripped returns the message explaining why the spend cap stopped the run, or "".
func (p *Proxy) Tripped() string {
	p.bs.mu.Lock()
	defer p.bs.mu.Unlock()
	return p.bs.tripped
}

// Blocked counts requests the firewall refused.
func (p *Proxy) Blocked() int {
	p.fatalMu.Lock()
	defer p.fatalMu.Unlock()
	return p.blocked
}

// cost prices one finished call. Tokens come from the provider's usage block; when a streamed
// response carries none (OpenAI without stream_options.include_usage), they are estimated at
// ~4 characters per token so the cap cannot be dodged by streaming.
func (p *Proxy) cost(c *call, u provider.Usage, status int, streamed bool, body []byte) (usd float64, note string) {
	if c.origin == "replayed" || status < 200 || status > 299 {
		return 0, ""
	}
	in, out := u.Input, u.Output
	var notes []string
	if in == 0 && out == 0 {
		text := provider.ReplyText(body, streamed)
		in, out = len(c.reqBody)/4, max(1, len(text)/4)
		notes = append(notes, "tokens estimated")
	}
	usd, known := p.cfg.Prices.Cost(u.Model, in, out)
	if !known {
		notes = append(notes, "fallback price")
		p.bs.mu.Lock()
		first := !p.bs.warned[u.Model]
		p.bs.warned[u.Model] = true
		p.bs.mu.Unlock()
		if first {
			p.cfg.Logf("agentreel: no price for model %q, using the fallback price (see -prices)", u.Model)
		}
	}
	return usd, strings.Join(notes, ", ")
}

// charge adds a call's cost and trips the cap when it is reached.
func (p *Proxy) charge(usd float64) {
	b := p.cfg.Budget
	if b == nil || b.MaxUSD <= 0 || usd <= 0 {
		p.bs.mu.Lock()
		p.bs.spent += usd
		p.bs.mu.Unlock()
		return
	}
	p.bs.mu.Lock()
	p.bs.spent += usd
	spent := p.bs.spent
	trip := p.bs.tripped == "" && spent >= b.MaxUSD
	var msg string
	if trip {
		msg = fmt.Sprintf("spend cap reached: $%.4f spent of the $%s limit", spent, strconv.FormatFloat(b.MaxUSD, 'f', -1, 64))
		p.bs.tripped = msg
	}
	p.bs.mu.Unlock()
	if trip {
		p.cfg.Logf("agentreel: %s; stopping the agent", msg)
		if b.OnTrip != nil {
			go b.OnTrip(msg)
		}
	}
}

// guard scans the outgoing request. It returns true when it blocked the request and answered.
func (p *Proxy) guard(w http.ResponseWriter, c *call) bool {
	d := p.cfg.Guard
	if d.Empty() {
		return false
	}
	found := d.ScanJSON(c.reqBody)
	found = append(found, d.ScanString(c.req.Path+"?"+c.req.Query)...)
	if len(found) == 0 {
		return false
	}
	c.findings = firewall.Names(found)
	if p.cfg.GuardMode != "block" {
		p.cfg.Logf("agentreel: warning: step %d sends secrets upstream: %s", c.step, strings.Join(c.findings, "; "))
		return false
	}
	msg := fmt.Sprintf("firewall blocked step %d: the request contains secrets (%s). Remove them from the prompt or run with -secrets warn",
		c.step, strings.Join(c.findings, "; "))
	p.cfg.Logf("agentreel: %s", msg)
	p.fatalMu.Lock()
	p.blocked++
	p.fatalMu.Unlock()
	c.origin = "blocked"
	p.failCall(w, c, http.StatusForbidden, msg)
	return true
}

// redactRequest makes sure no detected secret reaches the cassette, whatever the guard mode.
func (p *Proxy) redactRequest(req *runstore.Request, c *call) {
	d := p.cfg.Guard
	if d.Empty() {
		return
	}
	if len(req.Body) > 0 {
		if out, f := d.RedactJSON(req.Body); len(f) > 0 {
			req.Body = out
			c.noteFindings(f)
		}
	}
	if len(req.BodyRaw) > 0 {
		if s, f := d.RedactString(string(req.BodyRaw)); len(f) > 0 {
			req.BodyRaw = []byte(s)
			c.noteFindings(f)
		}
	}
	if s, f := d.RedactString(req.Query); len(f) > 0 {
		req.Query = s
		c.noteFindings(f)
	}
}

func (c *call) noteFindings(f []firewall.Finding) {
	if len(c.findings) == 0 {
		c.findings = firewall.Names(f)
	}
}
