# Model router

Every model call goes through `backend/router`. Nothing else calls a provider. The rules are in
AGENTS.md (Model routing); this page is how to use it.

## Calling a model

```go
res, err := rt.Run(ctx, router.Call{
	HouseholdID: hh,
	Task:        "sms_parse",            // an id from backend/router/tasks.yaml
	Subject:     "raw_event:42",         // what the call is about; required for money tasks
	System:      "Extract the transaction from this bank SMS.",
	Input:       redactedText,           // redacted text only
	Schema:      smsSchema,              // JSON schema of the answer, with x-literal marks
})
switch {
case errors.Is(err, router.ErrNeedsOwner): // money task: every candidate failed; an inbox item asks the owner
case errors.Is(err, router.ErrNoAnswer):   // context/text task: every candidate failed
case err != nil:                           // a programming or database error
}
```

`res.Output` is a validated JSON object, `res.Model` the model that produced it, `res.CallID` its
`model_call` row. Never fall back to a default when the router fails.

## Decisions (System One models)

Tasks that need `decisions` (`s1_decide`) take `Call.Questions` and a state in `Call.Input`. Each question is
`noul` (yes/no), `choice` (2 to 255 options with descriptions) or `score` (2 to 10 levels). `res.Decision` is
question → option id → probability: only listed options, each choice or score adding up to 1, a yes/no as
`"yes"`. An answer that leaves a question out is invalid and steps up. Output tokens are free; input tokens are
logged and priced as usual.

## Tool loops (conversation tasks)

`agent_daily`, `chat`, `chat_deep` and `weekly_review` run as tool loops through `RunTools`: the model
calls tools the caller defines, the caller runs them, and the model ends with an answer that must
match the output schema.

```go
res, err := rt.RunTools(ctx, router.Converse{
	HouseholdID: hh, Task: "chat", Subject: "agent_run:7",
	System: prompt, History: earlierTurns, Input: question,
	Tools:  tools,                                   // name, description, input JSON schema
	Run:    func(ctx context.Context, c router.ToolCall) (string, error) { ... },
	Schema: answerSchema,
	Check:  func(out json.RawMessage, toolText string) error { ... }, // optional
})
```

- One loop stays on one model and route: the provider's own content blocks (thinking, tool calls) go
  back verbatim on the next step. A failing model restarts the loop on the next route or candidate.
- A tool input that doesn't match its schema, an unknown tool, or a `Run` error goes back to the model
  as a failed tool result, so it can try again.
- `Check` tests the final answer against everything the tools returned; a failure goes back to the
  model once with the reason, then counts as an invalid answer (step up).
- `MaxSteps` (default 8) bounds tool steps; after it the model is told to answer from what it has.
- Every step is a `model_call` row (attempt counts steps). Tool loops are for context and text tasks
  only: money tasks are refused.
- Providers: Claude API (`tools`, `tool_choice` left auto, `output_config.format` for the answer) and
  Bedrock Converse (`toolConfig`, `outputConfig.textFormat`). Workers AI has no tool loop.

### Schemas

Write schemas in the subset structured-output APIs accept: `type` (a list may include `"null"`),
`properties`, `required`, `additionalProperties: false` on every object (Claude requires it),
`items`, `enum`, `const`, `minimum`/`maximum`, `minLength`/`maxLength`, `pattern`,
`minItems`/`maxItems`, `anyOf`. Other keywords are rejected rather than ignored.

Mark every extracted value with `"x-literal"`; the router strips the mark before sending the schema:

| Mark | The value must |
| --- | --- |
| `"amount"` | equal a number written in the input (`"1,250.00"` supports `1250`; `"250"` is not supported by `"1,250"`) |
| `"date"` | appear literally, or be the same day as a date written with a year (day-first: `03-12-26`, `03-Dec-2026`, `Dec 3, 2026`) |
| `"text"` | be a substring of the input, ignoring case and spacing (references, merchants, last-4 digits) |

Ask for amounts as strings, as written. Converting to paise is the caller's code, never the model's.
If the task has `min_confidence`, include a `confidence` number in [0, 1].

## Confirmed answers

When a person confirms or edits a model's answer, record it:

```go
rt.Record(ctx, router.Label{HouseholdID: hh, Task: "sms_parse", Subject: "raw_event:42",
	Input: redactedText, Answer: confirmedJSON, Source: "confirmed", MemberID: &member})
```

This scores every call (live, step-up, shadow) made about that subject against the answer, refreshes
each model's rolling accuracy in `model_eval`, and promotes or demotes. A later edit of the same
subject replaces the answer and rescores.

