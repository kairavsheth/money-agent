package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kairavsheth/money-agent/backend/telemetry"
	"strings"
	"time"
)

// Tool use. A conversation task (agent_daily, chat, chat_deep, weekly_review) runs as a loop: the
// model calls tools the caller defines, the caller runs them (read-only queries, or context-lane
// writes it logs), and the model ends with an answer that must match the task's output schema.
//
// One loop stays on one model and one route: providers return their own content blocks (thinking,
// tool calls) and those go back verbatim on the next step, so a loop can't change provider halfway.
// When a model fails the loop starts again on the next route or candidate.

// Tool is one function the model may call. Schema is a JSON schema for its input.
type Tool struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// ToolCall is the model asking for one tool.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResult answers one call. Content is what the model reads (JSON or text).
type ToolResult struct {
	CallID  string
	Content string
	IsError bool
}

// Message is one turn of a tool conversation. A user turn has Text and/or Results. An assistant
// turn carries Raw (the provider's own content blocks, sent back unchanged) or, for history from
// an earlier exchange, plain Text.
type Message struct {
	Role    string // user | assistant
	Text    string
	Raw     json.RawMessage
	Results []ToolResult
}

// StepRequest is one model step in a tool loop.
type StepRequest struct {
	Model     Model
	System    string
	Messages  []Message
	Tools     []Tool
	Schema    json.RawMessage // the final answer's schema
	MaxTokens int
}

// StepResponse: either Calls (run them and step again) or Output (the final answer).
type StepResponse struct {
	Raw       json.RawMessage // assistant content to send back on the next step
	Calls     []ToolCall
	Output    json.RawMessage
	TokensIn  int
	TokensOut int
}

// ToolProvider is a provider that can run tool loops.
type ToolProvider interface {
	Step(ctx context.Context, req StepRequest) (StepResponse, error)
}

// Converse is one tool-using run of a conversation task.
type Converse struct {
	HouseholdID int64
	Task        string
	Subject     string
	System      string
	History     []Message // earlier turns, plain text only
	Input       string    // the new user turn
	Tools       []Tool
	// Run executes one call. An error goes back to the model as a failed tool result, so it can try
	// again; only a cancelled context stops the loop.
	Run    func(ctx context.Context, call ToolCall) (string, error)
	Schema json.RawMessage
	// Check is an extra test of the final answer against everything the tools returned (for
	// example: every rupee figure must come from a tool). A failure goes back to the model once.
	Check    func(output json.RawMessage, toolText string) error
	MaxSteps int // default 8
}

// ConverseResult is a validated final answer.
type ConverseResult struct {
	Model      string
	Output     json.RawMessage
	Steps      int
	ToolCalls  int
	Transcript []Message // the new turns (user input, assistant turns, results), raw blocks dropped
}

const defaultMaxSteps = 8

