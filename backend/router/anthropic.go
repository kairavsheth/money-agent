package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	anthropicDefaultBase      = "https://api.anthropic.com"
	anthropicVersion          = "2023-06-01"
	anthropicDefaultMaxTokens = 1024
	providerMsgLimit          = 300
)

// Anthropic calls the Claude Messages API. Only KindJSON is supported.
//
// Structured output: the request sets output_config.format = {type: "json_schema", schema: ...},
// the GA structured-outputs feature (no beta header). It is preferred over a forced tool call
// (tool_choice {type: "tool"}) because forced tool_choice returns a 400 on current models such as
// claude-opus-5-5 and claude-sonnet-5-5. The API requires objects in the schema to set
// additionalProperties: false; a schema that breaks the API's rules comes back as a 400, which
// surfaces as a *ProviderError carrying the API message.
type Anthropic struct {
	APIKey  string
	BaseURL string       // default https://api.anthropic.com
	HTTP    *http.Client // default http.DefaultClient
}

type anthropicResponse struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

// Call implements Provider.
func (a *Anthropic) Call(ctx context.Context, req Request) (Response, error) {
	if req.Kind != KindJSON {
		return Response{}, &ProviderError{Provider: "anthropic", Msg: fmt.Sprintf("unsupported kind %q", req.Kind)}
	}
	if len(req.Schema) == 0 || !json.Valid(req.Schema) {
		return Response{}, &ProviderError{Provider: "anthropic", Msg: "missing or invalid JSON schema"}
	}
	// Structured outputs reject some validation keywords (numeric and length bounds). The router
	// validates the full schema locally, so they are dropped from what is sent, not from what is checked.
	wire, err := structuredWire(req.Schema, "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "minLength", "maxLength", "minItems", "maxItems")
	if err != nil {
		return Response{}, &ProviderError{Provider: "anthropic", Msg: "invalid JSON schema"}
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = anthropicDefaultMaxTokens
	}
	body := map[string]any{
		"model":      req.Model.Endpoint,
		"max_tokens": maxTokens,
		"messages":   []map[string]any{{"role": "user", "content": req.Input}},
		"output_config": map[string]any{
			"format": map[string]any{"type": "json_schema", "schema": wire},
		},
	}
	if req.System != "" {
		body["system"] = req.System
	}
	raw, status, err := a.post(ctx, body)
	if err != nil {
		return Response{}, err
	}
	var out anthropicResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return Response{}, &ProviderError{Provider: "anthropic", Status: status, Msg: "response is not valid JSON"}
	}
	// Tokens were spent even when the answer is unusable: report them so the budget counts them.
	usage := Response{TokensIn: out.Usage.InputTokens, TokensOut: out.Usage.OutputTokens}
	switch out.StopReason {
	case "max_tokens":
		return usage, &ProviderError{Provider: "anthropic", Status: status, Msg: "output truncated: stop_reason max_tokens"}
	case "refusal":
		return usage, &ProviderError{Provider: "anthropic", Status: status, Msg: "model refused the request: stop_reason refusal"}
	}
	var text strings.Builder
	for _, c := range out.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	var compact bytes.Buffer
	t := strings.TrimSpace(text.String())
	if err := json.Compact(&compact, []byte(t)); err != nil || !strings.HasPrefix(t, "{") {
		return usage, &ProviderError{Provider: "anthropic", Status: status, Msg: "model output is not a valid JSON object"}
	}
	return Response{
		Output:    json.RawMessage(compact.Bytes()),
		TokensIn:  out.Usage.InputTokens,
		TokensOut: out.Usage.OutputTokens,
	}, nil
}

// clipMsg truncates a provider message to providerMsgLimit characters.
func clipMsg(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > providerMsgLimit {
		return string(r[:providerMsgLimit])
	}
	return string(r)
}

// sanitizeTransportErr returns the error text without the request URL, which could carry secrets.
func sanitizeTransportErr(err error) string {
	if ue, ok := err.(interface{ Unwrap() error }); ok && ue.Unwrap() != nil {
		return clipMsg(ue.Unwrap().Error())
	}
	return clipMsg(err.Error())
}