## Selection, step-up and learning

- Candidates come from `tasks.yaml`, plus any model promoted on the task. Models are dropped when they
  lack a capability, can't fit the input, are over quota (requests per minute/day), were rate limited
  in the last minute, failed 3 times in a row in the last 5 minutes (circuit breaker), or their
  provider reached its monthly cap.
- Promoted models go first, cheapest first; then the task's candidates in the listed order. A `fixed`
  task (tax-rule extraction and checking, template drafting, Tally mapping) always runs its listed
  model and never re-ranks.
- An output that fails the schema, a literal check, or the confidence threshold steps up to the next
  model. Each attempt is a `model_call` row.
- 5% of live calls (`shadow_rate`) queue a cheaper model in `model_shadow`. `/tick` runs them (job
  `model_shadow`, up to a minute per tick); their answers are scored, never used. A new model in
  `models.yaml` with status `candidate` only runs in shadow until promoted.
- Promotion: 200 scored examples at or above the floor. Automatic for context and text tasks; for
  money tasks the owner gets a `model_promotion` inbox item and approves with `ApprovePromotion`.
- Demotion: rolling accuracy (last 500 scored calls) below the floor after at least 50 examples.
  Demoted models keep shadowing and are promoted again when they recover.

## Routes: providers and endpoints per model

A model can be reached through several providers. In `models.yaml` it lists them under `routes`, in
priority order:

```yaml
  - id: claude-haiku-5-5
    price_in: "0.10"
    price_out: "0.50"
    routes:
      - provider: anthropic
        endpoint: claude-haiku-5-5
        monthly_cap_usd: "3"          # optional: this route's own cap, on top of the provider's
      - provider: bedrock
        endpoint: global.anthropic.claude-haiku-5-5
        price_in: "0.11"              # optional overrides: price_in, price_out, quota, privacy
        price_out: "0.55"
        quota: {requests_per_minute: 20}
```

- Each call uses the first route that is configured, under its quota, not rate limited, not
  tripped (the breaker is per route), and under both its provider's cap and its own cap.
- If that provider errors, times out or rate-limits, the next route of the same model is tried.
  An answer that fails validation steps up to the next *model* instead: another route serves the
  same model and would answer the same way.
- Reorder the routes to change priority. Remove a route, or leave its provider unconfigured, to stop
  using it.
- A model with one provider can keep the short form (`provider` + `endpoint`).
- Evaluation, promotion and step-up counts are per model; quotas, breakers, spend and `model_call`
  rows are per route (`model_call.provider`). Shadow calls use the first route under 80% of its caps.

## Budgets

`models.yaml` sets a monthly cap per provider and, optionally, per route (USD, calendar month in
IST). Costs are list prices in
nano-USD, computed with integers. Past 80% of a cap, text tasks take the cheapest candidates first and
no shadow calls run on that provider; at the cap the provider is skipped. A money task that has no
model left asks the owner. `Totals` gives the weekly digest's per-model calls, failures, step-ups,
tokens and cost.

## Configuration

| Variable | Enables |
| --- | --- |
| `ANTHROPIC_API_KEY` | Claude API. Its provider is commented out in `models.yaml` for now (no key planned), so the key does nothing until it is uncommented and an anthropic route is put back on the Claude models |
| `WORKERS_AI_ACCOUNT_ID`, `WORKERS_AI_TOKEN` | Workers AI: Gemma 4 26B-A4B, Qwen3 embeddings, Whisper large-v3-turbo, gpt-oss-120b |
| `BEDROCK_ACCESS_KEY_ID` + `BEDROCK_SECRET_ACCESS_KEY`, or `BEDROCK_API_KEY`; `BEDROCK_REGION` | Amazon Bedrock (Converse API): the only route of Claude Haiku 5.5 and Sonnet 5.5; first route of GPT-6 Luna and Sol (the GPT alternatives to Haiku and Sonnet); last route of gpt-oss-120b; the cheap open-weights models Nemotron Nano 3 30B and Qwen3 Next 80B (see deploy.md) |
| `AI_GATEWAY_API_KEY`; `AI_GATEWAY_ZDR=1` optional | Vercel AI Gateway: backup route of Gemma 4, gpt-oss-120b and Qwen3 embeddings after Workers AI, GPT-5 nano, and the second route of GPT-6 Luna and Sol (JSON only: the gateway's tool loop is wired for Claude). Always asks for vendors that don't train on prompts (see deploy.md) |

A provider without credentials is skipped like an unavailable model.
