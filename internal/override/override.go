// Package override rewrites a live LLM request when forking: swap the model, replace the
// system prompt, edit the prompt of the fork step, or substitute a mocked tool error.
package override

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Gnanesh-2007/agentreel/internal/provider"
)

type Options struct {
	// Applied to every live request (fork step and after):
	Model  string // replace "model"
	System string // replace the system prompt

	// Applied to the fork step's request only. The agent's own history is untouched, so later
	// requests carry the original text again:
	EditLast    string // replace the text of the last message
	InjectError string // replace the last tool result with this error text
}

func (o Options) IsZero() bool { return o == Options{} }

// Describe is a short human-readable summary for logs and the timeline.
func (o Options) Describe(forkStep bool) string {
	var parts []string
	if o.Model != "" {
		parts = append(parts, "model="+o.Model)
	}
	if o.System != "" {
		parts = append(parts, "system prompt replaced")
	}
	if forkStep && o.EditLast != "" {
		parts = append(parts, "last message edited")
	}
	if forkStep && o.InjectError != "" {
		parts = append(parts, "tool error injected")
	}
	return strings.Join(parts, ", ")
}

// Apply returns the rewritten request body. forkStep selects the one-step overrides.
func Apply(kind provider.Kind, body []byte, o Options, forkStep bool) ([]byte, error) {
	if o.IsZero() {
		return body, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var req map[string]any
	if err := dec.Decode(&req); err != nil {
		return nil, fmt.Errorf("cannot rewrite request: %w", err)
	}

	if o.Model != "" {
		req["model"] = o.Model
	}
	if o.System != "" {
		if err := setSystem(kind, req, o.System); err != nil {
			return nil, err
		}
	}
	if forkStep && o.EditLast != "" {
		if err := editLast(req, o.EditLast); err != nil {
			return nil, err
		}
	}
	if forkStep && o.InjectError != "" {
		if err := injectError(kind, req, o.InjectError); err != nil {
			return nil, err
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(req); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func messages(req map[string]any) ([]any, bool) {
	m, ok := req["messages"].([]any)
	return m, ok && len(m) > 0
}

func setSystem(kind provider.Kind, req map[string]any, text string) error {
	if kind == provider.Anthropic {
		req["system"] = text
		return nil
	}
	if _, ok := req["instructions"]; ok { // OpenAI Responses API
		req["instructions"] = text
		return nil
	}
	msgs, _ := req["messages"].([]any)
	for _, m := range msgs {
		if mm, ok := m.(map[string]any); ok && (mm["role"] == "system" || mm["role"] == "developer") {
			mm["content"] = text
			return nil
		}
	}
	req["messages"] = append([]any{map[string]any{"role": "system", "content": text}}, msgs...)
	return nil
}

func editLast(req map[string]any, text string) error {
	if s, ok := req["input"].(string); ok && s != "" {
		req["input"] = text
		return nil
	}
	msgs, ok := messages(req)
	if !ok {
		return errors.New("--edit-prompt: request has no messages to edit")
	}
	last, _ := msgs[len(msgs)-1].(map[string]any)
	if last["role"] == "tool" || last["role"] == "function" {
		return errors.New("--edit-prompt: the last message is a tool result, not a prompt (use --inject-error to change it)")
	}
	switch c := last["content"].(type) {
	case string:
		last["content"] = text
		return nil
	case []any:
		for i := len(c) - 1; i >= 0; i-- {
			if b, ok := c[i].(map[string]any); ok && b["type"] == "text" {
				b["text"] = text
				return nil
			}
		}
	}
	return errors.New("--edit-prompt: the last message has no text to replace (it may be a tool result; use --inject-error)")
}

func injectError(kind provider.Kind, req map[string]any, text string) error {
	msgs, ok := messages(req)
	if !ok {
		return errors.New("--inject-error: request has no messages")
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m, _ := msgs[i].(map[string]any)
		if kind == provider.OpenAI && (m["role"] == "tool" || m["role"] == "function") {
			m["content"] = text
			return nil
		}
		if kind == provider.Anthropic && m["role"] == "user" {
			if blocks, ok := m["content"].([]any); ok {
				for j := len(blocks) - 1; j >= 0; j-- {
					if b, ok := blocks[j].(map[string]any); ok && b["type"] == "tool_result" {
						b["content"] = text
						b["is_error"] = true
						return nil
					}
				}
			}
		}
	}
	return errors.New("--inject-error: the fork step's request contains no tool result to replace")
}