// RunTools runs a conversation task with tools. Candidates and routes are tried in the router's
// usual order; each model step is logged to model_call (attempt counts every step).
func (r *Router) RunTools(ctx context.Context, c Converse) (*ConverseResult, error) {
	t, ok := r.Cfg.Tasks[c.Task]
	if !ok {
		return nil, fmt.Errorf("router: unknown task %q", c.Task)
	}
	if t.Risk == RiskMoney {
		return nil, fmt.Errorf("router: task %s is a money task; tool loops are for context and text tasks", c.Task)
	}
	if len(c.Schema) == 0 {
		return nil, fmt.Errorf("router: task %s needs an output schema", c.Task)
	}
	sch, err := compileSchema(c.Schema)
	if err != nil {
		return nil, fmt.Errorf("router: task %s: %w", c.Task, err)
	}
	wire, err := stripLiteral(c.Schema)
	if err != nil {
		return nil, err
	}
	if c.Run == nil {
		return nil, errors.New("router: tool loop needs a Run function")
	}
	if c.MaxSteps <= 0 {
		c.MaxSteps = defaultMaxSteps
	}
	toolSchemas := map[string]*schema{}
	for _, tl := range c.Tools {
		ts, err := compileSchema(tl.Schema)
		if err != nil {
			return nil, fmt.Errorf("router: tool %s: %w", tl.Name, err)
		}
		toolSchemas[tl.Name] = ts
	}
	if telemetry.TraceFrom(ctx) == nil {
		var end func(error)
		ctx, end = telemetry.StartTrace(ctx, "task:"+c.Task, c.HouseholdID)
		var runErr error
		defer func() { end(runErr) }()
		res, err := r.RunTools(ctx, c)
		runErr = err
		return res, err
	}
	inTokens := estimateTokens(c.System, c.Input)
	for _, m := range c.History {
		inTokens += estimateTokens(m.Text)
	}
	st, err := r.state(ctx, t)
	if err != nil {
		return nil, err
	}
	order, skipped := Plan(r.Cfg, t, inTokens, st)
	var attempts []Attempt
	n := 0
	for _, m := range order {
	routes:
		for _, rt := range m.Routes {
			via := m.Via(rt)
			tp, ok := r.Providers[via.Provider].(ToolProvider)
			if !ok {
				attempts = append(attempts, Attempt{m.ID + " via " + rt.Provider, OutcomeError, "provider has no tool use"})
				continue
			}
			res, outcome, msg := r.loop(ctx, t, c, via, tp, wire, sch, toolSchemas, &n)
			if outcome == OutcomeOK {
				res.Model = m.ID
				return res, nil
			}
			name := m.ID
			if len(m.Routes) > 1 {
				name += " via " + rt.Provider
			}
			attempts = append(attempts, Attempt{name, outcome, msg})
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			switch outcome {
			case OutcomeError, OutcomeRateLimited, OutcomeTimeout:
				continue
			}
			break routes
		}
	}
	fe := &FailedError{Task: t.ID, Attempts: attempts, Skipped: skipped, kind: ErrNoAnswer}
	r.log().Warn("router: no valid answer", "task", t.ID, "subject", c.Subject, "err", fe.Error())
	return nil, fe
}

