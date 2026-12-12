package router

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
)

const (
	workersAIDefaultBase      = "https://api.cloudflare.com/client/v4"
	workersAIDefaultMaxTokens = 4096 // the API default is 256, too small for JSON from reasoning models
	// workersAIReasoningMinTokens is the least a reasoning model is given, whatever the task asks.
	workersAIReasoningMinTokens = 2048
)

// WorkersAI calls Cloudflare Workers AI through the REST run endpoint.
//
// Shapes (from the model schemas in cloudflare-docs, src/content/workers-ai-models):
//   - text generation: {messages, response_format:{type:"json_schema", json_schema:<schema>}, max_tokens}.
//     The result is {response: object|string} for JSON mode, or an OpenAI-style {choices[0].message.content,
//     usage:{prompt_tokens, completion_tokens}} (qwen3, gpt-oss), or a Responses-style {output:[{type:"message",
//     content:[{type:"output_text",text}]}], usage:{input_tokens, output_tokens}} (gpt-oss). All are handled.
//   - embeddings (qwen3-embedding): {text: [input]} -> result {data: [[...]], shape: [n, d]}.
//   - ASR (whisper-large-v3-turbo): {audio: <base64 string>} -> result {text, transcription_info:{duration}}.
//   - decisions (Clef, Jev): {state, questions:{name:{type, instructions, criteria}}} -> result with a
//     probability per option of every question (read leniently, decide.go). Output tokens are free.
type WorkersAI struct {
	AccountID string
	Token     string
	BaseURL   string       // default https://api.cloudflare.com/client/v4
	HTTP      *http.Client // default http.DefaultClient
}

type workersAIEnvelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Message string `json:"message"`
	} `json:"errors"`
	Result json.RawMessage `json:"result"`
}

// Call implements Provider.
func (w *WorkersAI) Call(ctx context.Context, req Request) (Response, error) {
	var body map[string]any
	switch req.Kind {
	case KindJSON:
		if len(req.Schema) == 0 || !json.Valid(req.Schema) {
			return Response{}, &ProviderError{Provider: "workers_ai", Msg: "missing or invalid JSON schema"}
		}
		maxTokens := req.MaxTokens
		if maxTokens <= 0 {
			maxTokens = workersAIDefaultMaxTokens
		}
		input := req.Input
		if req.Model.Has(CapReasoning) {
			// A reasoning model spends tokens thinking before it answers: a task's small budget (sized
			// for the JSON alone) cut the answer off and every reading failed.
			maxTokens = max(maxTokens, workersAIReasoningMinTokens)
		}
		if ep := strings.ToLower(req.Model.Endpoint); strings.Contains(ep, "qwen3") && !strings.Contains(ep, "embedding") {
			// Qwen3 thinks by default; extraction needs no thinking, and /no_think turns it off.
			input += "\n/no_think"
		}
		msgs := []map[string]string{}
		if req.System != "" {
			msgs = append(msgs, map[string]string{"role": "system", "content": req.System})
		}
		msgs = append(msgs, map[string]string{"role": "user", "content": input})
		body = map[string]any{
			"messages":        msgs,
			"max_tokens":      maxTokens,
			"response_format": map[string]any{"type": "json_schema", "json_schema": req.Schema},
		}
	case KindEmbed:
		body = map[string]any{"text": []string{req.Input}}
	case KindDecide:
		if len(req.Questions) == 0 {
			return Response{}, &ProviderError{Provider: "workers_ai", Msg: "no questions"}
		}
		body = decisionBody(req.Input, req.Questions)
	case KindASR:
		if len(req.Audio) == 0 {
			return Response{}, &ProviderError{Provider: "workers_ai", Msg: "no audio provided"}
		}
		body = map[string]any{"audio": base64.StdEncoding.EncodeToString(req.Audio)}
	default:
		return Response{}, &ProviderError{Provider: "workers_ai", Msg: fmt.Sprintf("unsupported kind %q", req.Kind)}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Response{}, &ProviderError{Provider: "workers_ai", Msg: "encode request: " + err.Error()}
	}
	base := strings.TrimRight(w.BaseURL, "/")
	if base == "" {
		base = workersAIDefaultBase
	}
	url := base + "/accounts/" + w.AccountID + "/ai/run/" + req.Model.Endpoint
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return Response{}, &ProviderError{Provider: "workers_ai", Msg: "build request failed"}
	}
	hreq.Header.Set("Authorization", "Bearer "+w.Token)
	hreq.Header.Set("Content-Type", "application/json")
	client := w.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(hreq)
	if err != nil {
		return Response{}, &ProviderError{Provider: "workers_ai", Msg: "transport error: " + sanitizeTransportErr(err)}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return Response{}, &ProviderError{Provider: "workers_ai", Status: resp.StatusCode, Msg: "read response failed"}
	}
	var env workersAIEnvelope
	envErr := json.Unmarshal(raw, &env)
	if resp.StatusCode < 200 || resp.StatusCode > 299 || (envErr == nil && !env.Success) {
		msg := ""
		if envErr == nil && len(env.Errors) > 0 {
			msg = env.Errors[0].Message
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return Response{}, &ProviderError{Provider: "workers_ai", Status: resp.StatusCode,
			RateLimited: resp.StatusCode == http.StatusTooManyRequests, Msg: clipMsg(msg)}
	}
	if envErr != nil {
		return Response{}, &ProviderError{Provider: "workers_ai", Status: resp.StatusCode, Msg: "response is not valid JSON"}
	}
	switch req.Kind {
	case KindEmbed:
		return w.parseEmbed(resp.StatusCode, env.Result, req)
	case KindASR:
		return w.parseASR(resp.StatusCode, env.Result)
	case KindDecide:
		d, in, err := parseDecision(env.Result, req.Questions)
		if err != nil {
			return Response{}, w.fail(resp.StatusCode, err.Error())
		}
		if in == 0 {
			in = estimateTokens(req.Input, questionsText(req.Questions))
		}
		return Response{Decision: d, TokensIn: in}, nil
	}
	return w.parseJSON(resp.StatusCode, env.Result, req)
}

