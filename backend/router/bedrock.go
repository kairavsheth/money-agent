package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

const (
	bedrockDefaultRegion    = "ap-south-1"
	bedrockDefaultMaxTokens = 1024
	bedrockSchemaName       = "output"
)

// Bedrock calls Amazon Bedrock's Converse API (bedrock-runtime). Only KindJSON is supported.
//
// Converse is the same request shape for every model Bedrock hosts, so a non-Claude model is one
// models.yaml entry. The model's endpoint is a model ID or an inference profile ID; the Claude entries
// use global cross-Region profiles (global.anthropic.*) because ap-south-1, the Region nearest the
// service, serves Claude 5.5 only through them.
//
// Structured output: outputConfig.textFormat = {type: "json_schema", structure: {jsonSchema:
// {schema: <the schema as a JSON string>, name}}}. Bedrock needs additionalProperties: false on every
// object and rejects numeric and length bounds; like the Anthropic client, the bounds are dropped
// from what is sent and still enforced by the router. The first call with a new schema compiles a
// grammar (up to about 90 seconds); compiled grammars are cached for 24 hours.
//
// Auth is either a Bedrock API key (APIKey, sent as a bearer token) or IAM access keys
// (AccessKeyID/SecretAccessKey, optional SessionToken) that sign each request with SigV4.
type Bedrock struct {
	Region          string // default ap-south-1
	APIKey          string // Bedrock API key; used instead of access keys when set
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	BaseURL         string       // default https://bedrock-runtime.<region>.amazonaws.com
	HTTP            *http.Client // default http.DefaultClient
	now             func() time.Time
}

type bedrockResponse struct {
	Output struct {
		Message struct {
			Content []struct {
				Text *string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	} `json:"output"`
	StopReason string `json:"stopReason"`
	Usage      struct {
		InputTokens  int `json:"inputTokens"`
		OutputTokens int `json:"outputTokens"`
	} `json:"usage"`
}

func (b *Bedrock) region() string {
	if b.Region == "" {
		return bedrockDefaultRegion
	}
	return b.Region
}

// Call implements Provider.
func (b *Bedrock) Call(ctx context.Context, req Request) (Response, error) {
	if req.Kind != KindJSON {
		return Response{}, &ProviderError{Provider: "bedrock", Msg: fmt.Sprintf("unsupported kind %q", req.Kind)}
	}
	if len(req.Schema) == 0 || !json.Valid(req.Schema) {
		return Response{}, &ProviderError{Provider: "bedrock", Msg: "missing or invalid JSON schema"}
	}
	wire, err := b.wireSchema(req.Model, req.Schema, "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum",
		"multipleOf", "minLength", "maxLength", "minItems", "maxItems")
	if err != nil {
		return Response{}, &ProviderError{Provider: "bedrock", Msg: "invalid JSON schema"}
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = bedrockDefaultMaxTokens
	}
	body := map[string]any{
		"messages":        []map[string]any{{"role": "user", "content": []map[string]string{{"text": req.Input}}}},
		"inferenceConfig": map[string]any{"maxTokens": maxTokens},
		"outputConfig": map[string]any{
			"textFormat": map[string]any{
				"type": "json_schema",
				"structure": map[string]any{
					"jsonSchema": map[string]any{"schema": string(wire), "name": bedrockSchemaName},
				},
			},
		},
	}
	if req.System != "" {
		body["system"] = []map[string]string{{"text": req.System}}
	}
	raw, status, err := b.post(ctx, req.Model.Endpoint, body)
	if err != nil {
		return Response{}, err
	}
	var out bedrockResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return Response{}, &ProviderError{Provider: "bedrock", Status: status, Msg: "response is not valid JSON"}
	}
	usage := Response{TokensIn: out.Usage.InputTokens, TokensOut: out.Usage.OutputTokens}
	switch out.StopReason {
	case "max_tokens", "model_context_window_exceeded":
		return usage, &ProviderError{Provider: "bedrock", Status: status, Msg: "output truncated: stopReason " + out.StopReason}
	case "content_filtered", "guardrail_intervened", "refusal":
		return usage, &ProviderError{Provider: "bedrock", Status: status, Msg: "model did not answer: stopReason " + out.StopReason}
	}
	var text strings.Builder
	for _, c := range out.Output.Message.Content {
		if c.Text != nil {
			text.WriteString(*c.Text)
		}
	}
	obj, ok := jsonObject(text.String())
	if !ok {
		return usage, &ProviderError{Provider: "bedrock", Status: status, Msg: "model output is not a valid JSON object"}
	}
	return Response{Output: obj, TokensIn: out.Usage.InputTokens, TokensOut: out.Usage.OutputTokens}, nil
}

// jsonObject returns the model's answer as one compact JSON object. Claude and the GPT models keep
// to outputConfig.textFormat, but some open-weights models on Bedrock (gpt-oss) ignore it and wrap
// the object in a few words or a code fence, so the text from the first "{" to the last "}" is used
// when the whole answer is not an object. The router still validates it against the full schema.
func jsonObject(s string) (json.RawMessage, bool) {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "{") {
		i, j := strings.Index(t, "{"), strings.LastIndex(t, "}")
		if i < 0 || j < i {
			return nil, false
		}
		t = t[i : j+1]
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(t)); err != nil {
		return nil, false
	}
	return json.RawMessage(compact.Bytes()), true
}