// loop runs one model until it answers, fails, or runs out of steps.
func (r *Router) loop(ctx context.Context, t Task, c Converse, via Model, tp ToolProvider, wire json.RawMessage,
	sch *schema, toolSchemas map[string]*schema, n *int) (*ConverseResult, string, string) {
	msgs := append([]Message{}, c.History...)
	msgs = append(msgs, Message{Role: "user", Text: c.Input})
	first := len(c.History)
	var toolText strings.Builder
	calls, checked := 0, false
	toolNames := make([]string, len(c.Tools))
	for i, tl := range c.Tools {
		toolNames[i] = tl.Name
	}
	timeout := 60 * time.Second
	if t.TimeoutMS > 0 {
		timeout = time.Duration(t.TimeoutMS) * time.Millisecond
	}
	for step := 0; step <= c.MaxSteps; step++ {
		if step == c.MaxSteps {
			// Out of steps: one last turn to answer from what it has.
			msgs = append(msgs, Message{Role: "user", Text: "You have used every tool step. Answer now from what the tools already returned."})
		}
		req := StepRequest{Model: via, System: c.System, Messages: msgs, Tools: c.Tools, Schema: wire, MaxTokens: t.MaxTokens}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		start := time.Now()
		resp, err := tp.Step(cctx, req)
		rec := callRecord{HouseholdID: c.HouseholdID, Task: t.ID, Model: via, Subject: c.Subject, Attempt: *n,
			LatencyMS: int(time.Since(start).Milliseconds()), Resp: Response{TokensIn: resp.TokensIn, TokensOut: resp.TokensOut},
			SpanID: telemetry.NewID(), Kind: "tools", MaxTokens: t.MaxTokens, Tools: toolNames, Step: step + 1,
			Conversation: true, System: c.System, Input: lastUserText(msgs)}
		*n++
		if err != nil {
			switch {
			case isRateLimited(err):
				rec.Outcome = OutcomeRateLimited
			case errors.Is(cctx.Err(), context.DeadlineExceeded):
				rec.Outcome = OutcomeTimeout
			default:
				rec.Outcome = OutcomeError
			}
			cancel()
			rec.Error = clip(err.Error(), 500)
			rec.HTTPStatus = providerStatus(err)
			if _, lerr := r.logCall(ctx, rec); lerr != nil {
				return nil, OutcomeError, lerr.Error()
			}
			return nil, rec.Outcome, rec.Error
		}
		cancel()
		if len(resp.Calls) > 0 && step < c.MaxSteps {
			rec.Outcome = OutcomeOK
			names := make([]string, len(resp.Calls))
			for i, cl := range resp.Calls {
				names[i] = cl.Name
			}
			rec.Output, _ = json.Marshal(map[string]any{"tool_calls": names})
			rec.ToolCalls = names
			if _, lerr := r.logCall(ctx, rec); lerr != nil {
				return nil, OutcomeError, lerr.Error()
			}
			msgs = append(msgs, Message{Role: "assistant", Raw: resp.Raw})
			var results []ToolResult
			for _, cl := range resp.Calls {
				calls++
				toolStart := time.Now()
				out, rerr := r.runTool(ctx, c, toolSchemas, cl)
				telemetry.ToolSpan(ctx, c.HouseholdID, cl.Name, rec.SpanID, toolStart, rerr)
				if ctx.Err() != nil {
					return nil, OutcomeError, ctx.Err().Error()
				}
				if rerr != nil {
					results = append(results, ToolResult{CallID: cl.ID, Content: rerr.Error(), IsError: true})
					continue
				}
				toolText.WriteString(out)
				toolText.WriteByte('\n')
				results = append(results, ToolResult{CallID: cl.ID, Content: out})
			}
			msgs = append(msgs, Message{Role: "user", Results: results})
			continue
		}
		rec.Output = resp.Output
		verr := validateFinal(resp.Output, sch)
		if verr == nil && c.Check != nil {
			if cerr := c.Check(resp.Output, toolText.String()); cerr != nil {
				verr = fmt.Errorf("check: %w", cerr)
				if !checked && step < c.MaxSteps {
					// Once: tell the model what was wrong and let it fix the answer.
					checked = true
					rec.Outcome, rec.Error = OutcomeInvalid, clip(verr.Error(), 500)
					if _, lerr := r.logCall(ctx, rec); lerr != nil {
						return nil, OutcomeError, lerr.Error()
					}
					msgs = append(msgs, Message{Role: "assistant", Raw: resp.Raw},
						Message{Role: "user", Text: "That answer can't be shown: " + cerr.Error() + ". Use the tools if you need to, then answer again."})
					continue
				}
			}
		}
		if verr != nil {
			if len(resp.Output) == 0 {
				rec.Output = nil
			}
			rec.Outcome, rec.Error = OutcomeInvalid, clip(verr.Error(), 500)
			if _, lerr := r.logCall(ctx, rec); lerr != nil {
				return nil, OutcomeError, lerr.Error()
			}
			return nil, OutcomeInvalid, rec.Error
		}
		rec.Outcome = OutcomeOK
		if _, lerr := r.logCall(ctx, rec); lerr != nil {
			return nil, OutcomeError, lerr.Error()
		}
		var transcript []Message
		for _, m := range msgs[first:] {
			transcript = append(transcript, Message{Role: m.Role, Text: m.Text, Results: m.Results})
		}
		return &ConverseResult{Output: resp.Output, Steps: step + 1, ToolCalls: calls, Transcript: transcript}, OutcomeOK, ""
	}
	return nil, OutcomeInvalid, "no answer within the step limit"
}

// runTool checks the call's input against the tool's schema, then runs it.
func (r *Router) runTool(ctx context.Context, c Converse, schemas map[string]*schema, cl ToolCall) (string, error) {
	ts, ok := schemas[cl.Name]
	if !ok {
		return "", fmt.Errorf("there is no tool called %q", cl.Name)
	}
	in := cl.Input
	if len(in) == 0 {
		in = json.RawMessage(`{}`)
	}
	v, err := decodeJSON(in)
	if err != nil {
		return "", fmt.Errorf("input is not JSON: %v", err)
	}
	var lits []literalField
	if err := ts.validate(v, "$", &lits); err != nil {
		return "", fmt.Errorf("input doesn't match the tool's schema: %v", err)
	}
	cl.Input = in
	return c.Run(ctx, cl)
}

func validateFinal(out json.RawMessage, sch *schema) error {
	if len(out) == 0 {
		return errors.New("no final answer")
	}
	v, err := decodeJSON(out)
	if err != nil {
		return fmt.Errorf("output is not JSON: %w", err)
	}
	if _, ok := v.(map[string]any); !ok {
		return errors.New("output is not a JSON object")
	}
	var lits []literalField
	if err := sch.validate(v, "$", &lits); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	return nil
}

// lastUserText is the newest user turn's words (tool results aren't sent to telemetry).
func lastUserText(msgs []Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && msgs[i].Text != "" {
			return msgs[i].Text
		}
	}
	return ""
}
