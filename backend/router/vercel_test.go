package router

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestVercelChatJSON(t *testing.T) {
	ok := `{"choices":[{"message":{"content":"<think>x</think>{\"a\": \"x\"}"}}],"usage":{"prompt_tokens":11,"completion_tokens":4}}`
	srv := serve(t, 200, ok, func(r *http.Request, body map[string]any) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("auth %q", r.Header.Get("Authorization"))
		}
		if body["model"] != "google/gemma-4-26b-a4b-it" {
			t.Errorf("model %v", body["model"])
		}
		g := body["providerOptions"].(map[string]any)["gateway"].(map[string]any)
		if g["disallowPromptTraining"] != true {
			t.Errorf("no-training not asked: %v", g)
		}
		if _, set := g["zeroDataRetention"]; set {
			t.Errorf("ZDR asked without opting in")
		}
		rf := body["response_format"].(map[string]any)
		if rf["type"] != "json_schema" || !sameJSON(rf["json_schema"].(map[string]any)["schema"]) {
			t.Errorf("response_format %v", rf)
		}
		if body["max_tokens"].(float64) < workersAIReasoningMinTokens {
			t.Errorf("reasoning model got %v tokens", body["max_tokens"])
		}
	})
	defer srv.Close()
	v := &Vercel{APIKey: "k", BaseURL: srv.URL}
	resp, err := v.Call(context.Background(), Request{Model: Model{Endpoint: "google/gemma-4-26b-a4b-it", Capabilities: []string{CapReasoning}},
		Kind: KindJSON, System: "sys", Input: "hello", Schema: json.RawMessage(testSchema), MaxTokens: 200})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Output) != `{"a":"x"}` || resp.TokensIn != 11 || resp.TokensOut != 4 {
		t.Fatalf("got %s %d %d", resp.Output, resp.TokensIn, resp.TokensOut)
	}
}

func TestVercelZDRAndErrors(t *testing.T) {
	srv := serve(t, 429, `{"error":{"message":"slow down","type":"rate_limit_exceeded"}}`, func(r *http.Request, body map[string]any) {
		g := body["providerOptions"].(map[string]any)["gateway"].(map[string]any)
		if g["zeroDataRetention"] != true {
			t.Errorf("ZDR not asked: %v", g)
		}
	})
	defer srv.Close()
	v := &Vercel{APIKey: "k", BaseURL: srv.URL, ZDR: true}
	_, err := v.Call(context.Background(), Request{Model: Model{Endpoint: "openai/gpt-oss-120b"}, Kind: KindJSON, Input: "x", Schema: json.RawMessage(testSchema)})
	pe := asProviderErr(t, err)
	if !pe.RateLimited || pe.Provider != "vercel" || pe.Status != 429 {
		t.Fatalf("got %+v", pe)
	}
	if _, err := v.Call(context.Background(), Request{Model: Model{Endpoint: "openai/whisper-1"}, Kind: KindASR, Audio: []byte{1}}); err == nil {
		t.Fatal("ASR should be unsupported")
	}
}

func TestVercelEmbed(t *testing.T) {
	srv := serve(t, 200, `{"data":[{"embedding":[0.1,0.2,0.3]}],"usage":{"prompt_tokens":3}}`, func(r *http.Request, body map[string]any) {
		if r.URL.Path != "/v1/embeddings" || body["model"] != "alibaba/qwen3-embedding-0.6b" {
			t.Errorf("path %s model %v", r.URL.Path, body["model"])
		}
	})
	defer srv.Close()
	v := &Vercel{APIKey: "k", BaseURL: srv.URL}
	resp, err := v.Call(context.Background(), Request{Model: Model{Endpoint: "alibaba/qwen3-embedding-0.6b"}, Kind: KindEmbed, Input: "words"})
	if err != nil || len(resp.Embedding) != 3 || resp.TokensIn != 3 {
		t.Fatalf("got %+v %v", resp, err)
	}
}

func TestVercelClaudeUsesMessagesAPI(t *testing.T) {
	ok := `{"content":[{"type":"text","text":"{\"a\":\"x\"}"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`
	srv := serve(t, 200, ok, func(r *http.Request, body map[string]any) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "k" || body["model"] != "anthropic/claude-haiku-5.5" {
			t.Errorf("path %s key %q model %v", r.URL.Path, r.Header.Get("x-api-key"), body["model"])
		}
	})
	defer srv.Close()
	v := &Vercel{APIKey: "k", BaseURL: srv.URL}
	resp, err := v.Call(context.Background(), Request{Model: Model{Endpoint: "anthropic/claude-haiku-5.5"}, Kind: KindJSON, Input: "x", Schema: json.RawMessage(testSchema)})
	if err != nil || string(resp.Output) != `{"a":"x"}` {
		t.Fatalf("got %s %v", resp.Output, err)
	}
	var _ ToolProvider = v
	if _, err := v.Step(context.Background(), StepRequest{Model: Model{Endpoint: "openai/gpt-oss-120b"}}); err == nil {
		t.Fatal("tool loops are Claude-only on the gateway")
	}

	bad := serve(t, 400, `{"type":"error","error":{"message":"nope"}}`, nil)
	defer bad.Close()
	v.BaseURL = bad.URL
	_, err = v.Call(context.Background(), Request{Model: Model{Endpoint: "anthropic/claude-haiku-5.5"}, Kind: KindJSON, Input: "x", Schema: json.RawMessage(testSchema)})
	if pe := asProviderErr(t, err); pe.Provider != "vercel" || pe.Status != 400 {
		t.Fatalf("got %+v", pe)
	}
}

func TestFromEnvVercel(t *testing.T) {
	env := map[string]string{"AI_GATEWAY_API_KEY": "k", "AI_GATEWAY_ZDR": "1"}
	r, err := FromEnv(func(k string) string { return env[k] }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := r.Providers["vercel"].(*Vercel)
	if !ok || !v.ZDR || v.APIKey != "k" {
		t.Fatalf("vercel provider %+v", r.Providers["vercel"])
	}
}
