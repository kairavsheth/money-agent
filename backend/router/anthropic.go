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
	wire, err := stripKeys(req.Schema, "minimum", "maximum", "minLength", "maxLength", "minItems", "maxItems")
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
	payload, err := json.Marshal(body)
	if err != nil {
		return Response{}, &ProviderError{Provider: "anthropic", Msg: "encode request: " + err.Error()}
	}
	base := strings.TrimRight(a.BaseURL, "/")
	if base == "" {
		base = anthropicDefaultBase
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages", bytes.NewReader(payload))
	if err != nil {
		return Response{}, &ProviderError{Provider: "anthropic", Msg: "build request failed"}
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
		return Response{}, &ProviderError{Provider: "anthropic", Msg: "transport error: " + sanitizeTransportErr(err)}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return Response{}, &ProviderError{Provider: "anthropic", Status: resp.StatusCode, Msg: "read response failed"}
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
		return Response{}, &ProviderError{Provider: "anthropic", Status: resp.StatusCode,
			RateLimited: resp.StatusCode == http.StatusTooManyRequests, Msg: clipMsg(msg)}
	}
	var out anthropicResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return Response{}, &ProviderError{Provider: "anthropic", Status: resp.StatusCode, Msg: "response is not valid JSON"}
	}
	// Tokens were spent even when the answer is unusable: report them so the budget counts them.
	usage := Response{TokensIn: out.Usage.InputTokens, TokensOut: out.Usage.OutputTokens}
	switch out.StopReason {
	case "max_tokens":
		return usage, &ProviderError{Provider: "anthropic", Status: resp.StatusCode, Msg: "output truncated: stop_reason max_tokens"}
	case "refusal":
		return usage, &ProviderError{Provider: "anthropic", Status: resp.StatusCode, Msg: "model refused the request: stop_reason refusal"}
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
		return usage, &ProviderError{Provider: "anthropic", Status: resp.StatusCode, Msg: "model output is not a valid JSON object"}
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
