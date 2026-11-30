package override

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Gnanesh-2007/agentreel/internal/provider"
)

func apply(t *testing.T, kind provider.Kind, body string, o Options, fork bool) map[string]any {
	t.Helper()
	out, err := Apply(kind, []byte(body), o, fork)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("output is not JSON: %s", out)
	}
	return m
}

const openaiReq = `{"model":"gpt-a","temperature":0.5,"messages":[
 {"role":"system","content":"be terse"},
 {"role":"user","content":"fix it"},
 {"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"run","arguments":"{}"}}]},
 {"role":"tool","tool_call_id":"c1","content":"PASS"}]}`

const anthropicReq = `{"model":"claude-a","system":"be terse","max_tokens":100,"messages":[
 {"role":"user","content":"fix it"},
 {"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"run","input":{}}]},
 {"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"PASS"}]}]}`

func TestModelAppliesEverywhereAndKeepsOtherFields(t *testing.T) {
	m := apply(t, provider.OpenAI, openaiReq, Options{Model: "gpt-b"}, false)
	if m["model"] != "gpt-b" || m["temperature"] != 0.5 {
		t.Errorf("got %v", m)
	}
}

func TestSystemPrompt(t *testing.T) {
	m := apply(t, provider.OpenAI, openaiReq, Options{System: "be verbose"}, false)
	if msgs := m["messages"].([]any); msgs[0].(map[string]any)["content"] != "be verbose" || len(msgs) != 4 {
		t.Errorf("openai system not replaced in place: %v", msgs[0])
	}
	m = apply(t, provider.OpenAI, `{"model":"x","messages":[{"role":"user","content":"hi"}]}`, Options{System: "S"}, false)
	if msgs := m["messages"].([]any); len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" {
		t.Errorf("missing system message not prepended: %v", msgs)
	}
	m = apply(t, provider.Anthropic, anthropicReq, Options{System: "be verbose"}, false)
	if m["system"] != "be verbose" {
		t.Errorf("anthropic system: %v", m["system"])
	}
}

func TestForkOnlyOptionsIgnoredAfterTheForkStep(t *testing.T) {
	o := Options{EditLast: "new text", InjectError: "boom"}
	out, err := Apply(provider.OpenAI, []byte(openaiReq), o, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "boom") || strings.Contains(string(out), "new text") {
		t.Error("one-step overrides leaked into a later step")
	}
}

func TestInjectError(t *testing.T) {
	m := apply(t, provider.OpenAI, openaiReq, Options{InjectError: "ECONNRESET"}, true)
	msgs := m["messages"].([]any)
	if last := msgs[3].(map[string]any); last["content"] != "ECONNRESET" || last["tool_call_id"] != "c1" {
		t.Errorf("openai tool result: %v", last)
	}
	m = apply(t, provider.Anthropic, anthropicReq, Options{InjectError: "ECONNRESET"}, true)
	block := m["messages"].([]any)[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if block["content"] != "ECONNRESET" || block["is_error"] != true || block["tool_use_id"] != "t1" {
		t.Errorf("anthropic tool result: %v", block)
	}

	_, err := Apply(provider.OpenAI, []byte(`{"messages":[{"role":"user","content":"x"}]}`), Options{InjectError: "e"}, true)
	if err == nil || !strings.Contains(err.Error(), "no tool result") {
		t.Errorf("want a clear error, got %v", err)
	}
}

func TestEditLast(t *testing.T) {
	m := apply(t, provider.OpenAI, `{"messages":[{"role":"user","content":"old"}]}`, Options{EditLast: "new"}, true)
	if m["messages"].([]any)[0].(map[string]any)["content"] != "new" {
		t.Errorf("string content: %v", m)
	}
	m = apply(t, provider.Anthropic,
		`{"messages":[{"role":"user","content":[{"type":"text","text":"old"},{"type":"image","source":{}}]}]}`,
		Options{EditLast: "new"}, true)
	if m["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "new" {
		t.Errorf("block content: %v", m)
	}
	m = apply(t, provider.OpenAI, `{"model":"x","input":"old"}`, Options{EditLast: "new"}, true)
	if m["input"] != "new" {
		t.Errorf("responses input: %v", m)
	}
	if _, err := Apply(provider.OpenAI, []byte(openaiReq), Options{EditLast: "x"}, true); err == nil {
		t.Error("last message is a tool result with no text; should be an error pointing at --inject-error")
	}
}

func TestZeroOptionsReturnBodyUnchanged(t *testing.T) {
	out, err := Apply(provider.OpenAI, []byte(openaiReq), Options{}, true)
	if err != nil || string(out) != openaiReq {
		t.Error("zero options must be a no-op")
	}
}
