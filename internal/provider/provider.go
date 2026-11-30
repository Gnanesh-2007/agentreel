// Package provider recognises LLM API calls and extracts model/usage from them.
package provider

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

type Kind string

const (
	OpenAI    Kind = "openai"
	Anthropic Kind = "anthropic"
)

// Detect reports whether (method, path) is an LLM generation call we record.
// Everything else (model listings, token counting, ...) is forwarded untouched.
func Detect(method, path string) (Kind, bool) {
	if method != http.MethodPost {
		return "", false
	}
	p := strings.TrimSuffix(path, "/")
	switch {
	case strings.HasSuffix(p, "/chat/completions"),
		strings.HasSuffix(p, "/responses"),
		strings.HasSuffix(p, "/completions"):
		return OpenAI, true
	case strings.HasSuffix(p, "/v1/messages"):
		return Anthropic, true
	}
	return "", false
}

// Usage is what we learn about a call from its bodies.
type Usage struct {
	Model  string
	Input  int
	Output int
}

type usageObj struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
}

// envelope covers every shape we care about:
//   - OpenAI chat / completions: {model, usage}
//   - OpenAI responses:          {model, usage} or stream event {response:{model, usage}}
//   - Anthropic messages:        {model, usage} or stream events message_start {message:{model, usage}}
//     and message_delta {usage}
type envelope struct {
	Model    string    `json:"model"`
	Usage    *usageObj `json:"usage"`
	Message  *inner    `json:"message"`
	Response *inner    `json:"response"`
}

type inner struct {
	Model string    `json:"model"`
	Usage *usageObj `json:"usage"`
}

func (u *Usage) absorb(model string, o *usageObj) {
	if u.Model == "" {
		u.Model = model
	}
	if o == nil {
		return
	}
	// Streams report cumulative counts split over several events; max is correct for both.
	u.Input = max(u.Input, o.PromptTokens, o.InputTokens)
	u.Output = max(u.Output, o.CompletionTokens, o.OutputTokens)
}

func (u *Usage) absorbEnvelope(e envelope) {
	u.absorb(e.Model, e.Usage)
	if e.Message != nil {
		u.absorb(e.Message.Model, e.Message.Usage)
	}
	if e.Response != nil {
		u.absorb(e.Response.Model, e.Response.Usage)
	}
}

// Extract reads the request body for the model name and the response (JSON or SSE) for usage.
func Extract(reqBody, respBody []byte, streamed bool) Usage {
	var u Usage
	var req struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(reqBody, &req) == nil {
		u.Model = req.Model
	}
	requested := u.Model
	u.Model = "" // the model the server reports wins; fall back to the requested one
	if !streamed {
		var e envelope
		if json.Unmarshal(respBody, &e) == nil {
			u.absorbEnvelope(e)
		}
	} else {
		sc := bufio.NewScanner(bytes.NewReader(respBody))
		sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" || payload == "[DONE]" {
				continue
			}
			var e envelope
			if json.Unmarshal([]byte(payload), &e) == nil {
				u.absorbEnvelope(e)
			}
		}
	}
	if u.Model == "" {
		u.Model = requested
	}
	return u
}

type toolCallName struct {
	Function struct {
		Name string `json:"name"`
	} `json:"function"`
}

type textEnvelope struct {
	Choices []struct {
		Message struct {
			Content   any            `json:"content"`
			ToolCalls []toolCallName `json:"tool_calls"`
		} `json:"message"`
		Delta struct {
			Content   string         `json:"content"`
			ToolCalls []toolCallName `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		Name string `json:"name"`
	} `json:"content"`
	// Anthropic streams a tool call as content_block_start with the tool's name.
	ContentBlock struct {
		Type string `json:"type"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta struct {
		Text string `json:"text"`
	} `json:"delta"`
}

// ReplyText pulls the assistant's text out of a response (JSON or SSE) for display.
// It understands OpenAI chat completions and Anthropic messages; anything else yields "".
func ReplyText(respBody []byte, streamed bool) string {
	var sb strings.Builder
	add := func(e textEnvelope) {
		for _, c := range e.Choices {
			if s, ok := c.Message.Content.(string); ok {
				sb.WriteString(s)
			}
			sb.WriteString(c.Delta.Content)
			// A tool call shows as "[name]"; a streamed one names itself only in its first chunk.
			for _, tc := range append(c.Message.ToolCalls, c.Delta.ToolCalls...) {
				if tc.Function.Name != "" {
					sb.WriteString(" [" + tc.Function.Name + "]")
				}
			}
		}
		for _, c := range e.Content {
			switch c.Type {
			case "text":
				sb.WriteString(c.Text)
			case "tool_use":
				sb.WriteString(" [" + c.Name + "]")
			}
		}
		if e.ContentBlock.Type == "tool_use" {
			sb.WriteString(" [" + e.ContentBlock.Name + "]")
		}
		sb.WriteString(e.Delta.Text)
	}
	if !streamed {
		var e textEnvelope
		if json.Unmarshal(respBody, &e) == nil {
			add(e)
		}
		return strings.TrimSpace(sb.String())
	}
	sc := bufio.NewScanner(bytes.NewReader(respBody))
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var e textEnvelope
		if payload != "" && payload != "[DONE]" && json.Unmarshal([]byte(payload), &e) == nil {
			add(e)
		}
	}
	return strings.TrimSpace(sb.String())
}