func (w *WorkersAI) fail(status int, msg string) error {
	return &ProviderError{Provider: "workers_ai", Status: status, Msg: msg}
}

func (w *WorkersAI) parseEmbed(status int, result json.RawMessage, req Request) (Response, error) {
	var r struct {
		Data  [][]float32 `json:"data"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(result, &r); err != nil || len(r.Data) == 0 || len(r.Data[0]) == 0 {
		return Response{}, w.fail(status, "embedding result missing data")
	}
	in := r.Usage.PromptTokens
	if in == 0 {
		in = r.Usage.TotalTokens
	}
	if in == 0 {
		in = max(1, len(req.Input)/4)
	}
	return Response{Embedding: r.Data[0], TokensIn: in}, nil
}

func (w *WorkersAI) parseASR(status int, result json.RawMessage) (Response, error) {
	var r struct {
		Text string `json:"text"`
		Info struct {
			Duration float64 `json:"duration"`
		} `json:"transcription_info"`
	}
	if err := json.Unmarshal(result, &r); err != nil {
		return Response{}, w.fail(status, "transcription result is not valid")
	}
	out, _ := json.Marshal(strings.TrimSpace(r.Text))
	return Response{Output: out, AudioMS: int64(math.Round(r.Info.Duration * 1000))}, nil
}

type workersAITextResult struct {
	Response json.RawMessage `json:"response"`
	Choices  []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		Text string `json:"text"`
	} `json:"choices"`
	Output []struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		InputTokens      int `json:"input_tokens"`
		OutputTokens     int `json:"output_tokens"`
	} `json:"usage"`
}

var (
	thinkRe = regexp.MustCompile(`(?s)<think>.*?</think>`)
	fenceRe = regexp.MustCompile("(?s)^```[a-zA-Z]*\\s*(.*?)\\s*```$")
)

func (w *WorkersAI) parseJSON(status int, result json.RawMessage, req Request) (Response, error) {
	var r workersAITextResult
	if err := json.Unmarshal(result, &r); err != nil {
		return Response{}, w.fail(status, "text result is not valid")
	}
	var obj json.RawMessage
	text := ""
	if t := bytes.TrimSpace(r.Response); len(t) > 0 && string(t) != "null" {
		if t[0] == '{' {
			obj = t
		} else {
			var s string
			if json.Unmarshal(t, &s) == nil {
				text = s
			}
		}
	}
	if obj == nil && text == "" && len(r.Choices) > 0 {
		text = r.Choices[0].Message.Content
		if text == "" {
			text = r.Choices[0].Text
		}
	}
	if obj == nil && text == "" {
		var sb strings.Builder
		for _, o := range r.Output {
			if o.Type != "message" {
				continue
			}
			for _, c := range o.Content {
				if c.Type == "output_text" || c.Type == "text" {
					sb.WriteString(c.Text)
				}
			}
		}
		text = sb.String()
	}
	if obj == nil {
		obj = extractJSONObject(text)
	}
	in, out := r.Usage.PromptTokens, r.Usage.CompletionTokens
	if in == 0 {
		in = r.Usage.InputTokens
	}
	if out == 0 {
		out = r.Usage.OutputTokens
	}
	if in == 0 && out == 0 {
		in = (len(req.System) + len(req.Input)) / 4
		out = (len(text) + len(obj) + 3) / 4
	}
	// Tokens were spent even when the answer is unusable: report them so the budget counts them.
	usage := Response{TokensIn: in, TokensOut: out}
	var compact bytes.Buffer
	if obj == nil || json.Compact(&compact, obj) != nil {
		return usage, w.fail(status, "model output is not a valid JSON object")
	}
	usage.Output = json.RawMessage(compact.Bytes())
	return usage, nil
}

// extractJSONObject strips <think> blocks and code fences and returns the JSON object in s, or nil.
// A model that wraps its object in a sentence ("Here is the result: {...}") is read too: the
// outermost braces are tried when the whole text isn't an object.
func extractJSONObject(s string) json.RawMessage {
	s = strings.TrimSpace(thinkRe.ReplaceAllString(s, ""))
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		s = strings.TrimSpace(s[i+len("</think>"):]) // a close tag whose open tag the chat template wrote
	}
	if m := fenceRe.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "{") && json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	i, j := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if i < 0 || j <= i || strings.Contains(s[:i], "<think>") {
		return nil // nothing, or an answer cut off while still thinking
	}
	if c := s[i : j+1]; json.Valid([]byte(c)) {
		return json.RawMessage(c)
	}
	return nil
}
