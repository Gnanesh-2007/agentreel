// Package firewall finds secrets in outbound requests: values from the workspace's .env
// files, plus well-known credential formats. Findings never carry the full secret.
package firewall

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Finding names a detected secret without revealing it.
type Finding struct {
	Kind   string // "env" (a value from an .env file) or "pattern" (a known credential format)
	Name   string // the env variable, or the pattern name
	Source string // the .env file, for Kind "env"
	Masked string // a few leading characters, e.g. "sk-p***"
}

func (f Finding) String() string {
	if f.Kind == "env" {
		return fmt.Sprintf("%s from %s (%s)", f.Name, f.Source, f.Masked)
	}
	return fmt.Sprintf("%s (%s)", f.Name, f.Masked)
}

type pattern struct {
	name string
	re   *regexp.Regexp
}

// Patterns are deliberately specific (a fixed prefix plus a long body) to keep false positives rare.
var builtinPatterns = []pattern{
	{"AWS access key id", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"GitHub token", regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}\b`)},
	{"GitHub fine-grained token", regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{50,}\b`)},
	{"Anthropic API key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`)},
	{"OpenAI API key", regexp.MustCompile(`\bsk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{32,}`)},
	{"Slack token", regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`)},
	{"Stripe live key", regexp.MustCompile(`\b[sr]k_live_[A-Za-z0-9]{16,}`)},
	{"Google API key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	{"private key block", regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY(?: BLOCK)?-----`)},
	{"JSON Web Token", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)},
}

type literal struct {
	form   string // the text to look for (raw, URL-escaped or base64 of the value)
	name   string
	source string
	masked string
}

// Detector holds the secrets to look for. Build it once, then it is safe for concurrent use.
type Detector struct {
	literals []literal
	patterns []pattern
}

func New() *Detector { return &Detector{patterns: builtinPatterns} }

