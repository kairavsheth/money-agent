package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	vercelDefaultBase      = "https://ai-gateway.vercel.sh"
	vercelDefaultMaxTokens = 4096
)

// Vercel calls Vercel AI Gateway (one key, many vendors; $5 of free credit a month per team).
//
//   - Claude ("anthropic/..." endpoints) goes through the gateway's Anthropic Messages API, so JSON
//     calls and tool loops behave exactly like the Claude API provider.
//   - Every other text model goes through the OpenAI-compatible chat completions endpoint with
//     response_format json_schema; embeddings through /v1/embeddings.
//
// Every request asks the gateway to route only to vendors that don't train on prompts
// (providerOptions.gateway.disallowPromptTraining); with ZDR set it also asks for zero data
// retention. Bank data must never reach a vendor that trains on it, so the free "-free" promo models
// (which may keep prompts for training) are not in models.yaml.
type Vercel struct {
	APIKey  string
	BaseURL string       // default https://ai-gateway.vercel.sh
	ZDR     bool         // also require zero data retention (needs a Pro team or bought credits)
	HTTP    *http.Client // default http.DefaultClient
}

func (v *Vercel) base() string {
	if b := strings.TrimRight(v.BaseURL, "/"); b != "" {
		return b
	}
	return vercelDefaultBase
}

func (v *Vercel) fail(status int, msg string) error {
	return &ProviderError{Provider: "vercel", Status: status, Msg: msg}
}

func isClaudeEndpoint(ep string) bool { return strings.HasPrefix(ep, "anthropic/") }

// claude is the Anthropic client pointed at the gateway. Errors are relabelled as the gateway's.
func (v *Vercel) claude() *Anthropic {
	return &Anthropic{APIKey: v.APIKey, BaseURL: v.base(), HTTP: v.HTTP}
}

func relabel(err error) error {
	var pe *ProviderError
	if errors.As(err, &pe) {
		cp := *pe
		cp.Provider = "vercel"
		return &cp
	}
	return err
}

// Call implements Provider.
func (v *Vercel) Call(ctx context.Context, req Request) (Response, error) {
	if isClaudeEndpoint(req.Model.Endpoint) {
		res, err := v.claude().Call(ctx, req)
		return res, relabel(err)
	}
	switch req.Kind {
	case KindJSON:
		return v.chat(ctx, req)
	case KindEmbed:
		return v.embed(ctx, req)
	}
	return Response{}, v.fail(0, fmt.Sprintf("unsupported kind %q", req.Kind))
}

// Step implements ToolProvider, for Claude only.
func (v *Vercel) Step(ctx context.Context, req StepRequest) (StepResponse, error) {
	if !isClaudeEndpoint(req.Model.Endpoint) {
		return StepResponse{}, v.fail(0, "tool use is only wired for Claude on the gateway")
	}
	res, err := v.claude().Step(ctx, req)
	return res, relabel(err)
}

func (v *Vercel) gatewayOptions() map[string]any {
	g := map[string]any{"disallowPromptTraining": true}
	if v.ZDR {
		g["zeroDataRetention"] = true
	}
	return map[string]any{"gateway": g}
}

func (v *Vercel) chat(ctx context.Context, req Request) (Response, error) {
	if len(req.Schema) == 0 || !json.Valid(req.Schema) {
		return Response{}, v.fail(0, "missing or invalid JSON schema")
	}
	// Some vendors behind the gateway reject bound keywords in structured outputs; the router
	// validates the full schema locally.
	wire, err := stripKeys(req.Schema, "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum",
		"minLength", "maxLength", "minItems", "maxItems")
	if err != nil {
		return Response{}, v.fail(0, "invalid JSON schema")
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = vercelDefaultMaxTokens
	}
	if req.Model.Has(CapReasoning) {
		maxTokens = max(maxTokens, workersAIReasoningMinTokens)
	}
	msgs := []map[string]string{}
	if req.System != "" {
		msgs = append(msgs, map[string]string{"role": "system", "content": req.System})
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": req.Input})
	body := map[string]any{
		"model":      req.Model.Endpoint,
		"messages":   msgs,
		"max_tokens": maxTokens,
		"response_format": map[string]any{"type": "json_schema",
			"json_schema": map[string]any{"name": "output", "schema": json.RawMessage(wire)}},
		"providerOptions": v.gatewayOptions(),
	}
	raw, status, err := v.post(ctx, "/v1/chat/completions", body)
	if err != nil {
		return Response{}, err
	}
	var r struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return Response{}, v.fail(status, "response is not valid JSON")
	}
	text := ""
	if len(r.Choices) > 0 {
		text = r.Choices[0].Message.Content
	}
	in, out := r.Usage.PromptTokens, r.Usage.CompletionTokens
	if in == 0 && out == 0 {
		in = (len(req.System) + len(req.Input)) / 4
		out = (len(text) + 3) / 4
	}
	usage := Response{TokensIn: in, TokensOut: out}
	obj := extractJSONObject(text)
	var compact bytes.Buffer
	if obj == nil || json.Compact(&compact, obj) != nil {
		return usage, v.fail(status, "model output is not a valid JSON object")
	}
	usage.Output = json.RawMessage(compact.Bytes())
	return usage, nil
}

func (v *Vercel) embed(ctx context.Context, req Request) (Response, error) {
	body := map[string]any{"model": req.Model.Endpoint, "input": []string{req.Input},
		"providerOptions": v.gatewayOptions()}
	raw, status, err := v.post(ctx, "/v1/embeddings", body)
	if err != nil {
		return Response{}, err
	}
	var r struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || len(r.Data) == 0 || len(r.Data[0].Embedding) == 0 {
		return Response{}, v.fail(status, "embedding result missing data")
	}
	in := r.Usage.PromptTokens
	if in == 0 {
		in = r.Usage.TotalTokens
	}
	if in == 0 {
		in = max(1, len(req.Input)/4)
	}
	return Response{Embedding: r.Data[0].Embedding, TokensIn: in}, nil
}

// post sends one OpenAI-compatible request and returns the body of a 2xx answer.
func (v *Vercel) post(ctx context.Context, path string, body map[string]any) ([]byte, int, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, 0, v.fail(0, "encode request: "+err.Error())
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, v.base()+path, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, v.fail(0, "build request failed")
	}
	hreq.Header.Set("Authorization", "Bearer "+v.APIKey)
	hreq.Header.Set("Content-Type", "application/json")
	client := v.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(hreq)
	if err != nil {
		return nil, 0, v.fail(0, "transport error: "+sanitizeTransportErr(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, resp.StatusCode, v.fail(resp.StatusCode, "read response failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var env struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			} `json:"error"`
		}
		msg := ""
		if json.Unmarshal(raw, &env) == nil {
			msg = env.Error.Message
			if env.Error.Type != "" && msg != "" {
				msg = env.Error.Type + ": " + msg
			}
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, resp.StatusCode, &ProviderError{Provider: "vercel", Status: resp.StatusCode,
			RateLimited: resp.StatusCode == http.StatusTooManyRequests, Msg: clipMsg(msg)}
	}
	return raw, resp.StatusCode, nil
}
