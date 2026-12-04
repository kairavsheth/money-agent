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
	wire, err := stripKeys(req.Schema, "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum",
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
	payload, err := json.Marshal(body)
	if err != nil {
		return Response{}, &ProviderError{Provider: "bedrock", Msg: "encode request: " + err.Error()}
	}
	base := strings.TrimRight(b.BaseURL, "/")
	if base == "" {
		base = "https://bedrock-runtime." + b.region() + ".amazonaws.com"
	}
	u, err := url.Parse(base + "/model/" + url.PathEscape(req.Model.Endpoint) + "/converse")
	if err != nil {
		return Response{}, &ProviderError{Provider: "bedrock", Msg: "build request failed"}
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(payload))
	if err != nil {
		return Response{}, &ProviderError{Provider: "bedrock", Msg: "build request failed"}
	}
	hreq.Header.Set("content-type", "application/json")
	hreq.Header.Set("accept", "application/json")
	if err := b.authorize(ctx, hreq, payload); err != nil {
		return Response{}, &ProviderError{Provider: "bedrock", Msg: "sign request: " + clipMsg(err.Error())}
	}
	client := b.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(hreq)
	if err != nil {
		return Response{}, &ProviderError{Provider: "bedrock", Msg: "transport error: " + sanitizeTransportErr(err)}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return Response{}, &ProviderError{Provider: "bedrock", Status: resp.StatusCode, Msg: "read response failed"}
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
		return Response{}, &ProviderError{Provider: "bedrock", Status: resp.StatusCode,
			RateLimited: resp.StatusCode == http.StatusTooManyRequests, Msg: clipMsg(msg)}
	}
	var out bedrockResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return Response{}, &ProviderError{Provider: "bedrock", Status: resp.StatusCode, Msg: "response is not valid JSON"}
	}
	usage := Response{TokensIn: out.Usage.InputTokens, TokensOut: out.Usage.OutputTokens}
	switch out.StopReason {
	case "max_tokens", "model_context_window_exceeded":
		return usage, &ProviderError{Provider: "bedrock", Status: resp.StatusCode, Msg: "output truncated: stopReason " + out.StopReason}
	case "content_filtered", "guardrail_intervened", "refusal":
		return usage, &ProviderError{Provider: "bedrock", Status: resp.StatusCode, Msg: "model did not answer: stopReason " + out.StopReason}
	}
	var text strings.Builder
	for _, c := range out.Output.Message.Content {
		if c.Text != nil {
			text.WriteString(*c.Text)
		}
	}
	var compact bytes.Buffer
	t := strings.TrimSpace(text.String())
	if err := json.Compact(&compact, []byte(t)); err != nil || !strings.HasPrefix(t, "{") {
		return usage, &ProviderError{Provider: "bedrock", Status: resp.StatusCode, Msg: "model output is not a valid JSON object"}
	}
	return Response{Output: json.RawMessage(compact.Bytes()), TokensIn: out.Usage.InputTokens, TokensOut: out.Usage.OutputTokens}, nil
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