var (
	secretKey   = regexp.MustCompile(`(?i)(key|secret|token|passw|pwd|credential|auth|private|signature|salt|dsn|cert)`)
	urlWithCred = regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`)
	allDigits   = regexp.MustCompile(`^[0-9.]+$`)
	boringValue = map[string]bool{
		"true": true, "false": true, "development": true, "production": true, "staging": true, "localhost": true,
		"changeme": true, "password": true, "example": true, "undefined": true, "default": true,
	}
)

// looksSecret decides whether an .env value is worth guarding: config like PORT=8080 or
// NODE_ENV=production must not block ordinary prompts.
func looksSecret(key, val string) bool {
	if len(val) < 8 || allDigits.MatchString(val) || boringValue[strings.ToLower(val)] {
		return false
	}
	if urlWithCred.MatchString(val) {
		return true
	}
	if strings.HasPrefix(val, "http://localhost") || strings.HasPrefix(val, "http://127.0.0.1") {
		return false
	}
	if secretKey.MatchString(key) {
		return true
	}
	return len(val) >= 20 && !strings.ContainsAny(val, " \t") && entropy(val) >= 3.5
}

func entropy(s string) float64 {
	counts := map[rune]int{}
	for _, r := range s {
		counts[r]++
	}
	var h float64
	n := float64(len([]rune(s)))
	for _, c := range counts {
		p := float64(c) / n
		h -= p * math.Log2(p)
	}
	return h
}

func mask(v string) string {
	if len(v) < 12 {
		return "***"
	}
	return v[:4] + "***"
}

// parseEnv reads KEY=VALUE lines: comments, "export", and single or double quotes are handled.
func parseEnv(data []byte) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		} else if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// placeholder files hold example values, not real secrets.
func isTemplate(name string) bool {
	n := strings.ToLower(name)
	for _, s := range []string{".example", ".sample", ".template", ".dist", ".tpl"} {
		if strings.HasSuffix(n, s) {
			return true
		}
	}
	return false
}

// AddEnvFile guards the secret-looking values of one .env-style file and returns how many it took.
func (d *Detector) AddEnvFile(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	n := 0
	keys := parseEnv(data)
	names := make([]string, 0, len(keys))
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v := keys[k]
		if !looksSecret(k, v) {
			continue
		}
		n++
		src := filepath.Base(path)
		forms := []string{v, url.QueryEscape(v), base64.RawStdEncoding.EncodeToString([]byte(v))}
		seen := map[string]bool{}
		for _, f := range forms {
			if !seen[f] {
				seen[f] = true
				d.literals = append(d.literals, literal{form: f, name: k, source: src, masked: mask(v)})
			}
		}
	}
	// Longest first, so a secret that contains another is redacted whole.
	sort.SliceStable(d.literals, func(i, j int) bool { return len(d.literals[i].form) > len(d.literals[j].form) })
	return n, nil
}

// AddEnvDir guards every .env and .env.* file directly inside dir, skipping templates.
// It returns the files used and how many secrets they contributed.
func (d *Detector) AddEnvDir(dir string) (files []string, secrets int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !(name == ".env" || strings.HasPrefix(name, ".env.")) || isTemplate(name) {
			continue
		}
		if n, err := d.AddEnvFile(filepath.Join(dir, name)); err == nil {
			files = append(files, name)
			secrets += n
		}
	}
	return files, secrets
}

// Empty reports whether the detector has nothing to look for.
func (d *Detector) Empty() bool { return d == nil || (len(d.literals) == 0 && len(d.patterns) == 0) }

func addFinding(out *[]Finding, f Finding) {
	for _, x := range *out {
		if x.Kind != f.Kind {
			continue
		}
		// An env value is identified by its variable; a pattern hit by the text it matched
		// (an Anthropic key also satisfies the broader OpenAI-style pattern: report it once).
		if (f.Kind == "env" && x.Name == f.Name) || (f.Kind == "pattern" && x.Masked == f.Masked) {
			return
		}
	}
	*out = append(*out, f)
}

// ScanString returns what is found in s.
func (d *Detector) ScanString(s string) []Finding {
	var out []Finding
	for _, l := range d.literals {
		if strings.Contains(s, l.form) {
			addFinding(&out, Finding{Kind: "env", Name: l.name, Source: l.source, Masked: l.masked})
		}
	}
	for _, p := range d.patterns {
		for _, m := range p.re.FindAllString(s, -1) {
			addFinding(&out, Finding{Kind: "pattern", Name: p.name, Masked: mask(m)})
		}
	}
	return out
}

// RedactString replaces every secret in s with [REDACTED:name].
func (d *Detector) RedactString(s string) (string, []Finding) {
	found := d.ScanString(s)
	if len(found) == 0 {
		return s, nil
	}
	for _, l := range d.literals {
		s = strings.ReplaceAll(s, l.form, "[REDACTED:"+l.name+"]")
	}
	for _, p := range d.patterns {
		name := p.name
		s = p.re.ReplaceAllString(s, "[REDACTED:"+name+"]")
	}
	return s, found
}

func (d *Detector) walk(v any, fn func(string) string) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = d.walk(x, fn)
		}
		return t
	case []any:
		for i, x := range t {
			t[i] = d.walk(x, fn)
		}
		return t
	case string:
		return fn(t)
	}
	return v
}

// ScanJSON scans every string value of a JSON body (decoded, so escapes cannot hide a secret);
// a body that is not JSON is scanned as plain text.
func (d *Detector) ScanJSON(body []byte) []Finding {
	var v any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return d.ScanString(string(body))
	}
	var out []Finding
	d.walk(v, func(s string) string {
		for _, f := range d.ScanString(s) {
			addFinding(&out, f)
		}
		return s
	})
	return out
}

// RedactJSON returns the body with every secret replaced; unchanged bodies are returned as they are.
func (d *Detector) RedactJSON(body []byte) ([]byte, []Finding) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		s, f := d.RedactString(string(body))
		if len(f) == 0 {
			return body, nil
		}
		return []byte(s), f
	}
	var out []Finding
	v = d.walk(v, func(s string) string {
		r, f := d.RedactString(s)
		for _, x := range f {
			addFinding(&out, x)
		}
		return r
	})
	if len(out) == 0 {
		return body, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return body, out
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), out
}

// Names lists findings as short strings for logs and the event line.
func Names(fs []Finding) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.String()
	}
	return out
}
