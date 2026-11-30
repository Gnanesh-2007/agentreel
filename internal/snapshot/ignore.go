package snapshot

import (
	"os"
	"regexp"
	"strings"
)

// defaultIgnore is applied before any .gitignore / .agentreelignore, so those can re-include
// with a "!" rule (for example "!node_modules/").
var defaultIgnore = []string{
	".git/",
	".agentreel/",
	"node_modules/",
	"__pycache__/",
	".venv/",
	// Secrets never go into the snapshot store: it is copied around and exported with run bundles.
	// Re-include a file you really want restored with "!.env" in .agentreelignore.
	".env",
	".env.*",
	"!.env.example",
	"!.env.sample",
	"!.env.template",
	"!.env.dist",
	"*.pem",
	"id_rsa",
	"id_ed25519",
}

type rule struct {
	base    string // directory (slash-separated, relative to workspace) whose ignore file owns the rule
	re      *regexp.Regexp
	neg     bool
	dirOnly bool
}

// matcher implements the practical subset of gitignore semantics: comments, negation,
// trailing "/" for directories, anchoring by "/", and the * ? [] ** wildcards.
// Later rules win; deeper ignore files come later, so they win over shallower ones.
type matcher struct{ rules []rule }

func (m *matcher) addLines(base string, lines []string) {
	for _, l := range lines {
		if r, ok := parseRule(base, l); ok {
			m.rules = append(m.rules, r)
		}
	}
}

func (m *matcher) addFile(base, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	m.addLines(base, strings.Split(string(data), "\n"))
}

func (m *matcher) ignored(rel string, isDir bool) bool {
	res := false
	for _, r := range m.rules {
		sub := rel
		if r.base != "" {
			if !strings.HasPrefix(rel, r.base+"/") {
				continue
			}
			sub = rel[len(r.base)+1:]
		}
		if r.dirOnly && !isDir {
			continue
		}
		if r.re.MatchString(sub) {
			res = !r.neg
		}
	}
	return res
}

func parseRule(base, line string) (rule, bool) {
	line = strings.TrimRight(line, " \t\r")
	if line == "" || strings.HasPrefix(line, "#") {
		return rule{}, false
	}
	r := rule{base: base}
	switch {
	case strings.HasPrefix(line, "!"):
		r.neg, line = true, line[1:]
	case strings.HasPrefix(line, `\!`), strings.HasPrefix(line, `\#`):
		line = line[1:]
	}
	if strings.HasSuffix(line, "/") {
		r.dirOnly, line = true, strings.TrimRight(line, "/")
	}
	if line == "" {
		return rule{}, false
	}
	anchored := strings.Contains(line, "/")
	line = strings.TrimPrefix(line, "/")
	prefix := "^"
	if !anchored {
		prefix = "^(?:.*/)?"
	}
	re, err := regexp.Compile(prefix + globToRegexp(line) + "$")
	if err != nil {
		return rule{}, false
	}
	r.re = re
	return r, true
}

func globToRegexp(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '*' && i+1 < len(p) && p[i+1] == '*':
			switch {
			case (i == 0 || p[i-1] == '/') && i+2 < len(p) && p[i+2] == '/':
				b.WriteString(`(?:.*/)?`) // "**/"
				i += 2
			case i > 0 && p[i-1] == '/' && i+2 == len(p):
				b.WriteString(`.*`) // trailing "/**"
				i++
			default:
				b.WriteString(`.*`)
				i++
			}
		case c == '*':
			b.WriteString(`[^/]*`)
		case c == '?':
			b.WriteString(`[^/]`)
		case c == '[':
			end := strings.IndexByte(p[i+1:], ']')
			if end < 0 {
				b.WriteString(`\[`)
				continue
			}
			class := p[i+1 : i+1+end]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + class + "]")
			i += end + 1
		case c == '\\' && i+1 < len(p):
			i++
			b.WriteString(regexp.QuoteMeta(string(p[i])))
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return b.String()
}
