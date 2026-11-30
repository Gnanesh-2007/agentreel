// Package replay decides whether a live request matches a recorded one.
package replay

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Keys dropped from the request before comparing: they change the transport, not the conversation.
var droppedKeys = map[string]bool{
	"stream": true, "stream_options": true, "user": true, "metadata": true, "store": true,
}

var wsPath = regexp.MustCompile(`<WS>[^\s"'<>|*?]*`)

var builtinScrubs = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`), "<uuid>"},
	{regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?`), "<timestamp>"},
	{regexp.MustCompile(`\b1[5-9]\d{11}\b`), "<epoch_ms>"},
	// Tool output that differs on every run: "3 passed in 0.12s", "ok pkg 0.014s", object addresses.
	{regexp.MustCompile(`(?i)\bin \d+(?:\.\d+)?\s?(?:ms|s)\b`), "in <duration>"},
	{regexp.MustCompile(`\b\d+\.\d+s\b`), "<duration>"},
	{regexp.MustCompile(`\b0x[0-9a-fA-F]{8,}\b`), "<addr>"},
}

// Normalizer turns a request body into a canonical value: volatile data (timestamps, UUIDs,
// the workspace path, user-supplied patterns) is replaced by placeholders.
type Normalizer struct {
	WorkspacePaths []string         // absolute paths that appear in prompts, e.g. the run's cwd
	Extra          []*regexp.Regexp // user patterns from .agentreel/normalize.txt
}

// Normalize returns the canonical form of a request body.
func (n *Normalizer) Normalize(body []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("request body is not JSON: %w", err)
	}
	if m, ok := v.(map[string]any); ok {
		for k := range droppedKeys {
			delete(m, k)
		}
	}
	return n.walk(v), nil
}

func (n *Normalizer) walk(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = n.walk(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = n.walk(x)
		}
		return out
	case string:
		return n.scrub(t)
	case json.Number:
		if len(t) == 13 && t[0] == '1' && strings.Trim(string(t), "0123456789") == "" {
			return "<epoch_ms>"
		}
		return t
	}
	return v
}

func (n *Normalizer) scrub(s string) string {
	for _, p := range n.WorkspacePaths {
		if p == "" {
			continue
		}
		s = strings.ReplaceAll(s, p, "<WS>")
		s = strings.ReplaceAll(s, strings.ReplaceAll(p, `\`, "/"), "<WS>")
	}
	if strings.Contains(s, "<WS>") {
		// A path under the workspace reads the same whichever separator the tool printed.
		s = wsPath.ReplaceAllStringFunc(s, func(m string) string { return strings.ReplaceAll(m, `\`, "/") })
	}
	for _, b := range builtinScrubs {
		s = b.re.ReplaceAllString(s, b.with)
	}
	for _, re := range n.Extra {
		s = re.ReplaceAllString(s, "<norm>")
	}
	return s
}

// Key returns a stable hash of the normalized request (encoding/json sorts map keys).
func (n *Normalizer) Key(body []byte) (key string, normalized any, err error) {
	normalized, err = n.Normalize(body)
	if err != nil {
		return "", nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(normalized); err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:]), normalized, nil
}

// FirstDiff describes where two normalized values first differ, for divergence messages.
func FirstDiff(recorded, got any) string {
	if path, a, b, ok := firstDiff("$", recorded, got); ok {
		return fmt.Sprintf("at %s: recorded %s, got %s", path, clip(a), clip(b))
	}
	return "bodies differ"
}

func clip(v any) string {
	b, _ := json.Marshal(v)
	s := string(b)
	if len(s) > 160 {
		s = s[:157] + "..."
	}
	return s
}

func firstDiff(path string, a, b any) (string, any, any, bool) {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			return path, a, b, true
		}
		keys := map[string]bool{}
		for k := range x {
			keys[k] = true
		}
		for k := range y {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			xv, xok := x[k]
			yv, yok := y[k]
			switch {
			case !xok:
				return path + "." + k, "(absent)", yv, true
			case !yok:
				return path + "." + k, xv, "(absent)", true
			}
			if p, l, r, d := firstDiff(path+"."+k, xv, yv); d {
				return p, l, r, true
			}
		}
	case []any:
		y, ok := b.([]any)
		if !ok {
			return path, a, b, true
		}
		for i := 0; i < len(x) || i < len(y); i++ {
			p := fmt.Sprintf("%s[%d]", path, i)
			switch {
			case i >= len(x):
				return p, "(absent)", y[i], true
			case i >= len(y):
				return p, x[i], "(absent)", true
			}
			if pp, l, r, d := firstDiff(p, x[i], y[i]); d {
				return pp, l, r, true
			}
		}
	default:
		if fmt.Sprint(a) != fmt.Sprint(b) {
			return path, a, b, true
		}
	}
	return "", nil, nil, false
}
