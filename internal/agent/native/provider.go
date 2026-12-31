// Package native implements the native Go ReAct loop and API provider HTTP client.
package native

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/tools"
)

// Wire formats.
const (
	APIAnthropic = "anthropic" // POST {base_url}/v1/messages
	APIOpenAI    = "openai"    // POST {base_url}/chat/completions, also served by Vertex AI
)

const maxResponseBytes = 32 << 20

type toolCall struct {
	id, name string
	args     []byte
}

type toolResult struct {
	id    string
	reply tools.Reply
}

// conversation is one append-only dialogue in a provider's wire format. Assistant
// messages are replayed byte for byte, which keeps prompt caches warm and
// provider-specific blocks (such as signed thinking) valid.
type conversation interface {
	// next sends the dialogue and appends the assistant's message.
	next(ctx context.Context) (calls []toolCall, tokens int, err error)
	addResults(results []toolResult, note string)
	addUser(text string)
}

// apiError is a failed API exchange.
type apiError struct {
	kind agent.ErrorKind
	msg  string
}

func (e *apiError) Error() string { return e.msg }

func newConversation(cfg Config, key, system, user string, defs []tools.Definition) (conversation, error) {
	c := client{url: strings.TrimSuffix(cfg.BaseURL, "/")}
	switch cfg.API {
	case APIAnthropic:
		c.url += "/v1/messages"
		c.header = http.Header{"X-Api-Key": {key}, "Anthropic-Version": {cfg.APIVersion}}
		a := &anthropicConversation{client: c, cfg: cfg, system: system}
		for _, d := range defs {
			a.tools = append(a.tools, map[string]any{"name": d.Name, "description": d.Description, "input_schema": d.Schema})
		}
		a.addUser(user)
		return a, nil
	case APIOpenAI:
		c.url += "/chat/completions"
		c.header = http.Header{"Authorization": {"Bearer " + key}}
		o := &openaiConversation{client: c, cfg: cfg}
		for _, d := range defs {
			o.tools = append(o.tools, map[string]any{"type": "function", "function": map[string]any{"name": d.Name, "description": d.Description, "parameters": d.Schema}})
		}
		o.messages = append(o.messages, map[string]any{"role": "system", "content": system})
		o.addUser(user)
		return o, nil
	}
	return nil, fmt.Errorf("unknown api %q", cfg.API)
}

type client struct {
	url    string
	header http.Header
}

// httpClient never follows redirects: a redirect target must not see the key.
var httpClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (c client) post(ctx context.Context, body, out any) (err error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return &apiError{agent.ErrFatal, err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(payload))
	if err != nil {
		return &apiError{agent.ErrFatal, err.Error()}
	}
	req.Header = c.header.Clone()
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return &apiError{agent.ErrTransient, err.Error()}
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return &apiError{agent.ErrTransient, "read response: " + err.Error()}
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Type    string `json:"type"`
				Code    any    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		msg := strings.TrimSpace(string(data[:min(len(data), 500)]))
		if json.Unmarshal(data, &e) == nil && e.Error.Message != "" {
			msg = fmt.Sprintf("%s: %s", e.Error.Type, e.Error.Message)
			if e.Error.Code != nil {
				msg += fmt.Sprintf(" (%v)", e.Error.Code)
			}
		}
		return &apiError{agent.ClassifyHTTP(resp.StatusCode, msg), fmt.Sprintf("HTTP %d: %s", resp.StatusCode, msg)}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &apiError{agent.ErrTransient, "decode response: " + err.Error()}
	}
	return nil
}

type anthropicConversation struct {
	client
	cfg      Config
	system   string
	tools    []map[string]any
	messages []map[string]any
}

