package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBedrockCall(t *testing.T) {
	ok := `{"output":{"message":{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"hm"}}},{"text":"{ \"a\": \"x\" }"}]}},"stopReason":"end_turn","usage":{"inputTokens":12,"outputTokens":5,"totalTokens":17}}`
	tests := []struct {
		name       string
		status     int
		header     string
		resp       string
		wantOut    string
		wantStatus int
		wantRL     bool
		wantMsg    string
	}{
		{name: "ok", status: 200, resp: ok, wantOut: `{"a":"x"}`},
		{name: "throttled", status: 429, header: "ThrottlingException:http://internal.amazon.com/coral/com.amazon.bedrock/",
			resp: `{"message":"Too many requests"}`, wantStatus: 429, wantRL: true, wantMsg: "ThrottlingException: Too many requests"},
		{name: "validation", status: 400, header: "ValidationException", resp: `{"message":"Schema is too complex."}`,
			wantStatus: 400, wantMsg: "ValidationException: Schema is too complex."},
		{name: "truncated", status: 200, resp: `{"output":{"message":{"content":[{"text":"{\"a\":"}]}},"stopReason":"max_tokens","usage":{"inputTokens":3,"outputTokens":9}}`,
			wantStatus: 200, wantMsg: "output truncated"},
		{name: "filtered", status: 200, resp: `{"output":{"message":{"content":[]}},"stopReason":"content_filtered","usage":{}}`,
			wantStatus: 200, wantMsg: "did not answer"},
		{name: "object wrapped in words", status: 200, resp: `{"output":{"message":{"content":[{"reasoningContent":{"reasoningText":{"text":"hm"}}},{"text":"**Parsed** {\"a\": \"x\"} done"}]}},"stopReason":"end_turn","usage":{}}`,
			wantOut: `{"a":"x"}`},
		{name: "not json", status: 200, resp: `{"output":{"message":{"content":[{"text":"sure!"}]}},"stopReason":"end_turn","usage":{}}`,
			wantStatus: 200, wantMsg: "not a valid JSON object"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath, gotAuth string
			var gotBody map[string]any
			inner := serve(t, tc.status, tc.resp, func(r *http.Request, body map[string]any) {
				gotPath, gotAuth, gotBody = r.URL.EscapedPath(), r.Header.Get("Authorization"), body
			})
			inner.Close()
			srv := httptest.NewServer(withHeader(inner.Config.Handler, "x-amzn-ErrorType", tc.header))
			defer srv.Close()
			b := &Bedrock{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret", BaseURL: srv.URL,
				now: func() time.Time { return time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC) }}
			schema := json.RawMessage(`{"type":"object","properties":{"a":{"type":"string","maxLength":5}},"required":["a"],"additionalProperties":false}`)
			out, err := b.Call(context.Background(), Request{Model: Model{Endpoint: "global.anthropic.claude-haiku-5-5"},
				Kind: KindJSON, System: "sys", Input: "in", Schema: schema, MaxTokens: 77})
			if gotPath != "/model/global.anthropic.claude-haiku-5-5/converse" {
				t.Errorf("path %q", gotPath)
			}
			if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261204/ap-south-1/bedrock/aws4_request") {
				t.Errorf("auth %q", gotAuth)
			}
			if tc.name == "ok" {
				if err != nil {
					t.Fatal(err)
				}
				if string(out.Output) != tc.wantOut || out.TokensIn != 12 || out.TokensOut != 5 {
					t.Errorf("got %s %d/%d", out.Output, out.TokensIn, out.TokensOut)
				}
				js := gotBody["outputConfig"].(map[string]any)["textFormat"].(map[string]any)["structure"].(map[string]any)["jsonSchema"].(map[string]any)
				s, _ := js["schema"].(string)
				if !sameJSON(json.RawMessage(s)) {
					t.Errorf("schema sent %s", s)
				}
				if gotBody["inferenceConfig"].(map[string]any)["maxTokens"].(float64) != 77 {
					t.Errorf("maxTokens %v", gotBody["inferenceConfig"])
				}
				if gotBody["system"].([]any)[0].(map[string]any)["text"] != "sys" {
					t.Errorf("system %v", gotBody["system"])
				}
				return
			}
			if tc.wantOut != "" {
				if err != nil || string(out.Output) != tc.wantOut {
					t.Errorf("got %s, %v; want %s", out.Output, err, tc.wantOut)
				}
				return
			}
			pe := asProviderErr(t, err)
			if pe.Status != tc.wantStatus || pe.RateLimited != tc.wantRL || !strings.Contains(pe.Msg, tc.wantMsg) {
				t.Errorf("got %+v", pe)
			}
		})
	}
}

