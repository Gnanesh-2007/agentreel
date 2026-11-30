package firewall

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Obviously fake secrets that still satisfy the formats.
const (
	fakeAWS    = "AKIAIOSFODNN7EXAMPLE"
	fakeGitHub = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"
	fakeAnth   = "sk-ant-api03-FAKEFAKEFAKEFAKEFAKEFAKEFAKE"
	fakeJWT    = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJmYWtlIn0.ZmFrZXNpZ25hdHVyZQ"
)

func envDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLooksSecret(t *testing.T) {
	cases := []struct {
		key, val string
		want     bool
	}{
		{"PORT", "8080", false},
		{"NODE_ENV", "production", false},
		{"DEBUG", "true", false},
		{"LOG_FILE", "/var/log/app.log", false},
		{"API_URL", "http://localhost:3000", false},
		{"DB_PASSWORD", "hunter2hunter2", true},
		{"STRIPE_SECRET", "abc12345", true},
		{"API_KEY", "short", false},                                 // too short to guard without drowning in false positives
		{"DATABASE_URL", "postgres://admin:pw1234@db:5432/x", true}, // credentials in the URL
		{"WEBHOOK", "q8Zt3vLm9XpR2kYw7BnC5dFg", true},               // random-looking, whatever it is called
		{"GREETING", "hello there my friend how are you", false},
	}
	for _, c := range cases {
		if got := looksSecret(c.key, c.val); got != c.want {
			t.Errorf("looksSecret(%s=%q) = %v, want %v", c.key, c.val, got, c.want)
		}
	}
}

func TestParseEnvFormats(t *testing.T) {
	got := parseEnv([]byte("# comment\nexport A=1\nB=\"quoted value\"\nC='single'\nD=plain # trailing comment\n\nbroken line\nE=a=b\n"))
	want := map[string]string{"A": "1", "B": "quoted value", "C": "single", "D": "plain", "E": "a=b"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("parsed %v", got)
	}
}

func TestAddEnvDirUsesRealFilesAndSkipsTemplates(t *testing.T) {
	dir := envDir(t, map[string]string{
		".env":         "DB_PASSWORD=hunter2hunter2\nPORT=8080\n",
		".env.local":   "API_TOKEN=tok_abcdefgh12345\n",
		".env.example": "DB_PASSWORD=put-your-password-here\n",
		"notes.txt":    "SECRET_KEY=shouldnotberead1234\n",
	})
	d := New()
	files, n := d.AddEnvDir(dir)
	if n != 2 || strings.Join(files, ",") != ".env,.env.local" {
		t.Fatalf("files=%v secrets=%d", files, n)
	}
	if len(d.ScanString("DB_PASSWORD is put-your-password-here")) != 0 {
		t.Error("template values must not be guarded")
	}
	if len(d.ScanString("port 8080")) != 0 {
		t.Error("non-secret config must not be guarded")
	}
}

