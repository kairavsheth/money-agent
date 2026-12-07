package router

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testSchema = `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`

func sameJSON(got any) bool {
	var want any
	_ = json.Unmarshal([]byte(testSchema), &want)
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	return string(a) == string(b)
}

func serve(t *testing.T, status int, resp string, check func(r *http.Request, body map[string]any)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if check != nil {
			check(r, m)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	}))
}

func asProviderErr(t *testing.T, err error) *ProviderError {
	t.Helper()
	var pe *ProviderError
	if !errors.As(err, &pe) {
		t.Fatalf("want *ProviderError, got %v", err)
	}
	return pe
}

func TestAnthropicCall(t *testing.T) {
	ok := `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"thinking","thinking":""},{"type":"text","text":"{ \"a\": \"x\" }"}],"stop_reason":"end_turn","usage":{"input_tokens":12,"output_tokens":5}}`
	tests := []struct {
		name       string
		kind       Kind
		status     int
		resp       string
		wantOut    string
		wantStatus int
		wantRL     bool
		wantMsg    string
	}{
		{name: "ok", kind: KindJSON, status: 200, resp: ok, wantOut: `{"a":"x"}`},
		{name: "429", kind: KindJSON, status: 429, resp: `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, wantStatus: 429, wantRL: true, wantMsg: "slow down"},
		{name: "500", kind: KindJSON, status: 500, resp: `{"type":"error","error":{"type":"api_error","message":"` + strings.Repeat("x", 500) + `"}}`, wantStatus: 500, wantMsg: strings.Repeat("x", 300)},
		{name: "max_tokens", kind: KindJSON, status: 200, resp: `{"content":[{"type":"text","text":"{\"a\":"}],"stop_reason":"max_tokens","usage":{}}`, wantStatus: 200, wantMsg: "max_tokens"},
		{name: "refusal", kind: KindJSON, status: 200, resp: `{"content":[],"stop_reason":"refusal","usage":{}}`, wantStatus: 200, wantMsg: "refusal"},
		{name: "invalid json", kind: KindJSON, status: 200, resp: `{"content":[{"type":"text","text":"sorry, no"}],"stop_reason":"end_turn","usage":{}}`, wantStatus: 200, wantMsg: "not a valid JSON"},
		{name: "bad kind", kind: KindEmbed, wantStatus: 0, wantMsg: "unsupported"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			srv := serve(t, tc.status, tc.resp, func(r *http.Request, m map[string]any) {
				called = true
				if r.URL.Path != "/v1/messages" || r.Method != "POST" {
					t.Errorf("path/method %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get("x-api-key") != "sk-test" || r.Header.Get("anthropic-version") != "2023-06-01" || r.Header.Get("content-type") != "application/json" {
					t.Errorf("headers %v", r.Header)
				}
				if m["model"] != "claude-x" || m["system"] != "sys" || m["max_tokens"] != float64(1024) {
					t.Errorf("body %v", m)
				}
				msgs := m["messages"].([]any)
				if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" || msgs[0].(map[string]any)["content"] != "hello" {
					t.Errorf("messages %v", msgs)
				}
				f := m["output_config"].(map[string]any)["format"].(map[string]any)
				if f["type"] != "json_schema" {
					t.Errorf("format %v", f)
				}
				if !sameJSON(f["schema"]) {
					t.Errorf("schema not passed through: %v", f["schema"])
				}
			})
			defer srv.Close()
			a := &Anthropic{APIKey: "sk-test", BaseURL: srv.URL}
			resp, err := a.Call(context.Background(), Request{Model: Model{Endpoint: "claude-x"}, Kind: tc.kind, System: "sys", Input: "hello", Schema: json.RawMessage(testSchema)})
			if tc.wantMsg == "" {
				if err != nil {
					t.Fatal(err)
				}
				if string(resp.Output) != tc.wantOut || resp.TokensIn != 12 || resp.TokensOut != 5 {
					t.Fatalf("resp %+v", resp)
				}
				return
			}
			pe := asProviderErr(t, err)
			if pe.Provider != "anthropic" || pe.Status != tc.wantStatus || pe.RateLimited != tc.wantRL || !strings.Contains(pe.Msg, tc.wantMsg) {
				t.Fatalf("err %+v", pe)
			}
			if tc.name == "500" && len(pe.Msg) != 300 {
				t.Fatalf("msg len %d", len(pe.Msg))
			}
			if tc.kind != KindJSON && called {
				t.Fatal("must not call API")
			}
		})
	}
}

func TestAnthropicMaxTokensAndTransport(t *testing.T) {
	srv := serve(t, 200, `{"content":[{"type":"text","text":"{}"}],"stop_reason":"end_turn","usage":{}}`, func(r *http.Request, m map[string]any) {
		if m["max_tokens"] != float64(77) {
			t.Errorf("max_tokens %v", m["max_tokens"])
		}
	})
	a := &Anthropic{APIKey: "k", BaseURL: srv.URL}
	if _, err := a.Call(context.Background(), Request{Kind: KindJSON, Schema: json.RawMessage(testSchema), MaxTokens: 77}); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	_, err := a.Call(context.Background(), Request{Kind: KindJSON, Schema: json.RawMessage(testSchema)})
	pe := asProviderErr(t, err)
	if pe.Status != 0 || pe.RateLimited || strings.Contains(pe.Msg, "k") && strings.Contains(pe.Msg, srv.URL) {
		t.Fatalf("transport err %+v", pe)
	}
}

func TestWorkersAIJSON(t *testing.T) {
	const wantOut = `{"a":"x"}`
	tests := []struct {
		name       string
		status     int
		resp       string
		wantOut    string
		wantIn     int
		wantOutTok int
		wantStatus int
		wantRL     bool
		wantMsg    string
	}{
		{name: "response object", status: 200, resp: `{"success":true,"errors":[],"result":{"response":{"a":"x"},"usage":{"prompt_tokens":20,"completion_tokens":6}}}`, wantOut: wantOut, wantIn: 20, wantOutTok: 6},
		{name: "response string", status: 200, resp: `{"success":true,"result":{"response":"{\"a\": \"x\"}","usage":{"prompt_tokens":1,"completion_tokens":2}}}`, wantOut: wantOut, wantIn: 1, wantOutTok: 2},
		{name: "chat completion with think and fence", status: 200, resp: `{"success":true,"result":{"choices":[{"message":{"role":"assistant","content":"<think>\nhmm {\"b\":1}\n</think>\n` + "```json\\n{\\\"a\\\":\\\"x\\\"}\\n```" + `"}}],"usage":{"prompt_tokens":30,"completion_tokens":9,"total_tokens":39}}}`, wantOut: wantOut, wantIn: 30, wantOutTok: 9},
		{name: "responses style", status: 200, resp: `{"success":true,"result":{"output":[{"type":"reasoning","content":[{"type":"reasoning_text","text":"{\"zzz\":1}"}]},{"type":"message","content":[{"type":"output_text","text":"{\"a\":\"x\"}"}]}],"usage":{"input_tokens":40,"output_tokens":11}}}`, wantOut: wantOut, wantIn: 40, wantOutTok: 11},
		{name: "usage estimated", status: 200, resp: `{"success":true,"result":{"response":{"a":"x"}}}`, wantOut: wantOut, wantIn: (len("sys") + len("hello")) / 4, wantOutTok: 3},
		{name: "429", status: 429, resp: `{"success":false,"errors":[{"code":3040,"message":"rate limited"}],"result":null}`, wantStatus: 429, wantRL: true, wantMsg: "rate limited"},
		{name: "500", status: 500, resp: `oops`, wantStatus: 500, wantMsg: "Internal Server Error"},
		{name: "success false", status: 200, resp: `{"success":false,"errors":[{"message":"JSON Mode couldn't be met"}],"result":null}`, wantStatus: 200, wantMsg: "JSON Mode"},
		{name: "invalid json", status: 200, resp: `{"success":true,"result":{"response":"not json at all"}}`, wantStatus: 200, wantMsg: "not a valid JSON"},
		{name: "object inside prose", status: 200, resp: `{"success":true,"result":{"choices":[{"message":{"content":"Here it is: {\"a\": \"x\"} done"}}],"usage":{"prompt_tokens":1,"completion_tokens":2}}}`, wantOut: wantOut, wantIn: 1, wantOutTok: 2},
		{name: "close tag only", status: 200, resp: `{"success":true,"result":{"choices":[{"message":{"content":"hmm {\"b\":1}</think>\n{\"a\":\"x\"}"}}],"usage":{"prompt_tokens":1,"completion_tokens":2}}}`, wantOut: wantOut, wantIn: 1, wantOutTok: 2},
		{name: "cut off while thinking", status: 200, resp: `{"success":true,"result":{"choices":[{"message":{"content":"<think>maybe {\"b\":1} or"}}],"usage":{"prompt_tokens":1,"completion_tokens":2}}}`, wantStatus: 200, wantMsg: "not a valid JSON"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := serve(t, tc.status, tc.resp, func(r *http.Request, m map[string]any) {
				if r.URL.Path != "/accounts/acc1/ai/run/@cf/qwen/qwen3-30b-a3b-fp8" {
					t.Errorf("path %s", r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer tok" {
					t.Errorf("auth %q", r.Header.Get("Authorization"))
				}
				msgs := m["messages"].([]any)
				if len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" || msgs[1].(map[string]any)["content"] != "hello\n/no_think" {
					t.Errorf("messages %v", msgs)
				}
				rf := m["response_format"].(map[string]any)
				if rf["type"] != "json_schema" || !sameJSON(rf["json_schema"]) {
					t.Errorf("response_format %v", rf)
				}
				if m["max_tokens"] != float64(4096) {
					t.Errorf("max_tokens %v", m["max_tokens"])
				}
			})
			defer srv.Close()
			w := &WorkersAI{AccountID: "acc1", Token: "tok", BaseURL: srv.URL}
			resp, err := w.Call(context.Background(), Request{Model: Model{Endpoint: "@cf/qwen/qwen3-30b-a3b-fp8"}, Kind: KindJSON, System: "sys", Input: "hello", Schema: json.RawMessage(testSchema)})
			if tc.wantMsg == "" {
				if err != nil {
					t.Fatal(err)
				}
				if string(resp.Output) != tc.wantOut || resp.TokensIn != tc.wantIn || resp.TokensOut != tc.wantOutTok {
					t.Fatalf("resp %+v", resp)
				}
				return
			}
			pe := asProviderErr(t, err)
			if pe.Provider != "workers_ai" || pe.Status != tc.wantStatus || pe.RateLimited != tc.wantRL || !strings.Contains(pe.Msg, tc.wantMsg) {
				t.Fatalf("err %+v", pe)
			}
		})
	}
}

func TestWorkersAIEmbed(t *testing.T) {
	srv := serve(t, 200, `{"success":true,"result":{"shape":[1,3],"data":[[0.5,-0.25,1]]}}`, func(r *http.Request, m map[string]any) {
		if r.URL.Path != "/accounts/acc1/ai/run/@cf/qwen/qwen3-embedding-0.6b" {
			t.Errorf("path %s", r.URL.Path)
		}
		txt, _ := m["text"].([]any)
		if len(txt) != 1 || txt[0] != "some words here" {
			t.Errorf("body %v", m)
		}
	})
	defer srv.Close()
	w := &WorkersAI{AccountID: "acc1", Token: "tok", BaseURL: srv.URL}
	resp, err := w.Call(context.Background(), Request{Model: Model{Endpoint: "@cf/qwen/qwen3-embedding-0.6b"}, Kind: KindEmbed, Input: "some words here"})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Embedding) != 3 || resp.Embedding[1] != -0.25 || resp.TokensIn <= 0 {
		t.Fatalf("resp %+v", resp)
	}
	bad := serve(t, 200, `{"success":true,"result":{"data":[]}}`, nil)
	defer bad.Close()
	w.BaseURL = bad.URL
	_, err = w.Call(context.Background(), Request{Model: Model{Endpoint: "m"}, Kind: KindEmbed, Input: "x"})
	if pe := asProviderErr(t, err); pe.Status != 200 {
		t.Fatalf("%+v", pe)
	}
}

func TestWorkersAIASR(t *testing.T) {
	audio := []byte("fake-ogg-bytes")
	srv := serve(t, 200, `{"success":true,"result":{"text":" hello world ","word_count":2,"transcription_info":{"language":"en","duration":12.345}}}`, func(r *http.Request, m map[string]any) {
		if r.URL.Path != "/accounts/acc1/ai/run/@cf/openai/whisper-large-v3-turbo" {
			t.Errorf("path %s", r.URL.Path)
		}
		if m["audio"] != base64.StdEncoding.EncodeToString(audio) {
			t.Errorf("audio %v", m["audio"])
		}
	})
	defer srv.Close()
	w := &WorkersAI{AccountID: "acc1", Token: "tok", BaseURL: srv.URL}
	resp, err := w.Call(context.Background(), Request{Model: Model{Endpoint: "@cf/openai/whisper-large-v3-turbo"}, Kind: KindASR, Audio: audio, AudioMIME: "audio/ogg"})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Output) != `"hello world"` || resp.AudioMS != 12345 {
		t.Fatalf("resp %+v", resp)
	}
	_, err = w.Call(context.Background(), Request{Model: Model{Endpoint: "m"}, Kind: KindASR})
	asProviderErr(t, err)
}

// A reasoning model gets room to think even when the task's budget is small.
func TestWorkersAIReasoningBudget(t *testing.T) {
	for _, tc := range []struct {
		caps []string
		want float64
	}{{[]string{CapJSONSchema, CapReasoning}, 2048}, {[]string{CapJSONSchema}, 400}} {
		srv := serve(t, 200, `{"success":true,"result":{"response":{"a":"x"}}}`, func(r *http.Request, m map[string]any) {
			if m["max_tokens"] != tc.want {
				t.Errorf("caps %v: max_tokens %v, want %v", tc.caps, m["max_tokens"], tc.want)
			}
		})
		w := &WorkersAI{AccountID: "acc1", Token: "tok", BaseURL: srv.URL}
		if _, err := w.Call(context.Background(), Request{Model: Model{Endpoint: "@cf/x/y", Capabilities: tc.caps}, Kind: KindJSON,
			Input: "hello", MaxTokens: 400, Schema: json.RawMessage(testSchema)}); err != nil {
			t.Fatal(err)
		}
		srv.Close()
	}
}
