package fakellm_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Gnanesh-2007/agentreel/internal/fakellm"
	"github.com/Gnanesh-2007/agentreel/internal/provider"
)

func scenario() *fakellm.Scenario {
	return &fakellm.Scenario{Models: map[string][]fakellm.Turn{
		"weak": {
			{Text: "look first", Tools: []fakellm.ToolCall{{Name: "read_file", Args: map[string]any{"path": "some/longer/dir/file_name.py"}}}},
			{Text: "done"},
		},
		"strong": {{Text: "fixed it"}},
	}}
}

func post(t *testing.T, srv *httptest.Server, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestScenarioAnswersByModelAndTurn(t *testing.T) {
	srv := httptest.NewServer((&fakellm.Server{Scenario: scenario()}).Handler())
	defer srv.Close()

	// Turn 1 = no assistant message yet; the answer depends only on the request, not on call order.
	_, body := post(t, srv, `{"model":"weak","messages":[{"role":"user","content":"go"}]}`)
	var out struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct{ Name, Arguments string }
				} `json:"tool_calls"`
			}
		}
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	c := out.Choices[0]
	if c.FinishReason != "tool_calls" || c.Message.Content != "look first" || len(c.Message.ToolCalls) != 1 ||
		c.Message.ToolCalls[0].Function.Name != "read_file" || !strings.Contains(c.Message.ToolCalls[0].Function.Arguments, `"some/longer/dir/file_name.py"`) {
		t.Errorf("turn 1: %+v", c)
	}

	// Turn 2: one assistant message in the history.
	_, body = post(t, srv, `{"model":"weak","messages":[{"role":"user","content":"go"},{"role":"assistant","content":"look first"},{"role":"tool","content":"x"}]}`)
	if !strings.Contains(body, `"done"`) || strings.Contains(body, "tool_calls") {
		t.Errorf("turn 2: %s", body)
	}

	// The same turn asked again, and by another model, gets that model's script.
	_, again := post(t, srv, `{"model":"strong","messages":[{"role":"user","content":"go"}]}`)
	if !strings.Contains(again, "fixed it") {
		t.Errorf("other model: %s", again)
	}
	status, errBody := post(t, srv, `{"model":"nobody","messages":[]}`)
	if status != 404 || !strings.Contains(errBody, "nobody") {
		t.Errorf("unknown model: %d %s", status, errBody)
	}
}

func TestStreamedToolCallsArriveInPiecesLikeARealAPI(t *testing.T) {
	srv := httptest.NewServer((&fakellm.Server{Scenario: scenario()}).Handler())
	defer srv.Close()
	_, body := post(t, srv, `{"model":"weak","stream":true,"messages":[{"role":"user","content":"go"}]}`)

	var name, args string
	var sawUsageChunk, sawFinish bool
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: {") {
			continue
		}
		var ch struct {
			Choices []struct {
				FinishReason *string `json:"finish_reason"`
				Delta        struct {
					ToolCalls []struct {
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
			}
			Usage *struct {
				CompletionTokens int `json:"completion_tokens"`
			}
		}
		if err := json.Unmarshal([]byte(line[6:]), &ch); err != nil {
			t.Fatal(err)
		}
		if ch.Usage != nil && len(ch.Choices) == 0 {
			sawUsageChunk = true
		}
		for _, c := range ch.Choices {
			if c.FinishReason != nil && *c.FinishReason == "tool_calls" {
				sawFinish = true
			}
			for _, tc := range c.Delta.ToolCalls {
				name += tc.Function.Name
				args += tc.Function.Arguments
			}
		}
	}
	if name != "read_file" || args != `{"path":"some/longer/dir/file_name.py"}` {
		t.Errorf("reassembled call = %s(%s)", name, args)
	}
	if !sawFinish || !sawUsageChunk {
		t.Errorf("finish chunk %v, separate usage chunk %v", sawFinish, sawUsageChunk)
	}
	if strings.Count(body, `"arguments"`) < 3 {
		t.Error("arguments should be split over several chunks")
	}

	// What agentreel reads from such a response.
	u := provider.Extract([]byte(`{"model":"weak"}`), []byte(body), true)
	if u.Input == 0 || u.Output == 0 || u.Model != "weak-0001" {
		t.Errorf("usage from a tool-call stream: %+v", u)
	}
	if got := provider.ReplyText([]byte(body), true); got != "look first  [read_file]" && got != "look first [read_file]" {
		t.Errorf("ReplyText = %q", got)
	}
}
