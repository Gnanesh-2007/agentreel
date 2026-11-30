package replay

import (
	"regexp"
	"strings"
	"testing"
)

func key(t *testing.T, n *Normalizer, body string) string {
	t.Helper()
	k, _, err := n.Key([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestKeyIgnoresVolatileData(t *testing.T) {
	n := &Normalizer{WorkspacePaths: []string{`C:\Users\me\proj`}}
	a := `{"model":"m","stream":false,"user":"u1","messages":[{"role":"user","content":"cwd C:\\Users\\me\\proj\\src at 2026-01-02T03:04:05Z id 123e4567-e89b-12d3-a456-426614174000 t=1700000000123"}]}`
	b := `{"messages":[{"content":"cwd C:/Users/me/proj/src at 2027-09-09T10:11:12.500+02:00 id 00000000-0000-0000-0000-000000000000 t=1800000000999","role":"user"}],"model":"m","stream":true,"user":"u2"}`
	if key(t, n, a) != key(t, n, b) {
		_, na, _ := n.Key([]byte(a))
		_, nb, _ := n.Key([]byte(b))
		t.Errorf("volatile data changed the key:\n%v\n%v", na, nb)
	}
}

func TestKeyIgnoresToolOutputThatVariesPerRun(t *testing.T) {
	n := &Normalizer{}
	a := `{"messages":[{"role":"tool","content":"3 failed, 1 passed in 0.03s\nRan 4 tests in 0.002s\nok pkg 0.014s obj 0x7f3a9c2b1d40"}]}`
	b := `{"messages":[{"role":"tool","content":"3 failed, 1 passed in 1.27s\nRan 4 tests in 0.011s\nok pkg 0.301s obj 0x55d1e0a9b890"}]}`
	if key(t, n, a) != key(t, n, b) {
		t.Error("test durations and addresses must not make a replay diverge")
	}
	c := `{"messages":[{"role":"tool","content":"2 failed, 2 passed in 0.03s\nRan 4 tests in 0.002s\nok pkg 0.014s obj 0x7f3a9c2b1d40"}]}`
	if key(t, n, a) == key(t, n, c) {
		t.Error("a different number of failing tests is a real difference")
	}
}

func TestKeyChangesWithContent(t *testing.T) {
	n := &Normalizer{}
	base := `{"model":"m","messages":[{"role":"user","content":"hello"}]}`
	for name, other := range map[string]string{
		"content": `{"model":"m","messages":[{"role":"user","content":"hello!"}]}`,
		"model":   `{"model":"n","messages":[{"role":"user","content":"hello"}]}`,
		"extra":   `{"model":"m","messages":[{"role":"user","content":"hello"},{"role":"user","content":"x"}]}`,
		"param":   `{"model":"m","temperature":0.2,"messages":[{"role":"user","content":"hello"}]}`,
	} {
		if key(t, n, base) == key(t, n, other) {
			t.Errorf("%s change did not change the key", name)
		}
	}
}

func TestExtraPatterns(t *testing.T) {
	n := &Normalizer{Extra: []*regexp.Regexp{regexp.MustCompile(`/tmp/run-[a-z0-9]+`)}}
	a := `{"messages":[{"content":"wrote /tmp/run-abc123/out.txt"}]}`
	b := `{"messages":[{"content":"wrote /tmp/run-zzz999/out.txt"}]}`
	if key(t, n, a) != key(t, n, b) {
		t.Error("user pattern was not applied")
	}
}

func TestNonJSONBodyIsAnError(t *testing.T) {
	if _, _, err := (&Normalizer{}).Key([]byte("not json")); err == nil {
		t.Error("want error")
	}
}

func TestFirstDiffPointsAtTheChange(t *testing.T) {
	n := &Normalizer{}
	_, a, _ := n.Key([]byte(`{"model":"m","messages":[{"role":"user","content":"one"},{"role":"user","content":"two"}]}`))
	_, b := n.Key2(t, `{"model":"m","messages":[{"role":"user","content":"one"},{"role":"user","content":"TWO"}]}`)
	got := FirstDiff(a, b)
	if !strings.Contains(got, "$.messages[1].content") || !strings.Contains(got, `"two"`) || !strings.Contains(got, `"TWO"`) {
		t.Errorf("FirstDiff = %q", got)
	}
	_, c := n.Key2(t, `{"model":"m","messages":[{"role":"user","content":"one"}]}`)
	if got := FirstDiff(a, c); !strings.Contains(got, "$.messages[1]") || !strings.Contains(got, "(absent)") {
		t.Errorf("missing element diff = %q", got)
	}
}

// Key2 is a test helper returning only the normalized value.
func (n *Normalizer) Key2(t *testing.T, body string) (string, any) {
	t.Helper()
	k, v, err := n.Key([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return k, v
}