// authorize adds the bearer API key, or else a SigV4 signature for service "bedrock".
func (b *Bedrock) authorize(ctx context.Context, r *http.Request, payload []byte) error {
	if b.APIKey != "" {
		r.Header.Set("authorization", "Bearer "+b.APIKey)
		return nil
	}
	now := time.Now
	if b.now != nil {
		now = b.now
	}
	sum := sha256.Sum256(payload)
	creds := aws.Credentials{AccessKeyID: b.AccessKeyID, SecretAccessKey: b.SecretAccessKey, SessionToken: b.SessionToken}
	return v4.NewSigner().SignHTTP(ctx, creds, r, hex.EncodeToString(sum[:]), "bedrock", b.region(), now().UTC())
}

// post sends one Converse request and returns the body of a 2xx answer.
func (b *Bedrock) post(ctx context.Context, endpoint string, body map[string]any) ([]byte, int, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, 0, &ProviderError{Provider: "bedrock", Msg: "encode request: " + err.Error()}
	}
	base := strings.TrimRight(b.BaseURL, "/")
	if base == "" {
		base = "https://bedrock-runtime." + b.region() + ".amazonaws.com"
	}
	u, err := url.Parse(base + "/model/" + url.PathEscape(endpoint) + "/converse")
	if err != nil {
		return nil, 0, &ProviderError{Provider: "bedrock", Msg: "build request failed"}
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, 0, &ProviderError{Provider: "bedrock", Msg: "build request failed"}
	}
	hreq.Header.Set("content-type", "application/json")
	hreq.Header.Set("accept", "application/json")
	if err := b.authorize(ctx, hreq, payload); err != nil {
		return nil, 0, &ProviderError{Provider: "bedrock", Msg: "sign request: " + clipMsg(err.Error())}
	}
	client := b.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(hreq)
	if err != nil {
		return nil, 0, &ProviderError{Provider: "bedrock", Msg: "transport error: " + sanitizeTransportErr(err)}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, resp.StatusCode, &ProviderError{Provider: "bedrock", Status: resp.StatusCode, Msg: "read response failed"}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var env struct {
			Message  string `json:"message"`
			MessageU string `json:"Message"`
		}
		msg := ""
		if json.Unmarshal(raw, &env) == nil {
			msg = env.Message
			if msg == "" {
				msg = env.MessageU
			}
		}
		if t := resp.Header.Get("x-amzn-ErrorType"); t != "" {
			t, _, _ = strings.Cut(t, ":")
			msg = strings.TrimSpace(t + ": " + msg)
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, resp.StatusCode, &ProviderError{Provider: "bedrock", Status: resp.StatusCode,
			RateLimited: resp.StatusCode == http.StatusTooManyRequests, Msg: clipMsg(msg)}
	}
	return raw, resp.StatusCode, nil
}