func (a *anthropicConversation) next(ctx context.Context) ([]toolCall, int, error) {
	req := map[string]any{
		"model": a.cfg.Model, "max_tokens": a.cfg.MaxTokens,
		"system": a.system, "tools": a.tools, "messages": a.messages,
		"cache_control": map[string]any{"type": "ephemeral"},
	}
	if a.cfg.Effort != "" {
		req["output_config"] = map[string]any{"effort": a.cfg.Effort}
	}
	var resp struct {
		Content    json.RawMessage `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      struct {
			Input      int `json:"input_tokens"`
			CacheRead  int `json:"cache_read_input_tokens"`
			CacheWrite int `json:"cache_creation_input_tokens"`
			Output     int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := a.post(ctx, req, &resp); err != nil {
		return nil, 0, err
	}
	tokens := resp.Usage.Input + resp.Usage.CacheRead + resp.Usage.CacheWrite + resp.Usage.Output
	switch resp.StopReason {
	case "tool_use", "end_turn", "stop_sequence", "pause_turn":
	case "model_context_window_exceeded":
		return nil, tokens, &apiError{agent.ErrContextTooLong, "stopped: " + resp.StopReason}
	default:
		// max_tokens can cut a tool call short, and refusals carry no usable
		// content, so nothing of such a message may be executed.
		return nil, tokens, &apiError{agent.ErrFatal, "stopped: " + resp.StopReason}
	}
	var blocks []struct {
		Type  string          `json:"type"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(resp.Content, &blocks); err != nil {
		return nil, tokens, &apiError{agent.ErrTransient, "decode content: " + err.Error()}
	}
	var calls []toolCall
	for _, b := range blocks {
		if b.Type == "tool_use" && resp.StopReason == "tool_use" {
			calls = append(calls, toolCall{id: b.ID, name: b.Name, args: b.Input})
		}
	}
	if len(blocks) > 0 { // the API rejects empty messages
		a.messages = append(a.messages, map[string]any{"role": "assistant", "content": resp.Content})
	}
	return calls, tokens, nil
}

func (a *anthropicConversation) addResults(results []toolResult, note string) {
	content := make([]map[string]any, 0, len(results)+1)
	for _, r := range results {
		content = append(content, map[string]any{"type": "tool_result", "tool_use_id": r.id, "content": r.reply.Text, "is_error": r.reply.IsError})
	}
	if note != "" {
		content = append(content, map[string]any{"type": "text", "text": note})
	}
	a.messages = append(a.messages, map[string]any{"role": "user", "content": content})
}

func (a *anthropicConversation) addUser(text string) {
	a.messages = append(a.messages, map[string]any{"role": "user", "content": text})
}

type openaiConversation struct {
	client
	cfg      Config
	tools    []map[string]any
	messages []any
}

func (o *openaiConversation) next(ctx context.Context) ([]toolCall, int, error) {
	req := map[string]any{
		"model": o.cfg.Model, "max_completion_tokens": o.cfg.MaxTokens,
		"tools": o.tools, "messages": o.messages,
	}
	if o.cfg.Effort != "" {
		req["reasoning_effort"] = o.cfg.Effort
	}
	var resp struct {
		Choices []struct {
			Message      json.RawMessage `json:"message"`
			FinishReason string          `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			Total int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := o.post(ctx, req, &resp); err != nil {
		return nil, 0, err
	}
	if len(resp.Choices) == 0 {
		return nil, resp.Usage.Total, &apiError{agent.ErrTransient, "response has no choices"}
	}
	choice := resp.Choices[0]
	if choice.FinishReason != "tool_calls" && choice.FinishReason != "stop" {
		return nil, resp.Usage.Total, &apiError{agent.ErrFatal, "stopped: " + choice.FinishReason}
	}
	var msg struct {
		ToolCalls []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(choice.Message, &msg); err != nil {
		return nil, resp.Usage.Total, &apiError{agent.ErrTransient, "decode message: " + err.Error()}
	}
	var calls []toolCall
	for _, c := range msg.ToolCalls {
		calls = append(calls, toolCall{id: c.ID, name: c.Function.Name, args: []byte(c.Function.Arguments)})
	}
	o.messages = append(o.messages, choice.Message)
	return calls, resp.Usage.Total, nil
}

func (o *openaiConversation) addResults(results []toolResult, note string) {
	for _, r := range results {
		text := r.reply.Text
		if r.reply.IsError {
			text = "ERROR: " + text
		}
		o.messages = append(o.messages, map[string]any{"role": "tool", "tool_call_id": r.id, "content": text})
	}
	if note != "" {
		o.addUser(note)
	}
}

func (o *openaiConversation) addUser(text string) {
	o.messages = append(o.messages, map[string]any{"role": "user", "content": text})
}

// apiKey reads the key at call time and refuses subscription OAuth tokens, which
// belong to the vendor's own CLI.
func (c Config) apiKey() (string, error) {
	key := os.Getenv(c.APIKeyEnv)
	if key == "" {
		return "", fmt.Errorf("%s is not set", c.APIKeyEnv)
	}
	if strings.HasPrefix(key, "sk-ant-oat") {
		return "", fmt.Errorf("%s holds a Claude subscription OAuth token; use an API key, or the claude CLI backend", c.APIKeyEnv)
	}
	return key, nil
}

func checkBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("base_url: %w", err)
	}
	ip := net.ParseIP(u.Hostname())
	local := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Host == "" || (u.Scheme != "https" && (u.Scheme != "http" || !local)) {
		return fmt.Errorf("base_url %q must be https (http is allowed for localhost only)", raw)
	}
	return nil
}