// anthropicBlock is one content block of a response, kept raw so it goes back unchanged.
type anthropicStepResponse struct {
	Content    []json.RawMessage `json:"content"`
	StopReason string            `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

// Step implements ToolProvider: one Messages API call with tools. The final answer is constrained
// by output_config.format; tool_choice stays auto (forced tool use is refused by current models).
// Assistant content (thinking and tool_use blocks) is sent back verbatim on the next step.
func (a *Anthropic) Step(ctx context.Context, req StepRequest) (StepResponse, error) {
	wire, err := structuredWire(req.Schema, "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "minLength", "maxLength", "minItems", "maxItems")
	if err != nil {
		return StepResponse{}, &ProviderError{Provider: "anthropic", Msg: "invalid JSON schema"}
	}
	var tools []map[string]any
	for _, t := range req.Tools {
		in, err := stripKeys(t.Schema, "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "minLength", "maxLength", "minItems", "maxItems")
		if err != nil {
			return StepResponse{}, &ProviderError{Provider: "anthropic", Msg: "invalid tool schema " + t.Name}
		}
		tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "input_schema": in})
	}
	var msgs []map[string]any
	for _, m := range req.Messages {
		switch {
		case m.Role == "assistant" && len(m.Raw) > 0:
			msgs = append(msgs, map[string]any{"role": "assistant", "content": m.Raw})
		case len(m.Results) > 0:
			var blocks []map[string]any
			for _, r := range m.Results {
				b := map[string]any{"type": "tool_result", "tool_use_id": r.CallID, "content": r.Content}
				if r.IsError {
					b["is_error"] = true
				}
				blocks = append(blocks, b)
			}
			if m.Text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": m.Text})
			}
			msgs = append(msgs, map[string]any{"role": "user", "content": blocks})
		default:
			msgs = append(msgs, map[string]any{"role": m.Role, "content": m.Text})
		}
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = anthropicDefaultMaxTokens
	}
	body := map[string]any{
		"model":         req.Model.Endpoint,
		"max_tokens":    maxTokens,
		"messages":      msgs,
		"output_config": map[string]any{"format": map[string]any{"type": "json_schema", "schema": wire}},
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if req.System != "" {
		body["system"] = req.System
	}
	raw, status, err := a.post(ctx, body)
	if err != nil {
		return StepResponse{}, err
	}
	var out anthropicStepResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return StepResponse{}, &ProviderError{Provider: "anthropic", Status: status, Msg: "response is not valid JSON"}
	}
	res := StepResponse{TokensIn: out.Usage.InputTokens, TokensOut: out.Usage.OutputTokens}
	switch out.StopReason {
	case "max_tokens":
		return res, &ProviderError{Provider: "anthropic", Status: status, Msg: "output truncated: stop_reason max_tokens"}
	case "refusal":
		return res, &ProviderError{Provider: "anthropic", Status: status, Msg: "model refused the request: stop_reason refusal"}
	}
	content, _ := json.Marshal(out.Content)
	res.Raw = content
	var text strings.Builder
	for _, c := range out.Content {
		var b struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(c, &b) != nil {
			continue
		}
		switch b.Type {
		case "tool_use":
			res.Calls = append(res.Calls, ToolCall{ID: b.ID, Name: b.Name, Input: b.Input})
		case "text":
			text.WriteString(b.Text)
		}
	}
	if len(res.Calls) > 0 {
		return res, nil
	}
	t := strings.TrimSpace(text.String())
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(t)); err != nil || !strings.HasPrefix(t, "{") {
		return res, &ProviderError{Provider: "anthropic", Status: status, Msg: "model output is not a valid JSON object"}
	}
	res.Output = json.RawMessage(compact.Bytes())
	return res, nil
}

// post sends one Messages API request and returns the body of a 2xx answer.
func (a *Anthropic) post(ctx context.Context, body map[string]any) ([]byte, int, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, 0, &ProviderError{Provider: "anthropic", Msg: "encode request: " + err.Error()}
	}
	base := strings.TrimRight(a.BaseURL, "/")
	if base == "" {
		base = anthropicDefaultBase
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages", bytes.NewReader(payload))
	if err != nil {
		return nil, 0, &ProviderError{Provider: "anthropic", Msg: "build request failed"}
	}
	hreq.Header.Set("x-api-key", a.APIKey)
	hreq.Header.Set("anthropic-version", anthropicVersion)
	hreq.Header.Set("content-type", "application/json")
	client := a.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(hreq)
	if err != nil {
		return nil, 0, &ProviderError{Provider: "anthropic", Msg: "transport error: " + sanitizeTransportErr(err)}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, resp.StatusCode, &ProviderError{Provider: "anthropic", Status: resp.StatusCode, Msg: "read response failed"}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var env struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		msg := ""
		if json.Unmarshal(raw, &env) == nil {
			msg = env.Error.Message
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, resp.StatusCode, &ProviderError{Provider: "anthropic", Status: resp.StatusCode,
			RateLimited: resp.StatusCode == http.StatusTooManyRequests, Msg: clipMsg(msg)}
	}
	return raw, resp.StatusCode, nil
}
