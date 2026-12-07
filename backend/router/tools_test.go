package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

const toolModels = `
providers:
  - {name: a, monthly_cap_usd: "5"}
  - {name: b, monthly_cap_usd: "5"}
models:
  - {id: small, provider: a, endpoint: small-v1, price_in: "0.1", price_out: "0.5", context_tokens: 100000,
     capabilities: [json_schema, tools], status: active, latency_ms: 500}
  - {id: large, provider: b, endpoint: large-v1, price_in: "2", price_out: "10", context_tokens: 100000,
     capabilities: [json_schema, tools], status: active, latency_ms: 2000}
`

const toolTasks = `
tasks:
  - {id: chat, needs: [json_schema, tools], risk: text, latency_ms: 3000, quality_floor: 0.8, shadow_rate: 0,
     max_tokens: 2000, candidates: [small, large]}
`

const answerSchema = `{"type":"object","additionalProperties":false,"required":["answer"],"properties":{"answer":{"type":"string"}}}`

var sumTool = Tool{Name: "sum_spend", Description: "Total spend",
	Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["category"],"properties":{"category":{"type":"string"}}}`)}

// scripted plays a fixed list of steps per model and records each request.
type scripted struct {
	mu    sync.Mutex
	steps map[string][]func(StepRequest) (StepResponse, error)
	reqs  map[string][]StepRequest
}

func (s *scripted) Call(context.Context, Request) (Response, error) {
	return Response{}, errors.New("not used")
}

func (s *scripted) Step(_ context.Context, req StepRequest) (StepResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs[req.Model.ID] = append(s.reqs[req.Model.ID], req)
	q := s.steps[req.Model.ID]
	if len(q) == 0 {
		return StepResponse{}, &ProviderError{Provider: req.Model.Provider, Status: 500, Msg: "no script"}
	}
	s.steps[req.Model.ID] = q[1:]
	return q[0](req)
}

func call(id, name, input string) func(StepRequest) (StepResponse, error) {
	return func(StepRequest) (StepResponse, error) {
		return StepResponse{Raw: json.RawMessage(`[{"type":"tool_use","id":"` + id + `"}]`),
			Calls: []ToolCall{{ID: id, Name: name, Input: json.RawMessage(input)}}, TokensIn: 500, TokensOut: 50}, nil
	}
}

func final(out string) func(StepRequest) (StepResponse, error) {
	return func(StepRequest) (StepResponse, error) {
		return StepResponse{Raw: json.RawMessage(`[{"type":"text"}]`), Output: json.RawMessage(out), TokensIn: 600, TokensOut: 40}, nil
	}
}

func newToolIT(t *testing.T) (*Router, *scripted, int64, *testdb.DB) {
	t.Helper()
	d := testdb.New(t)
	cfg, err := ParseConfig([]byte(toolModels), []byte(toolTasks))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var hh int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, _, err = household.Create(ctx, tx, "Test", "Admin")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s := &scripted{steps: map[string][]func(StepRequest) (StepResponse, error){}, reqs: map[string][]StepRequest{}}
	now := time.Date(2026, 12, 7, 21, 0, 0, 0, IST)
	r := &Router{Cfg: cfg, Sys: d.Sys, Providers: map[string]Provider{"a": s, "b": s}, Now: func() time.Time { return now }}
	return r, s, hh, d
}

func TestIntegrationToolLoop(t *testing.T) {
	r, s, hh, d := newToolIT(t)
	s.steps["small"] = []func(StepRequest) (StepResponse, error){
		call("t1", "sum_spend", `{"category":"food"}`),
		final(`{"answer":"₹4,500 on food this month."}`),
	}
	var ran []string
	res, err := r.RunTools(context.Background(), Converse{HouseholdID: hh, Task: "chat", Subject: "ask:1",
		System: "Answer from tools.", Input: "how much on food?", Tools: []Tool{sumTool}, Schema: json.RawMessage(answerSchema),
		Run: func(_ context.Context, c ToolCall) (string, error) {
			ran = append(ran, c.Name+string(c.Input))
			return `{"total":"₹4,500"}`, nil
		},
		Check: func(out json.RawMessage, toolText string) error {
			if !strings.Contains(toolText, "₹4,500") {
				return errors.New("figure not from a tool")
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Model != "small" || res.Steps != 2 || res.ToolCalls != 1 || fmt.Sprint(ran) != `[sum_spend{"category":"food"}]` {
		t.Fatalf("res %+v ran %v", res, ran)
	}
	// The second step sent the assistant's own blocks back and then the tool result.
	second := s.reqs["small"][1].Messages
	if len(second) != 3 || string(second[1].Raw) != `[{"type":"tool_use","id":"t1"}]` || second[2].Results[0].CallID != "t1" {
		t.Fatalf("second step messages %+v", second)
	}
	var n int
	d.Sys.QueryRow(context.Background(), `SELECT count(*) FROM model_call WHERE task_id = 'chat' AND outcome = 'ok' AND subject = 'ask:1'`).Scan(&n)
	if n != 2 {
		t.Fatalf("model_call rows %d, want one per step", n)
	}
}

func TestIntegrationToolLoopBadInputAndCheckRetry(t *testing.T) {
	r, s, hh, _ := newToolIT(t)
	s.steps["small"] = []func(StepRequest) (StepResponse, error){
		call("t1", "sum_spend", `{"cat":"food"}`), // wrong input: goes back as an error, not run
		call("t2", "nope", `{}`),                  // unknown tool
		final(`{"answer":"₹9,999 on food."}`),     // figure no tool returned: told once
		call("t3", "sum_spend", `{"category":"food"}`),
		final(`{"answer":"₹4,500 on food."}`),
	}
	runs := 0
	res, err := r.RunTools(context.Background(), Converse{HouseholdID: hh, Task: "chat", Input: "food?", Tools: []Tool{sumTool},
		Schema: json.RawMessage(answerSchema),
		Run: func(context.Context, ToolCall) (string, error) {
			runs++
			return `{"total":"₹4,500"}`, nil
		},
		Check: func(out json.RawMessage, toolText string) error {
			var a struct{ Answer string }
			json.Unmarshal(out, &a)
			if strings.Contains(a.Answer, "₹9,999") {
				return errors.New("₹9,999 is not in any tool result")
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if runs != 1 || res.Steps != 5 {
		t.Fatalf("runs %d steps %d", runs, res.Steps)
	}
	m := s.reqs["small"][1].Messages
	if r := m[len(m)-1].Results; len(r) != 1 || !r[0].IsError || !strings.Contains(r[0].Content, "schema") {
		t.Fatalf("bad input result %+v", r)
	}
	m = s.reqs["small"][3].Messages
	if last := m[len(m)-1]; !strings.Contains(last.Text, "₹9,999 is not in any tool result") {
		t.Fatalf("check feedback %+v", last)
	}
}

func TestIntegrationToolLoopStepsUpOnBadAnswer(t *testing.T) {
	r, s, hh, _ := newToolIT(t)
	s.steps["small"] = []func(StepRequest) (StepResponse, error){final(`{"wrong":1}`)}
	s.steps["large"] = []func(StepRequest) (StepResponse, error){final(`{"answer":"ok"}`)}
	res, err := r.RunTools(context.Background(), Converse{HouseholdID: hh, Task: "chat", Input: "hi", Schema: json.RawMessage(answerSchema),
		Run: func(context.Context, ToolCall) (string, error) { return "", nil }})
	if err != nil || res.Model != "large" {
		t.Fatalf("res %+v err %v", res, err)
	}
}

func TestIntegrationToolLoopStepLimit(t *testing.T) {
	r, s, hh, _ := newToolIT(t)
	for i := 0; i < 3; i++ {
		s.steps["small"] = append(s.steps["small"], call(fmt.Sprint("t", i), "sum_spend", `{"category":"x"}`))
	}
	s.steps["small"] = append(s.steps["small"], final(`{"answer":"done"}`))
	res, err := r.RunTools(context.Background(), Converse{HouseholdID: hh, Task: "chat", Input: "hi", Tools: []Tool{sumTool},
		Schema: json.RawMessage(answerSchema), MaxSteps: 2,
		Run: func(context.Context, ToolCall) (string, error) { return "{}", nil }})
	// Step 3 asks for a tool after the limit: its calls are not run, and the loop ends without an answer.
	if err == nil {
		t.Fatalf("want no answer past the step limit, got %+v", res)
	}
	last := s.reqs["small"][2].Messages
	if !strings.Contains(last[len(last)-1].Text, "Answer now") {
		t.Fatalf("last step was not told to answer: %+v", last[len(last)-1])
	}
}

func TestAnthropicStep(t *testing.T) {
	var got map[string]any
	step := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &got)
		step++
		if step == 1 {
			io.WriteString(w, `{"content":[{"type":"thinking","thinking":"","signature":"sig"},{"type":"tool_use","id":"tu_1","name":"sum_spend","input":{"category":"food"}}],"stop_reason":"tool_use","usage":{"input_tokens":100,"output_tokens":20}}`)
			return
		}
		io.WriteString(w, `{"content":[{"type":"text","text":"{\"answer\": \"₹4,500\"}"}],"stop_reason":"end_turn","usage":{"input_tokens":150,"output_tokens":10}}`)
	}))
	defer srv.Close()
	a := &Anthropic{APIKey: "k", BaseURL: srv.URL}
	req := StepRequest{Model: Model{ID: "m", Endpoint: "claude-haiku-5-5"}, System: "sys",
		Messages: []Message{{Role: "user", Text: "food?"}}, Tools: []Tool{sumTool}, Schema: json.RawMessage(answerSchema), MaxTokens: 1000}
	res, err := a.Step(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Calls) != 1 || res.Calls[0].ID != "tu_1" || string(res.Calls[0].Input) != `{"category":"food"}` || res.TokensIn != 100 {
		t.Fatalf("step 1 %+v", res)
	}
	if tools, _ := got["tools"].([]any); len(tools) != 1 {
		t.Fatalf("tools sent %v", got["tools"])
	}
	if _, ok := got["tool_choice"]; ok {
		t.Fatal("tool_choice must stay unset (auto)")
	}
	req.Messages = append(req.Messages, Message{Role: "assistant", Raw: res.Raw},
		Message{Role: "user", Results: []ToolResult{{CallID: "tu_1", Content: `{"total":"₹4,500"}`}}})
	res, err = a.Step(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Output) != `{"answer":"₹4,500"}` {
		t.Fatalf("output %s", res.Output)
	}
	msgs := got["messages"].([]any)
	asst := msgs[1].(map[string]any)["content"].([]any)
	if asst[0].(map[string]any)["signature"] != "sig" {
		t.Fatalf("thinking block not sent back verbatim: %v", asst)
	}
	tr := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if tr["type"] != "tool_result" || tr["tool_use_id"] != "tu_1" {
		t.Fatalf("tool result %v", tr)
	}
}

func TestBedrockStep(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &got)
		io.WriteString(w, `{"output":{"message":{"role":"assistant","content":[{"toolUse":{"toolUseId":"x1","name":"sum_spend","input":{"category":"food"}}}]}},"stopReason":"tool_use","usage":{"inputTokens":10,"outputTokens":5}}`)
	}))
	defer srv.Close()
	b := &Bedrock{APIKey: "k", BaseURL: srv.URL}
	res, err := b.Step(context.Background(), StepRequest{Model: Model{Endpoint: "global.anthropic.claude-haiku-5-5"},
		Messages: []Message{{Role: "user", Text: "food?"}, {Role: "assistant", Text: "earlier"},
			{Role: "user", Results: []ToolResult{{CallID: "x0", Content: "boom", IsError: true}}}},
		Tools: []Tool{sumTool}, Schema: json.RawMessage(answerSchema)})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Calls) != 1 || res.Calls[0].ID != "x1" || res.Calls[0].Name != "sum_spend" {
		t.Fatalf("%+v", res)
	}
	tc := got["toolConfig"].(map[string]any)
	if len(tc["tools"].([]any)) != 1 {
		t.Fatalf("toolConfig %v", tc)
	}
	msgs := got["messages"].([]any)
	tr := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)["toolResult"].(map[string]any)
	if tr["toolUseId"] != "x0" || tr["status"] != "error" {
		t.Fatalf("tool result %v", tr)
	}
}