// Step implements ToolProvider with Converse's toolConfig. The final answer uses the same
// outputConfig.textFormat as Call; assistant content goes back verbatim on the next step.
func (b *Bedrock) Step(ctx context.Context, req StepRequest) (StepResponse, error) {
	strip := []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minLength", "maxLength", "minItems", "maxItems"}
	wire, err := b.wireSchema(req.Model, req.Schema, strip...)
	if err != nil {
		return StepResponse{}, &ProviderError{Provider: "bedrock", Msg: "invalid JSON schema"}
	}
	var tools []map[string]any
	for _, t := range req.Tools {
		in, err := stripKeys(t.Schema, strip...)
		if err != nil {
			return StepResponse{}, &ProviderError{Provider: "bedrock", Msg: "invalid tool schema " + t.Name}
		}
		tools = append(tools, map[string]any{"toolSpec": map[string]any{
			"name": t.Name, "description": t.Description, "inputSchema": map[string]any{"json": in}}})
	}
	var msgs []map[string]any
	for _, m := range req.Messages {
		switch {
		case m.Role == "assistant" && len(m.Raw) > 0:
			msgs = append(msgs, map[string]any{"role": "assistant", "content": m.Raw})
		case len(m.Results) > 0:
			var blocks []map[string]any
			for _, r := range m.Results {
				tr := map[string]any{"toolUseId": r.CallID, "content": []map[string]string{{"text": r.Content}}}
				if r.IsError {
					tr["status"] = "error"
				}
				blocks = append(blocks, map[string]any{"toolResult": tr})
			}
			if m.Text != "" {
				blocks = append(blocks, map[string]any{"text": m.Text})
			}
			msgs = append(msgs, map[string]any{"role": "user", "content": blocks})
		default:
			msgs = append(msgs, map[string]any{"role": m.Role, "content": []map[string]string{{"text": m.Text}}})
		}
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = bedrockDefaultMaxTokens
	}
	body := map[string]any{
		"messages":        msgs,
		"inferenceConfig": map[string]any{"maxTokens": maxTokens},
		"outputConfig": map[string]any{"textFormat": map[string]any{"type": "json_schema",
			"structure": map[string]any{"jsonSchema": map[string]any{"schema": string(wire), "name": bedrockSchemaName}}}},
	}
	if len(tools) > 0 {
		body["toolConfig"] = map[string]any{"tools": tools, "toolChoice": map[string]any{"auto": map[string]any{}}}
	}
	if req.System != "" {
		body["system"] = []map[string]string{{"text": req.System}}
	}
	raw, status, err := b.post(ctx, req.Model.Endpoint, body)
	if err != nil {
		return StepResponse{}, err
	}
	var out struct {
		Output struct {
			Message struct {
				Content []json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"output"`
		StopReason string `json:"stopReason"`
		Usage      struct {
			InputTokens  int `json:"inputTokens"`
			OutputTokens int `json:"outputTokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return StepResponse{}, &ProviderError{Provider: "bedrock", Status: status, Msg: "response is not valid JSON"}
	}
	res := StepResponse{TokensIn: out.Usage.InputTokens, TokensOut: out.Usage.OutputTokens}
	switch out.StopReason {
	case "max_tokens", "model_context_window_exceeded":
		return res, &ProviderError{Provider: "bedrock", Status: status, Msg: "output truncated: stopReason " + out.StopReason}
	case "content_filtered", "guardrail_intervened", "refusal":
		return res, &ProviderError{Provider: "bedrock", Status: status, Msg: "model did not answer: stopReason " + out.StopReason}
	}
	res.Raw, _ = json.Marshal(out.Output.Message.Content)
	var text strings.Builder
	for _, c := range out.Output.Message.Content {
		var blk struct {
			Text    *string `json:"text"`
			ToolUse *struct {
				ToolUseID string          `json:"toolUseId"`
				Name      string          `json:"name"`
				Input     json.RawMessage `json:"input"`
			} `json:"toolUse"`
		}
		if json.Unmarshal(c, &blk) != nil {
			continue
		}
		if blk.ToolUse != nil {
			res.Calls = append(res.Calls, ToolCall{ID: blk.ToolUse.ToolUseID, Name: blk.ToolUse.Name, Input: blk.ToolUse.Input})
		} else if blk.Text != nil {
			text.WriteString(*blk.Text)
		}
	}
	if len(res.Calls) > 0 {
		return res, nil
	}
	obj, ok := jsonObject(text.String())
	if !ok {
		return res, &ProviderError{Provider: "bedrock", Status: status, Msg: "model output is not a valid JSON object"}
	}
	res.Output = obj
	return res, nil
}

// wireSchema strips keywords Bedrock refuses; Claude models also get enum nodes without a type list
// (structuredWire). Other models keep the type: they accept the original shape.
func (b *Bedrock) wireSchema(m Model, raw json.RawMessage, keys ...string) (json.RawMessage, error) {
	if strings.Contains(m.Endpoint, "anthropic.") {
		return structuredWire(raw, keys...)
	}
	return stripKeys(raw, keys...)
}