func TestScanFindsEnvValueInEveryEncoding(t *testing.T) {
	d := New()
	dir := envDir(t, map[string]string{".env": "DB_PASSWORD=hunter2/hunter2+x\n"})
	d.AddEnvDir(dir)
	v := "hunter2/hunter2+x"
	for name, s := range map[string]string{
		"raw":     "password: " + v,
		"urlenc":  "?pw=" + url.QueryEscape(v),
		"base64":  "blob " + base64.RawStdEncoding.EncodeToString([]byte(v)),
		"padded":  "blob " + base64.StdEncoding.EncodeToString([]byte(v)),
		"in json": `{"a":["x",{"b":"` + v + `"}]}`,
	} {
		got := d.ScanJSON([]byte(s))
		if len(got) != 1 || got[0].Name != "DB_PASSWORD" || got[0].Source != ".env" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestScanSeesThroughJSONEscaping(t *testing.T) {
	d := New()
	d.AddEnvDir(envDir(t, map[string]string{".env": "API_SECRET=pa\"ss\\word12345\n"}))
	body, _ := json.Marshal(map[string]any{"messages": []any{map[string]any{"content": "my secret is pa\"ss\\word12345 ok"}}})
	if strings.Contains(string(body), `pa"ss`) {
		t.Fatal("test setup: the secret should be escaped in the JSON text")
	}
	if got := d.ScanJSON(body); len(got) != 1 {
		t.Errorf("an escaped secret slipped through: %+v", got)
	}
}

func TestPatterns(t *testing.T) {
	d := New()
	for name, s := range map[string]string{
		"aws":       "key " + fakeAWS + " here",
		"github":    "token=" + fakeGitHub,
		"anthropic": "x-api-key: " + fakeAnth,
		"jwt":       "Bearer " + fakeJWT,
		"pem":       "-----BEGIN RSA PRIVATE KEY-----\nMIIE",
	} {
		if got := d.ScanString(s); len(got) == 0 {
			t.Errorf("%s not detected in %q", name, s)
		}
	}
	// An Anthropic key also looks like the broader OpenAI pattern: it must be reported once.
	if got := d.ScanString(fakeAnth); len(got) != 1 || got[0].Name != "Anthropic API key" {
		t.Errorf("anthropic key reported as %+v", got)
	}
}

func TestOrdinaryCodeAndProseAreNotFlagged(t *testing.T) {
	d := New()
	for _, s := range []string{
		"def add(a, b):\n    return a + b",
		"pip install scikit-learn and skimage",
		"the task-id is sk-1 and AKIA is a prefix",
		"2026-01-02T03:04:05Z 123e4567-e89b-12d3-a456-426614174000",
		"git commit -m 'fix: handle token expiry'",
		"https://example.com/path?x=1&y=2",
	} {
		if got := d.ScanString(s); len(got) != 0 {
			t.Errorf("false positive on %q: %+v", s, got)
		}
	}
}

func TestFindingsNeverContainTheSecret(t *testing.T) {
	d := New()
	d.AddEnvDir(envDir(t, map[string]string{".env": "DB_PASSWORD=hunter2hunter2\n"}))
	all := append(d.ScanString("hunter2hunter2 "+fakeAWS+" "+fakeGitHub), d.ScanString(fakeAnth)...)
	if len(all) != 4 {
		t.Fatalf("findings: %+v", all)
	}
	for _, f := range all {
		for _, secret := range []string{"hunter2hunter2", fakeAWS, fakeGitHub, fakeAnth} {
			if strings.Contains(f.String(), secret) {
				t.Errorf("finding leaks its secret: %s", f)
			}
		}
	}
}

func TestRedactJSON(t *testing.T) {
	d := New()
	d.AddEnvDir(envDir(t, map[string]string{".env": "DB_PASSWORD=hunter2hunter2\n"}))
	body := `{"model":"m","n":3,"messages":[{"role":"user","content":"pw hunter2hunter2 and ` + fakeAWS + `"}]}`
	out, found := d.RedactJSON([]byte(body))
	if len(found) != 2 {
		t.Fatalf("found %+v", found)
	}
	var v struct {
		Model    string
		N        int
		Messages []struct{ Content string }
	}
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("redacted body is not valid JSON: %s", out)
	}
	if got := v.Messages[0].Content; got != "pw [REDACTED:DB_PASSWORD] and [REDACTED:AWS access key id]" || v.N != 3 || v.Model != "m" {
		t.Errorf("redacted = %q (n=%d)", got, v.N)
	}

	clean := `{"messages":[{"content":"nothing to see"}]}`
	same, f := d.RedactJSON([]byte(clean))
	if len(f) != 0 || string(same) != clean {
		t.Error("a clean body must come back byte-for-byte unchanged")
	}

	text, f := d.RedactJSON([]byte("not json hunter2hunter2"))
	if len(f) != 1 || strings.Contains(string(text), "hunter2") {
		t.Errorf("non-JSON body: %q %+v", text, f)
	}
}
