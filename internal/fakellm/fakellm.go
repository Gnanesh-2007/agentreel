// Package fakellm is a scripted, offline stand-in for the OpenAI and Anthropic APIs.
// It exists so every recording/replay behaviour can be tested, and demos reproduced, without
// network access or cost.
package fakellm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// ToolCall is a function call the scripted model makes.
type ToolCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

// Turn is one scripted model reply: some text, some tool calls, or both.
type Turn struct {
	Text  string     `json:"text,omitempty"`
	Tools []ToolCall `json:"tools,omitempty"`
}

// Scenario scripts whole conversations per model name. Turn N of a conversation (N = number of
// assistant messages in the request, plus one) is answered with the Nth entry of that model's
// list, so the same scenario gives the same answers however many times it is asked: a replay,
// a fork and the original all see a consistent "model".
type Scenario struct {
	Models map[string][]Turn `json:"models"`
}

func LoadScenario(path string) (*Scenario, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var sc Scenario
	if err := json.Unmarshal(data, &sc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &sc, nil
}

type Server struct {
	// Replies are returned in order, one per call; the last one repeats.
	Replies []string
	// Scenario, when set, takes over the OpenAI chat endpoint.
	Scenario *Scenario
	// ChunkDelay is the pause between SSE events.
	ChunkDelay time.Duration
	// OmitUsage drops the usage block from OpenAI streams, like a real stream without include_usage.
	OmitUsage bool

	mu    sync.Mutex
	calls int
}

func (s *Server) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *Server) nextReply() (string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	reply := "ok"
	if len(s.Replies) > 0 {
		reply = s.Replies[min(s.calls-1, len(s.Replies)-1)]
	}
	return reply, s.calls
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", s.openaiChat)
	mux.HandleFunc("/v1/messages", s.anthropicMessages)
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"fake-model"}]}`))
	})
	return mux
}

type reqBody struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []any  `json:"messages"`
}

func decode(w http.ResponseWriter, r *http.Request) (reqBody, bool) {
	var b reqBody
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		http.Error(w, `{"error":{"message":"bad json"}}`, http.StatusBadRequest)
		return b, false
	}
	return b, true
}

func words(s string) []string { return strings.Fields(s) }

func (s *Server) sse(w http.ResponseWriter, event string, v any) {
	data, _ := json.Marshal(v)
	if event != "" {
		fmt.Fprintf(w, "event: %s\n", event)
	}
	fmt.Fprintf(w, "data: %s\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	time.Sleep(s.ChunkDelay)
}

// reply is what the OpenAI endpoint answers with.
type reply struct {
	text  string
	tools []ToolCall
}

func assistantTurns(messages []any) int {
	n := 0
	for _, m := range messages {
		if mm, ok := m.(map[string]any); ok && mm["role"] == "assistant" {
			n++
		}
	}
	return n
}

// pick chooses the reply for an OpenAI chat request; ok is false for an unknown scripted model.
func (s *Server) pick(b reqBody) (rep reply, n int, ok bool) {
	if s.Scenario == nil {
		text, n := s.nextReply()
		return reply{text: text}, n, true
	}
	s.mu.Lock()
	s.calls++
	n = s.calls
	s.mu.Unlock()
	turns := s.Scenario.Models[b.Model]
	if len(turns) == 0 {
		return reply{}, n, false
	}
	i := assistantTurns(b.Messages)
	if i >= len(turns) {
		return reply{text: "(scenario ended)"}, n, true
	}
	return reply{text: turns[i].Text, tools: turns[i].Tools}, n, true
}

func (s *Server) openaiChat(w http.ResponseWriter, r *http.Request) {
	b, ok := decode(w, r)
	if !ok {
		return
	}
	rep, n, known := s.pick(b)
	if !known {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `{"error":{"message":"the scenario has no model %q","type":"invalid_request_error"}}`, b.Model)
		return
	}
	in := 10 * len(b.Messages)
	out := len(words(rep.text)) + 6*len(rep.tools)
	id := fmt.Sprintf("chatcmpl-fake-%d", n)
	model := b.Model + "-0001"

	type fnCall struct {
		id, name, args string
	}
	var calls []fnCall
	for i, t := range rep.tools {
		args, _ := json.Marshal(t.Args)
		calls = append(calls, fnCall{id: fmt.Sprintf("call_%d_%d", n, i), name: t.Name, args: string(args)})
	}
	finish := "stop"
	if len(calls) > 0 {
		finish = "tool_calls"
	}

	if !b.Stream {
		msg := map[string]any{"role": "assistant", "content": rep.text}
		if rep.text == "" && len(calls) > 0 {
			msg["content"] = nil
		}
		if len(calls) > 0 {
			var tcs []any
			for _, c := range calls {
				tcs = append(tcs, map[string]any{"id": c.id, "type": "function", "function": map[string]any{"name": c.name, "arguments": c.args}})
			}
			msg["tool_calls"] = tcs
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "object": "chat.completion", "model": model,
			"choices": []any{map[string]any{"index": 0, "finish_reason": finish, "message": msg}},
			"usage":   map[string]any{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out},
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	chunk := func(delta map[string]any, finishReason any) map[string]any {
		return map[string]any{"id": id, "object": "chat.completion.chunk", "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finishReason}}}
	}
	s.sse(w, "", chunk(map[string]any{"role": "assistant", "content": ""}, nil))
	for _, word := range words(rep.text) {
		s.sse(w, "", chunk(map[string]any{"content": word + " "}, nil))
	}
	for i, c := range calls {
		// The way real APIs stream a call: id and name first, then the JSON arguments in pieces.
		s.sse(w, "", chunk(map[string]any{"tool_calls": []any{map[string]any{
			"index": i, "id": c.id, "type": "function", "function": map[string]any{"name": c.name, "arguments": ""}}}}, nil))
		for rest := c.args; rest != ""; {
			k := min(24, len(rest))
			s.sse(w, "", chunk(map[string]any{"tool_calls": []any{map[string]any{
				"index": i, "function": map[string]any{"arguments": rest[:k]}}}}, nil))
			rest = rest[k:]
		}
	}
	s.sse(w, "", chunk(map[string]any{}, finish))
	if !s.OmitUsage { // like stream_options.include_usage: a last chunk with usage and no choices
		s.sse(w, "", map[string]any{"id": id, "object": "chat.completion.chunk", "model": model, "choices": []any{},
			"usage": map[string]any{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out}})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func (s *Server) anthropicMessages(w http.ResponseWriter, r *http.Request) {
	b, ok := decode(w, r)
	if !ok {
		return
	}
	rep, n, known := s.pick(b)
	if !known {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `{"type":"error","error":{"type":"not_found_error","message":"the scenario has no model %q"}}`, b.Model)
		return
	}
	in := 10 * len(b.Messages)
	out := len(words(rep.text)) + 6*len(rep.tools)
	id := fmt.Sprintf("msg_fake_%d", n)
	stop := "end_turn"
	if len(rep.tools) > 0 {
		stop = "tool_use"
	}
	toolID := func(i int) string { return fmt.Sprintf("toolu_fake_%d_%d", n, i) }

	if !b.Stream {
		var content []any
		if rep.text != "" {
			content = append(content, map[string]any{"type": "text", "text": rep.text})
		}
		for i, t := range rep.tools {
			args := t.Args
			if args == nil {
				args = map[string]any{}
			}
			content = append(content, map[string]any{"type": "tool_use", "id": toolID(i), "name": t.Name, "input": args})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": b.Model,
			"content": content, "stop_reason": stop,
			"usage": map[string]any{"input_tokens": in, "output_tokens": out},
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	s.sse(w, "message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": b.Model, "content": []any{},
		"stop_reason": nil, "usage": map[string]any{"input_tokens": in, "output_tokens": 1}}})
	index := 0
	if rep.text != "" {
		s.sse(w, "content_block_start", map[string]any{"type": "content_block_start", "index": index,
			"content_block": map[string]any{"type": "text", "text": ""}})
		for _, word := range words(rep.text) {
			s.sse(w, "content_block_delta", map[string]any{"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "text_delta", "text": word + " "}})
		}
		s.sse(w, "content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
		index++
	}
	for i, t := range rep.tools {
		// The way the real API streams a tool call: an empty input first, then the JSON in pieces.
		s.sse(w, "content_block_start", map[string]any{"type": "content_block_start", "index": index,
			"content_block": map[string]any{"type": "tool_use", "id": toolID(i), "name": t.Name, "input": map[string]any{}}})
		args, _ := json.Marshal(t.Args)
		if t.Args == nil {
			args = []byte("{}")
		}
		for rest := string(args); rest != ""; {
			k := min(24, len(rest))
			s.sse(w, "content_block_delta", map[string]any{"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": rest[:k]}})
			rest = rest[k:]
		}
		s.sse(w, "content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
		index++
	}
	s.sse(w, "message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": out}})
	s.sse(w, "message_stop", map[string]any{"type": "message_stop"})
}