func withHeader(h http.Handler, k, v string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v != "" {
			w.Header().Set(k, v)
		}
		h.ServeHTTP(w, r)
	})
}

func TestBedrockAPIKeyAndEscaping(t *testing.T) {
	var gotPath, gotAuth string
	srv := serve(t, 200, `{"output":{"message":{"content":[{"text":"{\"a\":\"x\"}"}]}},"stopReason":"end_turn","usage":{}}`,
		func(r *http.Request, _ map[string]any) {
			gotPath, gotAuth = r.URL.EscapedPath(), r.Header.Get("Authorization")
		})
	defer srv.Close()
	b := &Bedrock{APIKey: "bedrock-key", BaseURL: srv.URL}
	if _, err := b.Call(context.Background(), Request{Model: Model{Endpoint: "anthropic.claude-x-v1:0"}, Kind: KindJSON,
		Input: "in", Schema: json.RawMessage(testSchema)}); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer bedrock-key" {
		t.Errorf("auth %q", gotAuth)
	}
	if gotPath != "/model/anthropic.claude-x-v1:0/converse" && gotPath != "/model/anthropic.claude-x-v1%3A0/converse" {
		t.Errorf("path %q", gotPath)
	}
}

func TestBedrockRejectsOtherKinds(t *testing.T) {
	_, err := (&Bedrock{APIKey: "k"}).Call(context.Background(), Request{Kind: KindEmbed, Input: "x"})
	if pe := asProviderErr(t, err); !strings.Contains(pe.Msg, "unsupported kind") {
		t.Errorf("got %v", pe)
	}
}

func TestBedrockFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if bedrockFromEnv(env(nil), nil) != nil {
		t.Error("no credentials should leave Bedrock off")
	}
	if bedrockFromEnv(env(map[string]string{"BEDROCK_ACCESS_KEY_ID": "a"}), nil) != nil {
		t.Error("an access key without its secret should leave Bedrock off")
	}
	b := bedrockFromEnv(env(map[string]string{"BEDROCK_ACCESS_KEY_ID": "a", "BEDROCK_SECRET_ACCESS_KEY": "s", "BEDROCK_REGION": "us-east-1"}), nil)
	if b == nil || b.region() != "us-east-1" {
		t.Errorf("got %+v", b)
	}
	if b := bedrockFromEnv(env(map[string]string{"BEDROCK_API_KEY": "k"}), nil); b == nil || b.region() != "ap-south-1" {
		t.Errorf("got %+v", b)
	}
}

func TestDefaultConfigClaudeRoutes(t *testing.T) {
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	// The anthropic provider is off (no key planned), so Claude goes through Bedrock alone.
	if _, ok := cfg.Providers["anthropic"]; ok {
		t.Error("anthropic provider should be commented out")
	}
	for _, id := range []string{"claude-haiku-5-5", "claude-sonnet-5-5"} {
		m := cfg.Models[id]
		if len(m.Routes) != 1 || m.Routes[0].Provider != "bedrock" || m.Routes[0].Endpoint != "global.anthropic."+id {
			t.Errorf("%s routes %+v", id, m.Routes)
		}
		if m.Provider != "bedrock" || m.Endpoint != "global.anthropic."+id {
			t.Errorf("%s first route not mirrored: %s %s", id, m.Provider, m.Endpoint)
		}
	}
	for id, want := range map[string][]string{
		"gpt-oss-120b":    {"workers_ai", "vercel", "bedrock"},
		"gemma-4-26b-a4b": {"workers_ai", "vercel"},
		"gpt-6-luna":      {"bedrock"},
		"gpt-6-sol":       {"bedrock"},
		"gpt-5-nano":      {"vercel"},
	} {
		var got []string
		for _, rt := range cfg.Models[id].Routes {
			got = append(got, rt.Provider)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s routes %v, want %v", id, got, want)
		}
	}
}

func TestJSONObject(t *testing.T) {
	for in, want := range map[string]string{
		` {"a": 1} `:                 `{"a":1}`,
		"```json\n{\"a\": [1]}\n```": `{"a":[1]}`,
		`Parsed: {"a":{"b":2}}.`:     `{"a":{"b":2}}`,
		`no object`:                  ``,
		`} backwards {`:              ``,
		`{"a": 1`:                    ``,
	} {
		got, ok := jsonObject(in)
		if string(got) != want || ok != (want != "") {
			t.Errorf("jsonObject(%q) = %s, %v; want %s", in, got, ok, want)
		}
	}
}
