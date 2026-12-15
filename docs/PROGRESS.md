# Progress

Phase log with exit-check evidence (see AGENTS.md, Phases).

## P0 Foundation (in progress)

Exit check: one month of ledger matches the bank statement and Splitwise balances.

### Built

- Go backend (`cmd/server`, `cmd/moneyctl`, `backend/...`); the owner switched from Python on 2026-12-02.
- `schema.sql` baseline plus `migrations/001_household.sql`: household, members, invites, phones,
  account registry with access and settlement policies, `txn_attribution`, the spec's data-model
  tables, balance assertions, inbox items, jobs, Splitwise connections, statement imports, books-check runs.
- Row-level security keyed on `app.household_id` / `app.member_id`. Member requests use a login role in
  `money_app`; the owner role (system jobs) is not subject to RLS. Tests prove the admin cannot see
  another member's private account, entries, raw events, assertions or inbox items.
- Phone auth: Ed25519 request signatures (`X-Device-Id`, `X-Timestamp`, `X-Signature`); invites are
  one-time codes stored as hashes. `/tick` accepts only the scheduler's OIDC token.
- Statement import without per-bank templates (`backend/ingest/statement`). PDF first, since banks
  email statements as PDFs (owner's direction, 2026-12-03): poppler's `pdftotext -layout` reads the
  text layer; a locked PDF is opened by trying passwords built from the email's hint ("date of birth
  in DDMMYYYY", "first four letters of your name and DDMM", "PAN in capitals", "last five digits of
  your mobile and DDMMYY") and the household's stored details, the importing member's first
  (`backend/secrets`). When the text layer doesn't parse, or its running balances or summary don't add
  up, the PDF is unlocked (`pdftocairo`) and sent to docling (its own Cloud Run service, `DOCLING_URL`,
  ID-token auth) for Markdown tables, and the reading that adds up wins. CSV/Excel stay as a fallback:
  any text export, comma or multi-character delimiters (`~|~`, `|||`) or fixed-width multipage text,
  .xlsx and legacy .xls workbooks (fullest sheet flattened, dates rebuilt from the cell's serial) and
  HTML tables saved as .xls (spreadsheet libraries approved by the owner on 2026-12-03). Metadata,
  footers and repeated page headers skipped; columns found by header synonyms or data shape; Cr/Dr
  indicators; account number, period and summary balances read from the header and summary. A
  statement printed for another account (last four digits) is refused. Opening balance from the first
  running balance, else the summary's opening, else the closing balance; one assertion per statement
  day plus the summary's closing (card rounding under a rupee tolerated); idempotent across
  overlapping statements (reference and amount, else date, narration, amount and occurrence);
  descriptions redacted. Lines post against `Expenses:Uncategorized` / `Income:Uncategorized` until P2
  categorises them.
- Statement-password details (legal name, date of birth, PAN, mobile) live in `member_secret`
  (migration 002), sealed with AES-256-GCM under `SECRETS_KEY` from Secret Manager and bound to the
  member id; only the owner role can read the table (no grant to `money_app`, RLS on with no policy).
  Set with `moneyctl set-member-secrets` until the app has a screen for it.
- Balance assertions: any gap opens a "missing transaction" inbox item for the account's owner.
- Splitwise read sync per member: incremental from a cursor, edits reverse and repost, deletions reverse,
  non-INR expenses open an item. Settle-ups post to a clearing account until P3 pairs them with the bank
  transfer. `CheckBalances` compares every friend's Splitwise balance with the ledger.
- Splitwise through an MCP gateway (2026-12-04, owner's decision: the REST API needs Pro). Sync reads
  through a `splitwise.API` interface with two implementations: the REST `Client` (kept for Pro
  accounts) and `splitwise.MCP`, a standard-library MCP client over Streamable HTTP (JSON or SSE
  answers, `Mcp-Session-Id` kept, reconnects once when the session expires) that calls Composio's
  Splitwise tools `SPLITWISE_GET_CURRENT_USER`, `SPLITWISE_GET_EXPENSES` (`updated_after`, paged by
  `limit`/`offset`) and `SPLITWISE_GET_FRIENDS`, and unwraps Splitwise's response from Composio's
  `{"data": ..., "successful": ...}` wrapper. The first call checks the tools are listed and names any
  missing. Tool names can be overridden with `SPLITWISE_MCP_TOOL_CURRENT_USER/EXPENSES/FRIENDS`.
  `moneyctl link-splitwise -mcp-url-env VAR -mcp-key-env VAR [-mcp-auth-header x-api-key]` stores
  only the variable names, in `splitwise_connection.token_env` as
  `mcp:url=VAR;key=VAR;header=x-api-key` (no migration); a bare name is still a REST key. Network
  destination: the gateway URL the owner configures (approved by Kairav on 2026-12-04). Tested
  against a fake Composio-shaped server in JSON and SSE modes; the same sync test passes through both
  clients. Not yet run against the real Composio server: the tool names are confirmed from
  Composio's toolkit page, but the argument names and the exact result shape are not published there
  (the client only sends arguments the tool's schema declares, and finds `user` / `expenses` /
  `friends` wherever they sit in the result). Zapier's MCP has no list/friends actions, so it can't
  serve this sync. Superseded as the main path by per-member Composio linking (P4, *Splitwise linking
  for every member*); connections linked this way keep working.
- Nightly books check: deterministic Beancount export for the household and for each member's own view
  (through RLS), `bean-check` via `backend/books/beancheck.py`, every account balance compared with
  Postgres; differences open a "books don't add up" item. Files go to R2 by date.
- Nightly encrypted `pg_dump` (AES-256-GCM) to R2.

### Not yet / deferred

- CAS import: moved to P5 by the owner on 2026-12-03, where lots and capital gains are built.
- Reading statements straight from email: built in P2 (see below). Scanned PDFs with no text layer go to docling, which runs OCR; untested on real ones.
- Formula cells in legacy .xls files are not read (the reader skips them; bank exports carry values,
  not formulas).
- Realised capital gains cross-check in the books check (no lots or disposals exist before P5).
- Member-to-member balances in `GET /balances` (attribution lands in P3).

### Exit check evidence

Pending: deploy, link Splitwise (each member through Composio managed OAuth, see docs/deploy.md), import one month of real statements, then record here the
statement closing balances against ledger balances and the Splitwise friend balances against the ledger.

## P1 Capture and nudge (in progress)

Exit check: 2 weeks with at least 95% of debits captured, no duplicates, redaction tests green.

The owner asked on 2026-12-03 to keep building through P5 without waiting on each exit check, since
they need real use; each stage records what is still unverified.

### Built (backend)

- Device keys: Android Keystore P-256 (`key_alg: p256`, SHA256withECDSA) as well as Ed25519, so the
  phone's key never leaves its secure hardware and no crypto library is needed on the phone.
- `POST /events`: redacted SMS and notification events stored once per device and `client_id`, redacted
  again on the server. A parsed event becomes a proposal for the registry account it names (last four
  digits or VPA, preferring an account whose sender IDs include the SMS header) and a `details` nudge
  for the member. An unknown account opens a registry prompt. Unparsed events are kept for P2's LLM
  fallback.
- One payment, one proposal: the same reference, or the same account, amount and direction within 10
  minutes, from any phone of the household is a duplicate.
- `POST /answers`: confirm the suggestion, change the category (new categories are created) or reject.
  Posting is plain code: the account against the category. Merchant memory counts confirmations and
  resets on an override.
- Statements and captures post each payment once: a statement line matching a posted capture (same
  account and amount within three days, reference preferred) is linked (`raw_event_entry`) rather than
  posted; a capture of a line a statement already posted attaches to that entry and its answer moves
  it out of Uncategorized.
- `GET /proposals`, `GET /categories`, `POST /heartbeat` (every 6 hours; capture switched off or 12 quiet
  hours opens an item through the `heartbeat_watch` job), `POST /devices/fcm`.
- API contract for the app: `docs/api.md`.

### Built (Android, `android/`, see docs/android.md)

- Kotlin + Compose app with a pure JVM `core` module for everything testable: redactor (the backend's
  cases plus a stricter OTP rule), 23 sender templates written from scratch (HDFC, ICICI, SBI, Axis,
  Kotak SMS; Google Pay, PhonePe, Paytm notifications) with 82 synthetic fixtures, capture policy,
  SMS-vs-notification dedupe, quiet hours, request signing, API client.
- Android Keystore P-256 device key and invite registration; Room + SQLCipher queue (key wrapped by
  the Keystore); WorkManager sync to `/events` and `/answers`; heads-up nudge within 5 seconds with
  Confirm, Change and "Not a payment"; quiet hours; heartbeat every 6 hours; a foreground service to
  survive aggressive battery managers.
- CI job `android`: core tests, lint, debug and release APKs uploaded as an artifact.
- `E2eTest` drove the phone client against this backend (local Postgres 16) on 2026-12-03: register
  with P-256, new and unparsed events, idempotent resend, cross-source duplicate, change and reject
  answers, 409 on a second answer, heartbeat, forged signature refused. All passed.

### Not yet

- Running the app on a real phone for the exit check (2 weeks of real alerts). The templates are
  synthetic; expect to add or adjust some from the first days of unparsed events.
- Cross-phone routing of nudges (P3: the account manager is asked "who made this?").
- A capture and its statement line can fall on different dates; a running-balance assertion on the
  earlier date then reports a gap until the next day's balance. Rare (card posting lag); watch for it.

## P2 Learning (in progress)

Exit check: at least 60% auto-posted with under 2% edited.

### Email intake (built; switched to the Gmail API on 2026-12-05)

- The first version (PR #3) took forwarded mail from a Cloudflare Email Worker. The owner replaced it
  on 2026-12-05 with direct Gmail API sign-in, External OAuth client published unverified, so
  @gmail.com accounts work and tokens don't expire weekly. The Worker, `/ingest/email`,
  `EMAIL_INGEST_SECRET`, `email_route` and the R2 `mail/pending/` queue are gone.
- Migration 042: `gmail_connection` (a mailbox: default member or shared, label, sealed refresh token,
  history cursor, queue of ids, look-back page), `gmail_alias` (address to member),
  `gmail_link_state` (hashed OAuth state), `email_sender_rule` (always/never), `email_message`
  gains `gmail_connection_id`, `gmail_id`, `household_shared` (every member may read those),
  inbox kind `gmail_relink`.
- `backend/ingest/gmail`: Linker (sign-in, edit, remove; anyone in the household), Syncer (one
  `gmail_sync` /tick job per mailbox), two-pass triage: header rules first, then the `email_triage`
  task (Qwen3, then Haiku) on redacted sender and subject lines, 25 per call. Only kept mail is
  fetched in full. A refused grant marks the mailbox expired with one `gmail_relink` card.
- Every kept email is one `raw_event` with source `email`, keyed on its Message-ID (else its bytes),
  holding the redacted subject and text. `email_message.kind` is `alert` (P2 parsers), `other`
  (bookings, payouts, bills) or `statement`. Whose it is: the first alias it was addressed to, else
  the mailbox's member, else the household's (filed under whoever linked it).
- Statement attachments go through `ingest.ReadStatement`. The password hint is the email's sentences
  about the password, and passwords are built from every household member's sealed details, the
  recipient's first. The account is found by the statement's last four digits among accounts the
  recipient can see, else from the email text, narrowed by sender domain via `sender_ids`. Imports run
  as the recipient under RLS, so the existing idempotency holds (the same PDF in two emails imports once).
- Docling never runs inside a sync batch's critical path: a PDF that needs it waits for /tick.

### Not yet / unverified

- Tested against a fake of Google's endpoints only. The OAuth client needs creating (docs/deploy.md,
  *Email intake*) before the first real mailbox can be linked.
- The header rules' word lists and bank domains are a first cut; real mail will show what to add.
- Not yet tried on real bank mail. Password hints from real banks may use wording the hint reader
  doesn't know; every pattern is still tried, so this costs attempts, not imports.
- The app has no screen yet for the statement inbox items. They are answered with the API.

### Gate and templates (built)

- Confidence gate (`backend/gate`): a proposal auto-posts only when the parse confidence, the
  merchant's confirmations (no override since), the cap and a known merchant all pass. Policies by
  merchant, then document kind, then global; a disabled specific policy excludes a merchant.
- Auto-posts land in the remembered category, are stamped, and get a silent `auto_posted` nudge.
  Confirming one counts as a confirmation; changing it moves the money and counts against the gate.
- Autonomy ladder (`autonomy_ladder` job, 02:00 IST): switches auto-posting off (and tells the owner)
  when over 2% of at least 20 auto-posts in 14 days were edited; after 30 days with under 1% edited
  over at least 50 auto-posts it doubles the cap, never past ₹25,000 on its own. Every change is
  logged in `gate_policy_event`.
- Evening digest (`evening_digest` job, 21:00 IST): unanswered detail nudges older than an hour fold
  into one inbox item per member.
- Template learning (`backend/parsers`): unparsed phone events and alert emails queue in
  `parse_attempt`; the
  `parse_fallback` job reads them with active templates, then the LLM (through the model router's
  `parsers.LLM`). A model read is refused unless its amount is printed in the text, is capped at 0.9
  confidence (it always asks), and drafts a candidate template mechanically (the text with the read
  values as named groups, every other number and month name generalised; checked to read the text
  back). Answers promote a candidate after 5 confirmations with no failure and retire any template
  after 2 rejections. `GET /templates` serves active ones to phones, which report the id they used.

### Gate and templates: not yet

- The LLM itself: wired once the model router lands (until then unparsed events wait for templates).
- Phone side of templates and auto-post notifications (Android thread).
- Statement-side template failures (a captured amount a statement contradicts) don't count yet.

### Model router (built)

- Model router (`backend/router`, migration 010, `docs/router.md`): `models.yaml` registry and
  `tasks.yaml` profiles (embedded in the binary, checked strictly at startup); selection by capability,
  context fit, quota, rate limiting, circuit breaker and monthly provider budget; promoted models
  cheapest first, then the task's listed order; fixed assignments for tax-rule extraction (Sonnet) and
  checking (gpt-oss-120b). Every output is validated against its JSON schema, every extracted amount,
  date and reference must appear in the input, and confidence must clear the task threshold; failures
  step up to the next model. A money task with no valid answer opens a `model_ask` inbox item and
  returns an error: nothing is guessed. Every attempt is logged to `model_call` with tokens, list
  cost (integer nano-USD), latency and outcome. Confirmed and edited answers go to `labelled_example`
  and score every call about the same subject; `model_eval` keeps rolling accuracy and calibration
  (Brier). 5% shadow calls run from `/tick`; promotion after 200 examples at or above the floor
  (automatic for context/text, owner approval for money), demotion below the floor. Workers AI and
  Anthropic clients, enabled by their keys; tests use fake providers.
- SMS fallback through the router: `router.SMSParser` implements `parsers.LLM` on the `sms_parse` task
  (Qwen3, then Haiku), wired into `/tick` when a provider key is set. Values come back as printed and are
  literal-checked; the amount becomes paise in code. `router.SMSLabel` builds the label for `Record`.

- Tool loops (`RunTools`, `docs/router.md`): multi-turn tool use on the Claude API and Bedrock for the
  agent's conversation tasks, with tool-input validation, a final-answer check and a step limit.

### Agent loop (built 2026-12-07, not yet on real data)

- `backend/agent`, migration 060. Read tools run as the member under row-level security:
  `household_overview`, `find_transactions`, `summarize_spending`, `compare_periods`, `find_unusual`
  (possible duplicates, unusual amounts for a payee, monthly price changes, large first payments to new
  payees, categories on course to overshoot their 3-month average). All arithmetic is code; any rupee
  figure in an answer or card that no tool returned is sent back to the model.
- Context-lane writes: `post_card` (passes only; `agent_insight` / `agent_question` inbox items, tap
  options when sure, a stable key so nothing repeats), `tag_context`, `remember` (`agent_note`). Each is
  an `agent_log` row with its undo; `GET /agent/actions`, `POST /agent/actions/{id}/undo`.
- Passes from `/tick` (job `agent`) for members with a phone: after new transactions (at most every 2
  hours), every evening from 21:00 IST, and Sundays from 18:00 IST (`weekly_review`, Sonnet, with a
  "Your week" card). Every run is an `agent_run` row.
- `POST /ask` (History's Ask box): agentic chat with follow-ups (`conversation_id`) and "think harder"
  (`deep`, `chat_deep`); without a model it falls back to dictation's fixed questions.
  `POST /agent/cards/{id}/reply` takes a tapped option or the member's own words.

### Agent loop: not yet

- Live run against the real household: prompts and card thresholds are tuned only on synthetic data.
- The app shows the answer only: cited entries, follow-up chips and "think harder" aren't drawn yet,
  and agent cards take free text once the card `reply` field (inbox cards PR) lands.
- Money-lane proposals (`propose_txn`, `propose_split`), obligations and reminders as agent tools.

### Model router: not yet

- Calling `Record` when a member confirms or edits a model-parsed proposal (the answers flow), so models
  are scored on real confirmations.
- Live smoke test of both providers once keys exist: Workers AI's `response_format` json_schema on
  Qwen3 and gpt-oss, and Claude structured outputs, are tested only against canned responses.
- Jev: no provider client yet; add it to `models.yaml` as a candidate when one exists.

## P5 Investments and capital-gains tax (built, not yet on real documents)

Exit check (restated 2026-12-04, Kairav: broker P&L reports leave out deductible charges and need a
manual download; brokers keep a running funds balance settled to the bank monthly or quarterly, and
mutual funds settle with the bank directly): from documents that arrive by email on their own,
every contract note reconciles internally, the holdings on each month's depository CAS match the
replayed lots, each broker funds account's balance matches the broker's funds statements, every
payout email matches a bank credit, and every mutual-fund purchase and redemption matches a bank entry.

### Built

- Migration 030: holding pools (FIFO per demat account and per mutual-fund folio), `trade` as the
  immutable input from any source, `lot` and `disposal` derived by replaying a pool's trades (so a
  contract note imported late re-orders FIFO), `sale_booking` (the gain entry each sale stands on),
  `contract_note` and its charges, `cas_import`, `holding_assertion` (statement units to check), four
  inbox kinds, `instrument.facts_source` (guess / statement / owner), RLS by legal owner, `v_holdings`
  per pool.
- `backend/invest/contractnote`: contract-note parsing ported from tally-integration (Zerodha XML,
  workbooks, CSV, PDF via the text layer and docling Markdown, locked PDFs), with its reconciliation:
  qty x rate, trades vs obligation, obligation less charges vs net. Charges split across trades.
- `backend/invest/cas`: CAMS / KFintech mutual-fund CAS reader (locked PDFs via `secrets.Passwords`),
  with a per-scheme check that opening + transactions = closing units.
- `backend/invest`: imports post to the ledger at cost (buys at value + deductible charges, sells at
  value less them, STT to an expense, the net to the broker's funds account or the fund house's
  clearing account). The
  realised gain is a separate entry from FIFO, reversed and posted again when a late trade changes the
  cost. Intraday square-offs are marked speculative and kept out of capital gains. Sales without a
  purchase on record open `missing_acquisition` and book no gain.
- `backend/tax`: the capital-gains engine. Every rule is read from approved `rule_version`s (JSONLogic
  classify, deemed short-term, holding period in calendar months, rates for listed and unlisted, the
  112A exemption, cess); a missing rule blocks the sale, never a default. Grandfathering for pre-2018
  equity. Losses set off short against short then long, long only against long; the exemption and
  set-off go to the highest rate first. Every figure has a trace; runs are stored in `tax_run` with
  the inputs hash and rule ids.
- `backend/rules`: store official source text, cite a literal passage on a draft, run golden tests
  (also with drafts laid over the approved rules), approve through `activate_rule_version()`.
- Migration 031: draft rules for equity-oriented fund units (unlisted regime too), the classifier and
  deemed short-term predicates. All seed rules are drafts until the owner cites and approves them.
- API: `/invest/contract-notes`, `/invest/cas`, `/invest/holdings`, `/tax/capital-gains`. moneyctl:
  `import-contract-note`, `import-cas`, `confirm-instrument`, `rules-*`, `tax-capital-gains`.
- Migration 032 and `backend/taxplan`: unit prices (`instrument_price`, from each CAS's closing NAV,
  AMFI's NAV file when enabled, and owner-entered prices). Per-member harvesting plan: the most units of each
  holding that can be sold FIFO with no extra tax, and losses that cut the year's tax, every figure from
  the engine. Advance tax: the approved instalment schedule (a draft rule until approved), the next
  instalment and the tax on gains realised so far. The filing pack per legal owner: the capital-gains
  schedule with sections from the cited rate rules, dividends by advance-tax period, TDS, STT and the
  open items that may change it, stored as an `itr_summary` run. A daily `/tick` job opens the
  reminders; `GET /tax/harvest`, `GET /tax/advance-tax`, `POST /tax/filing-pack`, `POST /invest/prices`.
- Migration 033, an optional tool (not part of the exit check): a broker's realised P&L report (`backend/invest/pnlreport`, found
  by column names, any broker, every sheet and section) compared sale by sale with the computed
  disposals (`taxplan.ReconcileBroker`). Each difference either matches a known difference in method
  to the paisa, or opens a `broker_pnl_mismatch` inbox item (usually a missing or extra contract
  note). `POST /tax/broker-pnl`, moneyctl `broker-pnl`.
- Investment documents from email (`backend/ingest/email/invest.go`): an attachment whose email or
  file name says "contract note" goes through the contract-note path (PDF password from the email's
  hint and the household's details; the demat account by the client code's last four digits, else
  the investor's PAN and the note's broker). One that says CAS, or comes from NSDL, CDSL, CAMS or
  KFintech, is read as a depository CAS (`backend/invest/dcas`) or, failing that, a mutual-fund CAS.
  Failures open the same `statement_locked` / `statement_unmatched` / `statement_unreadable` items as
  a statement, answered the same way.
- Depository CAS holdings (`invest.ImportDematHoldings`): each NSDL / CDSL account (matched by its
  client id's last four digits, else the participant's name) records every listed security's units,
  and zero for every security the trades say it held but the statement leaves out, as
  `holding_assertion`s; a difference from the replayed lots opens `holdings_mismatch`.
- Migration 035, broker funds accounts (`backend/invest/funds.go`; replaces 034's daily note-to-bank
  matching): each broker and client code gets `Assets:Broker:<broker>:<code>:Funds`, a `wallet` in the
  registry owned by the demat's owner, made with the first contract note; notes post their net there,
  never to the bank. A bank debit or credit (statement line or unanswered phone proposal) that names
  the broker (institution words, or known aliases in a narration or UPI handle) is re-booked as a
  transfer with the funds account, so it is neither spending nor income (`broker_transfer`;
  attribution, settle-up, subscriptions, bills, Splitwise and trip tagging leave it out through the
  `investment_settlement` view). Payout emails (`backend/invest/brokermail`: a Zerodha-shaped and a
  Groww-shaped template, then a generic one, then the `email_extract` task when a model is set) record
  amount, date, bank last four and client code (`broker_payout`) and match the bank credit of that
  amount within 3 days, even one that doesn't name the broker. Funds / ledger / quarterly-settlement
  statements arriving as attachments record their closing balance (`funds_statement`) and are compared
  with the funds account on that date. Mutual funds have no funds account: each CAS purchase, SIP,
  redemption and dividend payout (`fund_settlement`) is matched to the owner's bank entry of the same
  amount within 3 days whose narration names the fund house or a registrar / platform (CAMS, KFintech,
  BSE StAR, MF Utilities ...), and re-booked against the fund house's clearing account. Inbox items
  after 3 days: `payout_unmatched`, `broker_txn_unmatched` (a broker credit with no payout email, or a
  narration that could be either of two accounts with one broker), `mf_settlement_unmatched` (only
  from the owner's first bank entry on), and `funds_mismatch` (with the difference). Booking runs with
  the `people` job before transfers are paired; payout emails and the items run in the daily
  `settlements` job at 10:00 IST. Each item resolves itself once matched.

### Not yet / unverified

- No tax figure appears until the owner approves the rules (`rules-add-source`, `rules-cite`,
  `rules-golden -draft …`, `rules-activate`).
- Surcharge and losses carried forward from earlier years are not computed (the run says so).
- The CAS layouts (CAMS / KFintech, NSDL / CDSL) follow the statements as remembered, not yet
  checked on real ones.
- Broker and fund-house recognition in bank narrations and the payout templates follow synthetic
  shapes; real Zerodha / Groww / registrar narrations and mails are still to be checked. Funds
  statements in an email's body can't be read (intake redacts balances); attachments can.
- A narration naming a broker the owner has two client codes with, and a mutual-fund line with no
  bank entry, can only be resolved by importing the missing entry for now: there is no API yet to
  pick the account or the entry by hand.
- Demat pools created before migration 035 move to the funds account from their next note on; the
  earlier notes' nets stay on the old `Assets:Clearing:Brokers:...` account (test data only so far).
- Equity fund units come in as a guess about their tax type and block the run until confirmed
  (`confirm-instrument`). No inbox item asks for it yet.
- Advance-tax reminders give no instalment amount: that needs total income, which isn't recorded.
- Equity share prices are entered by hand (`set-price`). Fund NAVs come nightly from AMFI's public file
  (`https://www.amfiindia.com/spages/NAVAll.txt`, approved by Kairav on 2026-12-04; `AMFI_NAV_URL=off`
  turns it off) and from each CAS.
- The exit check needs a month of real emailed contract notes, bank statements and a depository CAS.
- Not built: the AIS / 26AS cross-check, the family portfolio view, and a books-check cross-check of
  realised gains.

## P3 People and pay (built, not yet on real data)

### Attribution, routing and balances

- Every debit gets the three facts (paid from, spent by, spent for) without a model
  (`backend/attrib`): the account's sole user, a payment app's notification on a user's phone, past
  answers for the account and merchant (at least 3, 80% agreeing), the account's family default, else
  the spender's own. A pending proposal carries them; once posted, `txn_attribution` holds them.
- An unknown spender sends "Who made this?" (`who_made`) to the account's managers (the owner when
  none) with the household's members; a known one gets the usual details question. Anyone with a
  question on the proposal may answer (`action: "who"`, `spent_for`). Unanswered questions reach the
  evening digest after 12 hours and, after 3 days, a `details_overdue` inbox item for the managers.
- Statement-only debits are attributed from the account alone (job `people`); unknown ones count as
  unattributed in balances.
- Money moved between two household accounts is paired (`settle.PairTransfers`, unique mutual
  sides) and moved to `Assets:Clearing:Household-Transfers`: neither spending nor income.
- `GET /settle/balances`: who owes whom, from the facts, the settlement policies (reimburse,
  allowance, family) and household transfers; the family pool is party 0.
- `settle.Suggest` (job `people`) keeps one `settle_up` inbox item per balance of ₹100 or more, for
  the debtor (the admin for the pool), with a `upi://pay` link to the creditor's own account's UPI ID
  (a family account's for the pool); it resolves when the balance goes.
- Also from the Android thread's testing: two reference-less payments from one phone are no longer
  merged, OTPs are redacted even with an amount in between, and new households get starter
  categories.


### Splitwise matching

- `backend/match`: one deterministic scorer for Splitwise now and refunds later. Score = 0.6 amount
  (exact 1; within the fee tolerance of 2%, at least ₹5, 0.7 to 0.3) + 0.3 date (same day 1, then
  0.85 / 0.7 / 0.5 up to ±3 days) + 0.1 description overlap (shared meaningful words over the smaller
  set). Auto-link needs ≥ 0.85 and a 0.15 lead over the runner-up, so an exact amount within a day
  links alone, a fee difference never does, and two look-alike debits never do.
- Sync now keeps each item's paid share, settle-up flag, description and date on `splitwise_link`
  (`005_people.sql`). Links synced earlier have no paid share and are skipped until Splitwise sends
  a newer version.
- `splitwise.Match` (job `splitwise_match`, every 15 minutes per household with a Splitwise
  connection) looks at unmatched INR items from the last 120 days that moved the member's money: an
  expense they paid (bank amount = their paid share) or a settle-up they paid or received.
  Candidates are plain two-posting entries on one registry account the member owns, manages or uses,
  ±3 days, not reversed, not already matched, not a paired household transfer.
- On a link it posts a reclass from wherever the bank entry's money sits (the captured payment's
  category, else the statement line's Uncategorized side): paid − own share to
  `Expenses:Splitwise:Uncategorized` for an expense, the full amount to
  `Assets:Clearing:Splitwise-Settlements` for a settle-up. The category ends at the member's own
  share; both Splitwise accounts net to zero per matched item. The match records the bank entry,
  reclass entry, score and the account it took from.
- Nothing clear three days after the item's date opens a `splitwise_unmatched` inbox item (one per
  link; refreshed, resolved when a match is found later, left alone once dismissed).
- An edited Splitwise item reverses its reclass and forgets the match inside Sync; the next run
  re-matches the new version. A deleted item also resolves its unmatched item.
- `splitwise.Recategorized` redoes the reclass when the entry's category changes; `capture.Apply`
  calls it after `Place`, which moves the full amount.

### Contacts and UPI

- `POST /contacts` and `GET /contacts` (phone-signed, per member): contacts keyed by the phone
  number's SHA-256, never the number; UPI IDs sent by the phone are confirmed.
- `contacts.Learn(ctx, q, proposalID)` saves an unconfirmed UPI ID from a confirmed SMS or
  notification debit when the payee's name matches exactly one of the member's contacts
  (case, word order and honorifics ignored) and no contact of theirs has the ID yet. Called after
  every confirmed or changed answer.
- `upi.Link` builds `upi://pay?pa=&pn=&am=&cu=INR&tn=` with percent-encoding (spaces as `%20`),
  two-decimal amounts, no amount for the type-it-yourself fallback, notes cut to 50 characters, and
  `""` for anything that isn't a UPI ID.

### Not yet

- Statement-only debits with an unknown spender count as unattributed but don't ask "Who made this?".
- A screen or endpoint to confirm or reject a suggested Splitwise match by hand (`method =
  'confirmed'`); the borderline LLM step from the spec.
- Learning UPI IDs from Splitwise friends (`learned_from = 'splitwise'`).
- Matching for non-INR Splitwise items (still an `unsupported_currency` inbox item).

## P4 Context (in progress)

Exit check: one real budgeted context (a trip, event, project or renovation) tagged at least 90%
correctly; no refund missed.

### Obligations engine

Built (`backend/oblig`, migration 007, tick job `obligations`, `GET/POST /obligations`,
`POST /obligations/{id}/close|cancel`; see docs/api.md):

- Matching (`oblig.Match`): the matcher JSON (`direction`, `registry_id`, `counterparty_words`,
  `merchant_key`, `reference`, `amount_tolerance_pct`, `open_ended`, `window_days`, `recurrence`, `mode`,
  `minimum_paise`) is scored with backend/match (amount, date window, text). A link needs the
  obligation's clear best (`match.Pick`) to also be the entry's clear best among all open obligations;
  ambiguity stays open for a person. Text evidence is required whenever the matcher has any; without it
  only an exact amount on the named account counts. One entry settles at most one obligation (unique
  index on `obligation_match.entry_id`). Refunds and reimbursements close on the matching credit (late
  ones too); subscriptions record each charge and roll to the next period; settlements are left to
  settle-ups.
- Refunds from messages: `oblig.Detect` (keywords and patterns, table-tested on synthetic SMS) runs on
  every captured SMS or notification, parsed or not. A failed or declined payment opens a refund only
  when money left the account (or a refund is promised): due in 7 calendar days. "Refund initiated" /
  "will be refunded": 7 working days (Mon-Fri, no holiday calendar). A second message about the same
  refund (same reference, or same amount and merchant) extends the existing one; the same raw event
  never opens two. "Has been credited/reversed" opens nothing (the credit closes the refund).
- Card bills: the statement parser now reads Payment Due Date, Minimum Amount Due and Total Due (one
  line or label row + value row; table-tested); the import stores them on `statement_import`. After a
  statement import (API upload and email intake) and on each tick, `oblig.AfterStatement` settles open
  bills with payments into the card (credit postings, household transfers included; partial payments
  add up) and opens the new bill for the card's manager, superseding an older open bill of that card.
  Inbox `card_bill_due` at 5 and 1 days before, "overdue" (escalated) after, and "paid only the minimum"
  when payments reach the minimum but not the total.
- Subscriptions: from the ledger (same merchant key, else narration words; ≥3 charges a month or a year
  apart; each within 10% of the latest; still running) and from mandate / AutoPay / standing-instruction
  messages. `subscription_alert` for a charge missing 5 days after its date (the obligation rolls on) and
  for a price change over 2% (the new price is kept).
- Escalation: refunds past due → escalated + `refund_overdue` with a drafted follow-up email (subject,
  body naming merchant, amount, date, reference) and dispute steps (merchant, bank dispute/chargeback,
  UPI complaint, grievance officer, RBI Ombudsman); reimbursements → `reimbursement_followup` every ISO
  week once due.
- Every inbox item and obligation carries a dedupe key; the tick job is idempotent (tests re-run it).

Not yet:

- Return pickups opening refunds; email bodies are not run through `Detect` (booking cancellations
  open refunds through `backend/booking`, below).
- The borderline band (LLM proposes, member confirms): ambiguous matches simply stay open.
- Trial-ending alerts; return-window reminders before expiry; partial refunds.
- The redactor turns `dd-mm-yyyy` dates and 8+ digit references in message text into `XX1234`, so a
  mandate's numeric next-debit date is lost (a date written `05 Dec 2026` survives) and a refund's
  reference only comes through when the phone's template parsed it.
- A merchant refund credited to a card counts toward that card's bill once no refund obligation claims
  it (refunds are matched first).

### Contexts, trips and bookings

Built:

- `backend/booking`: booking emails (email intake's `alert` and `other` emails; intake currently stores every
  non-statement email as `alert`) are read once each by the `contexts` tick job (`booking_email_check` marks
  them). Deterministic templates first: labelled fields of the common confirmation shapes for flights,
  trains, buses and hotels (reference, provider = the sender's display name, dates, origin/destination or the
  hotel's city, amount, cancellation terms), read from the redacted text (so a 10-digit train PNR is its last
  4). 12 synthetic confirmations (3 per kind), 4 cancellations and negatives in `extract_test.go`. Only when
  no template reads it and the email is `other` or talks about a reservation, the `email_extract` task reads
  it (`booking.RouterLLM`); every value is x-literal, the router enforces the task's confidence floor, and the
  amount is re-checked against the text in code. No router: templates only.
- Bookings are one per (kind, reference). A cancellation marks the booking cancelled and opens a refund
  obligation via `oblig.Open` (dedupe `refund:booking:<id>`; expected = refund stated, else booking amount;
  due = date stated, else "within N (working) days", else 7 days; matcher `{direction: credit,
  counterparty_words, amount_paise}`). A cancellation for a booking never seen creates it, cancelled.
- `backend/contexts`: proposals from bookings (overlapping bookings merged into one trip; home = where the
  first journey starts, excluded from places; a lone one-way journey is open-ended), from new Splitwise
  groups (by `splitwise_link.group_id`; first item within 30 days; groups aren't stored by sync, so the name
  is "Splitwise group N"), and from spending in another city (home = most frequent city of the member's
  captured debits over 60 days; ≥2 consecutive days elsewhere). A booking or group over an existing trip's
  dates joins it. Each proposal opens a `context_proposed` inbox item; confirm/reject via the API; a rejected
  proposal is never proposed again (`context.proposal_key`).
- Tagging (job `contexts`, every 15 minutes, and on confirm; rules since reworked for any budgeted context, see
  *Generic budgeted contexts* below): members' debits in the window, tagged by the agent when the Splitwise item they paid is in the context's group, the phone's place city is one of the
  context's places, or the narration/payee names one; skipped when the phone was elsewhere; otherwise one
  batched `context_question` per (context, member) with up to 10 entries. Member tags (`set_by user`) and
  "not part of this" (`txn_context_excluded`) are never changed by the agent. Household transfers,
  reversed entries and other members' accounts are never tagged. Synthetic trip test: 9 of 10 trip spends
  tagged, the tenth asked, no home spend tagged.
- Capture: `context_id` on `POST /events`, kept only for an active context of the household; the entry is
  tagged when posted (`capture.Place`).
- Budget burn on `GET /contexts/{id}` (member-visible spend, %, days left, "70% spent, 3 days left") and
  `context_budget` inbox items at 80% and 100% (once each).
- Closing a reimbursable context opens a reimbursement obligation for everything tagged (`reimb:context:<id>`).
- API: `GET/POST /contexts`, `GET/PATCH /contexts/{id}`, `POST /contexts/{id}/confirm|reject|close`,
  `POST/DELETE /contexts/{id}/tag`, `GET /bookings` (docs/api.md). Migration `008_contexts.sql`.

Not yet:

- City names are compared as written: a booking to "Goa" and a phone place in "Panaji" don't match; places
  with a real city need the phone's place clusters to carry the same name, or the member edits `places`.
- Calendar and dictation proposals; auto-closing a trip after it ends; un-proposing a trip whose bookings are
  all cancelled; a refund matched to a credit (the obligation matcher is another thread's).
- Spend counts every tagged entry's amount (a refund tagged by a member is not netted).
- The P4 exit check (one real budgeted context tagged ≥90% correctly) needs a real one: a trip, an event,
  a project or a renovation.

### Generic budgeted contexts

The owner widened P4 from trips to any budgeted context: an event (wedding, party), a project, a
renovation or anything else. Built (migration `040_context_generic.sql`):

- Kind `other` (default for a context made through the API or a Splitwise-group proposal; bookings and
  city clusters still propose `trip`). `PATCH /contexts/{id}` can change the kind.
- `context.match_terms` (vendor or payee words a member sets, ≤ 20, 2–40 characters) and
  `context.category_account_ids` (linked categories, checked to be the household's Expenses/Income
  accounts outside the registry). `GET` also returns `learned_terms`: the merchant keys and counterparty
  words (≥ 4 letters, payment noise left out) of captured payments members tagged to it by hand.
- `contexts.Decide` reworked around generic signals, in order: Splitwise group → tag; match/learned
  terms or learned payee → tag; linked category → ask; location only when the context has places
  (in a place → tag, elsewhere → skip, narration names a place → tag); otherwise ask only when it has
  places. A home-city wedding or renovation (no places) no longer skips every spend as "elsewhere", and
  a three-month renovation no longer asks about every debit in its window.
- Dictation: "wedding budget 5 lakh", "start a project for the kitchen renovation, budget 2 lakh",
  "Diwali party budget 30k", "ganpati puja ka budget 25 hazaar" propose a context with kind event
  (wedding, party, function, puja, birthday, anniversary …), project (renovation, repair, project,
  interior …) or other, the amount said as its budget and a name from the words; "spent 5k from the
  party budget" stays an expense. 10 new parser cases.
- Wording: questions, comments and docs say "context" or the context's name; trip wording stays only
  where it is about trips (booking and city-cluster proposals).
- Tests: `Decide` table (every rule, including a home-city event with no places), a renovation (terms
  tagged, a hand-tagged vendor learned and its next payment tagged, category spends asked, home spends
  neither tagged nor asked), a wedding with a Splitwise group and a budget alert, create validation,
  the API (`TestContextsAPIGeneric`), and the synthetic trip still at 9 of 10 tagged.

Not yet:

- Learned terms come only from captured payments (a hand-tagged statement line has no payee to learn).
- A linked category asks even when a location signal would tag (rule order as specified).

### Dictation, cash floats, bills and the family calendar

Built (migration 009, packages `backend/dictation`, `backend/floats`, `backend/bills`,
`backend/deadlines`, routes in `backend/api/family.go`, tick job `family_reminders`; see docs/api.md):

- Dictation: `POST /dictation` (transcript or audio), `GET /dictation/{id}`,
  `POST /dictation/{id}/confirm`. Deterministic English/Hinglish parser (38 table cases plus an
  amounts table: digits, `1,250.50`, `2k`, `1.5 lakh`, English and Hindi number words; relative and
  named dates in IST), then the router task `dictation_intent` only when the parser can't read it
  (literal-copy schema; amounts and dates converted in code). A model reading or a low-confidence
  parse always comes back as `needs_confirm`. Outcomes: expense proposal through `capture.Propose`
  (channel `dictation`, raw event source `dictation`; an SMS for the same spend later dedupes
  against it), linking an existing SMS proposal when no source was said, float, refund obligation
  (`oblig.Open`), inbox reminder, question answered deterministically from what the member may see,
  proposed trip context (`contexts.Create`). Confirmed readings are written as router labels.
- Cash floats: `Assets:Cash:Float:<holder>`, funding from the giver's wallet or an account they use,
  top-ups, draw-down by dictated cash spends, `float_low` (<10% left or negative), close by return
  or write-off (note required).
- Household bills: CRUD with creator/payer/admin rights (RLS); `bill_due` 3 days before, payment
  matching with backend/match (text must name the bill), `bill_missed`, give-up after 15 days,
  `bill_jump` above 20%.
- Family deadlines: CRUD with creator/responsible/admin rights; 30/7/1-day `deadline_due`, a later
  stage resolving the earlier, roll-forward of recurring events, one-offs marked done.
- Tests: parser tables, DB tests per package (draw-down and close, bill nudge → missed → paid late
  and dearer → paid early → give-up, deadline stages and roll-forward), and `TestFamilyAPI` for
  access control over the HTTP routes.

Phone side (Android, see docs/android.md): a "Say it" button on Captured, To answer and Plans with
hold-to-record audio (AAC, 60 s at most, kept and retried when the upload fails), a typed line, and the
phone's own recogniser only when it runs on the device; the confirm card shows what was read and lets
the member fix the amount, what and category of a `needs_confirm` reading, or retype one that wasn't
understood. A Plans tab lists trips (confirm or reject a proposal, start one, end one, and "tag new
payments", which sends `context_id` with every capture until the trip ends), the trip questions with
yes/no per entry, reminders (refund and reimbursement follow-ups with a copyable email), money we're
waiting for (open a refund, reimbursement or return window by hand, cancel), bills, deadlines and cash
floats (give, return, write off). Checked end to end against a local backend in `E2eTest`.

Not yet:

- Posting a dictated split to Splitwise (the split is recorded as `spent_for: shared` with the
  names; the Splitwise draft is not created).
- Bill payments matched only on the payer's own accounts; a bill paid by someone else stays missed.
- A monthly deadline on the 31st drifts to the clamped day after a short month.
- Not tried on real audio or real bills.

### Splitwise linking for every member (Composio managed OAuth)

Owner's request (2026-12-04): Splitwise must not be tied to one person's hand-made secret; every
member links their own.

Built:

- One deployment-wide Composio project: secrets `COMPOSIO_API_KEY` and
  `COMPOSIO_SPLITWISE_AUTH_CONFIG_ID` (a Splitwise auth config with Composio-managed OAuth), optional
  `COMPOSIO_BASE_URL`, `COMPOSIO_SPLITWISE_TOOLKIT_VERSION` and `PUBLIC_URL` (callback page). No
  per-member secret; no token is stored.
- `splitwise.Composio` / `ComposioAPI` (stdlib only): Composio's v3.1 REST API, `x-api-key`.
  `POST /api/v3.1/connected_accounts/link` (`auth_config_id`, `user_id`, `callback_url`) →
  `redirect_url` + `connected_account_id`; `GET`/`DELETE /api/v3.1/connected_accounts/{id}` (delete
  with `revoke_on_delete=true`, retried without it on a 400); `GET /api/v3.1/tools/{slug}`
  (`input_parameters`, JSON-schema or flat form) so only declared arguments are sent;
  `POST /api/v3.1/tools/execute/{slug}` (`user_id`, `connected_account_id`, `arguments`, optional
  `version`) → `{data, successful, error}`. The MCP client and this one share the readers in
  `tools.go` (paging, unwrapping, finding `user` / `expenses` / `friends`).
- Per member: Composio user `money-<household>-<member>` (ids only) and the connected account id on
  `splitwise_connection` (`041_splitwise_composio.sql`: `provider` env|composio, `status`
  pending|active|expired|revoked, `composio_user_id`, `composio_account_id`, `pending_account_id`,
  `splitwise_user_name`, `status_reason`, `linked_at`, `unlinked_at`; `token_env` and
  `splitwise_user_id` nullable; inbox kind `splitwise_relink` via the 005 DO block).
- `splitwise.Linker`: `StartLink` (drops an unfinished link; an expired/unlinked account is deleted at
  Composio at once, a working one keeps syncing until the new one is ACTIVE and is deleted then),
  `Check` (finishes an ACTIVE link by reading the Splitwise user; drops a FAILED one with the reason;
  refuses a different Splitwise user than the one already synced; marks an active account Composio
  reports dead as expired), `Unlink` (deletes at Composio, status revoked, synced data stays).
- `splitwise.Poll` is the tick job: finishes waiting links, skips pending/expired/revoked, syncs; a
  lost grant (Composio status not ACTIVE after a failed tool call → `ErrRelink`) marks the connection
  expired and opens one `splitwise_relink` item per connected account, resolved by the next link.
  `tick.SplitwiseFromEnv` picks Composio, direct API key or legacy MCP per connection.
- API `POST/GET/DELETE /splitwise/link` (the member's own link) and the unsigned callback page
  `GET /splitwise/linked`. `moneyctl link-splitwise -member ID -composio` (prints the link, waits,
  prints the Splitwise user) and `moneyctl unlink-splitwise -member ID`. `-token-env` and the MCP
  flags still work.
- Android: People tab "Splitwise" row (status, Link / Open again / Unlink with a confirm), a "Link
  Splitwise" button on the `splitwise_relink` inbox item; the link opens in the browser
  (`ACTION_VIEW`, no SDK or permission) and the status is re-read on resume. Core DTO + client test.
- Tests: a fake Composio server (`splitwise/composiotest`); the existing two-round sync test passes
  through Composio with identical ledger results; two members linked independently sync only their own
  data through their own accounts; relink, expiry → one inbox item → relink resolves it, wrong
  Splitwise user, failed link, unlink; `TestSplitwiseLinkAPI` over HTTP.

Not yet / unverified:

- Not run against the real Composio API. Confirmed from Composio's docs: the v3.1 paths, `x-api-key`,
  the link request/response fields, `input_parameters`, the execute body and response. Not confirmed:
  the full status enum (seen: INITIALIZING, ACTIVE, FAILED, EXPIRED, INACTIVE, REVOKED; anything not
  ACTIVE or INITIALIZING/INITIATED is treated as dead), where `revoke_on_delete` goes (sent as a query
  parameter), the query parameters Composio adds to `callback_url`, and whether a second connected
  account for the same user and auth config is allowed while the first is active (relink).
- An admin linking for another member goes through `moneyctl` only (the API links the caller).
- The Android app module was not compiled here (no Android SDK); `:core:test` passes.

## C4 Card statements, minimum due, reward points (built, synthetic messages only)

- `backend/cardstmt` reads a card's statement or payment-due notice (total due, minimum due, due date,
  card's last 4, bank) and reward points (balance, points expiring and when) from SMS, notifications and
  emails already stored as raw events, by a cursor (so backfilled mail and SMS are read too). Migrations
  082 (`card_statement`, `card_notice_cursor`) and 083 (`reward_points`, inbox kind `reward_points_expiring`).
- The obligations pass reads them first; `oblig.CardBills` opens the card bill from them exactly as from an
  imported statement (same dedupe key: card and due date, so the SMS, the email and the PDF are one bill).
- Before paying: the 5-day and 1-day card bill cards carry a warning (`oblig.MinimumWarning`) when the
  minimum is less than what is left: pay the full amount; the minimum alone costs about 3.5% a month and
  new spends lose their interest-free days. The existing "paid only the minimum" card says the same after.
- Reward points expiring within 30 days, and again within 7, open a card for the card's manager.
- Phone: card statement, due and points SMS go up unparsed (`CapturePolicy.isCardNotice`), never
  nudged; the backend stores them as sources and answers `ignored`. Both redactors keep a dashed
  day-month-year date (20-12-2026) instead of taking it for an account number.
- Agent read tool `card_statements`: each card's latest bill, paid so far, still due, the warning, its
  points, and notices for cards not on file.

Not yet: reward points from statement PDFs; a card not on file gets no bill until it is added (the notice
is tied to it then).

## C2 Subscriptions, autopay mandates, shared subscriptions (built, synthetic messages only)

Migration 087 (`subscription_info`, `mandate`, `mandate_entry_seen`); 088–089 left free.

- **Mandate list**: every UPI AutoPay, e-mandate/NACH, standing instruction or card autopay seen in a set-up or charge SMS/alert (`oblig.fromMandate`) or a past year's statement narration (`oblig.MandatesFromLedger`: NACH, ACH, ECS, AutoPay, SI), one per account and payee, with amount or limit, last charge and the subscription it pays. A revoke/cancel message marks it revoked and stops its subscription; pause marks it paused.
- **Trials**: an email (or alert) saying a free trial ends on a date opens the subscription it turns into, due that day, with a "Keep it / I'll cancel it" card; another card 2 days before if unanswered. The first charge clears the trial.
- **Price hikes**: an announced new price on a subscription the household has becomes a card (ignored for services it doesn't pay); a charged rise also becomes a card unless it was announced (the old `subscription_alert` stays).
- **Unused**: "Still using X?" with the last year's spend, at most one card a day per member, every 180 days per subscription (yearly ones only in the 14 days before renewal). "Cancel" stops expecting it when no charge comes; a charge after "cancel" becomes a card ("Refund due" opens a refund to expect).
- **Paid twice**: two subscriptions to one service (merchant key or name) on different accounts or members.
- **Shared**: once the member split a charge, "Split X every time?"; yes marks each later charge's proposal with the same people or Splitwise group, so it isn't asked again. Creating the Splitwise expense is still N4 (after confirmation).
- Agent: `list_subscriptions` (read), `update_subscription` (context lane, undoable). App 0.7.0: "Subscriptions and autopay" page in the menu.
- Exit check pending real data: trial and price wording from real mail; mandate narrations from real statements.

## F1 Allowances and money requests (built, synthetic messages only)

- `backend/allow`, migrations 090 (`allowance`, `money_request`, row-level security: the member, the
  payer or approver, and admins) and 091 (inbox kinds `money_request`, `money_request_answer`,
  `allowance_due`, `allowance_budget`).
- A member asks for money (amount, what for, whom: a named member or any admin). The approver's card is
  "Approve & pay ₹X": the phone approves, then opens the UPI app with the requester's UPI ID (an account
  they own), the amount and the purpose filled in. "Paid in cash", "Say no", and a reply box that reads
  "ok but 1500" (approve ₹1,500), "no, …" (declines with the note) or "paid in cash" in code, no model.
- Pocket money: weekly (a weekday) or monthly (day 1–28), from a start date. Each period's instalment is
  an approved request with a pay card for the payer ("Skip this time" cancels it). Pausing or stopping
  cancels an unpaid instalment. Only the payer or an admin sets one up or changes it.
- Sources close it, never a tap: in the family job, the payer's debit of the same amount naming the
  requester (first name or a UPI ID of theirs), or the requester's credit of the same amount, from the
  day before it was asked (or the period start) to 14 days after. The requester hears approved, no, paid.
- Optional budget: the member's own spending (spent by them, for themselves) in the period; a card at 80%
  and at 100% (the payer hears at 100%).
- Agent: `pocket_money` (read, row-level security) and `request_money` (context lane, undo withdraws).
- App 0.8.0: Plans has Pocket money and Money requests sections (set up, pause, stop; ask, withdraw);
  a `pay` action with a path approves before opening the UPI app.

Not yet: the parent's debit for pocket money is filed like any other payment (no automatic "Allowance"
category); push notifications for request cards wait on FCM.

## T1 Investments and tax screen, rule approval in the app (built, synthetic data only)

- `backend/taxview`, no migration (100–101 stay free). `GET /invest/overview` is the member's own
  holdings (FIFO cost, latest price, value and gain; unpriced ones counted apart), cash with each broker,
  the year's capital gains and advance-tax position worked out live on the approved rules (nothing
  stored), and instruments whose tax facts are only guessed ("That's right" confirms them).
- Rule approval: `GET /tax/rules` lists each draft with its source and quote, the approved version it
  would replace, other drafts for the same dates, the golden tests with it laid over the approved rules
  (a test that needs another unapproved rule counts as "not run", not failed), and the caller's own tax
  for this and last year with and without it. `POST /tax/rules/{id}/approve` is admin only, needs a
  citation (title, section, the passage; stored as the source text and quoted in full) and no failing
  golden test, then calls `activate_rule_version()` with the admin's name. `reject` sets a draft aside.
  The agent has no tool that approves anything.
- The admin's home gets a `tax_rules` card (new `open` action) while some rule has drafts but no
  approved version today. Tax-harvesting nudges are off (`taxplan.HarvestNudges`), per the owner.
- App 0.9.0: "Investments and tax" page in the menu (summary, tax for this or last year, advance tax,
  filing pack shared as CSV, facts to confirm, rules to approve with a cite dialog, holdings, broker cash).
- Exit check pending: Kairav cites and approves the real rules from the Act on his phone.

## F2 Cash and domestic staff (built, synthetic data only)

Migrations 093 (`staff`, `staff_event`, dictation intent `staff`) and 094 (inbox kinds `staff_found`, `staff_payday`, `staff_payment`, `staff_bonus`); 095–096 left free. Package `backend/staff`, run by the family job every 15 minutes.

- **Cash**: floats already worked ("gave Mom ₹5,000 cash", her dictated spends draw it down). New: an ATM withdrawal (bank SMS/alert/email saying ATM, cash withdrawal, NFS WDL...) is suggested as cash moved to the account owner's wallet (`Assets:Cash:<name>`), so cash spends draw on real cash; the member or the gate still confirms it. Staff paid in cash by someone holding a float draws the float.
- **Found from payments**: the same UPI payee, about the same amount (±25%), around the same day, in 2+ of the last 4 months, not a business or known merchant, not an autopay and not something the household filed elsewhere, becomes a "Do they work for you?" card (Cook / Driver / Help / Not staff). Confirming links the last 60 days of their payments as salary; "Not staff" never asks again.
- **Pay**: later payments to them link as the month's salary when within 30% of what is due and it isn't paid yet; anything else gets "₹2,000 to Ramesh: what was it?" (Salary / Advance / Bonus / Other). Cash pay is said ("paid the cook 8000", "Sunita ko 2500 advance diye") or tapped on the pay-day card, and becomes an ordinary proposal (category Expenses:Home:Staff, spent for the family) from the payer's float or wallet, behind the gate.
- **Pay-day card**: cash salaries on the pay day, UPI ones 3 days after if no payment showed up: salary, less leave beyond the paid days (only when the household turns on "cut for leave"), less the advance held back (all of it, or a set amount a month), plus bonuses owed. "Paid ₹X cash", "Pay by UPI", "Not yet", or words ("paid 7,500", "2 days leave", "advance 1000").
- **Leave**: "maid on leave 2 days", "Ramesh didn't come today" (dictation), or words on any staff card.
- **Bonus**: three weeks before Diwali (dates 2026–2030 in code), one card per person: last Diwali's bonus or a month's salary, "Gave ₹X cash" or "Add to next salary".
- Agent read tool `domestic_staff`. App 0.11.0: "Staff: cook, driver, help" page (confirm people found, this month's pay, recent records, words per person, add someone).
- Not yet: other festivals' bonuses; spreading a leave cut over a different month length than 30 days.

## H1: bills and deadlines found from sources (PR #45)

- `backend/found` reads every new SMS, notification and email once, in code: biller bills (electricity, gas,
  broadband, water, postpaid, maintenance, rent) and deadline notices (premiums, policy and vehicle renewals,
  PUC, FD maturity, property tax, fee last dates, SIP dates). Payments to known billers with no bill tracked
  are found once a day. Card dues stay with `cardstmt`.
- A notice for a tracked bill records what was billed, moves the due date and raises `bill_jump` before it is
  paid; a tracked deadline moves to the date named. Anything new asks the member who got it "Who pays it?"
  (`bill_found` / `deadline_found`: one tap per member, "Not ours", or words).
- Due cards and the Plans lists have "Add to calendar" (the phone's calendar app; no Google scope).
- Migrations 084–086. App 0.12.0.

Not yet: notices inside PDF attachments (only the email text is read); a bill's cadence is assumed monthly
until changed.

## N1: people ledger, loans and gifts (built, synthetic data only)

Migration 161 (`loan_account`, `person_money`, `loan_nudge`, inbox kinds `loan_reminder`, `loan_owed`, `loan_found`, `loan_confirm`, dictation intents `loan`, `gift`); 162–169 left free. Package `backend/people`, run by the family job.

- **Found from payments first.** A UPI or bank payment to or from a person (not a business, a household member or staff) gets "Lent to Ravi" / "Gift to Ravi" (debit) or "Ravi paid back" / "Borrowed from Ravi" / "Gift from Ravi" (credit) on its card. It is one sure chip only when it is almost certain: the amount fits a loan open with them (and they have no Splitwise balance), or the payment's own text says loan or gift words (udhaar, shagun...). Otherwise the options sit in "What was it?" after the payee's usual categories. A shop paid on a person's UPI ID keeps its usual chips.
- **Booked like any payment.** Filing to `Assets:Loans:<member>:<person>` (lent) or `Liabilities:Loans:<member>:<person>` (borrowed) moves the money there instead of spending or income; repayments file to the same account. Gifts file to `Expenses:Gifts` / `Income:Gifts` with the person recorded. `people.Sync` keeps `person_money` in step with whatever the payment is filed as (refiled or left out: the row goes). Loan accounts are never learned by merchant memory, so a loan is never auto-posted.
- **Found pairs.** ₹X to a person and the same ₹X back from them within 120 days (not a split, not a Splitwise item) asks "Was that a loan they paid back?"; Yes files both.
- **Gentle reminders.** 30 days after lending (or 30 days before a due date said), the lender gets a card: Send a reminder (share sheet with a friendly message and their UPI ID), Paid in cash, Let it go (moves what's left to Expenses:Gifts), Next month, or words ("paid 2000 in cash", "ask in March"). Then 30, 30, 60, 60, 90 days apart, at most 6. A borrower gets "You still owe Ravi" with Pay (their UPI ID from contacts or a past payment).
- **Cash, earlier loans, gifts with no payment.** Said ("lent Sunil 2500 cash", "Ravi owes me 10000 from March", "the Mehtas gave 5100 shagun at the wedding") or added on the People screen. Cash moves between the wallet and the loan account; earlier loans open against opening balances; gifts with no payment are notes (amount or a thing, occasion, optionally for the whole household).
- **Splitwise stays separate.** Splitwise debts stay in Splitwise's person accounts and are shown beside a person's loans, never copied; a repayment chip is not sure while they also have a Splitwise balance (it may be a settle-up, which PR #59 files).
- **Privacy.** Loans are the member's own (RLS); household gifts are visible to every member.
- **Agent tools.** `people_ledger` (read), `record_gift` (context lane, undoable), `note_loan` (money lane: a `loan_confirm` card the member taps; nothing booked by the agent). No model is needed for any of it: chips, reminders, replies and dictation are read in code.
- **Gift and occasion budgets** reuse budgets of any kind: a gift paid during a running plan ("Diwali gifts") is offered for that plan like any payment.
- App 0.17.0: People screen "Loans and gifts" (per person: owed, since, gifts each way, Splitwise beside; history, Paid in cash, Let it go, Pay; Add a gift, a cash loan or one from before), share action on cards, the person line under a payment card's question.
- Not yet: asking who a gift bought at a shop was for; interest on loans; reminders by push (no FCM yet).

## N3: SIPs, dividends, IPO money and the AIS (built, synthetic data only)

Migration 180 (`sip`, `sip_instalment`, `dividend`, `ipo_application`, `ipo_settlement`, `ais_import`, `ais_line`,
`ais_check`; inbox kinds `sip_missed`, `dividend_check`, `dividend_missing`, `ipo_blocked`, `ais_mismatch`); 181–189 free.
Packages `backend/invtrack` (run by the daily settlements job after `ReconcileFunds`) and `backend/ais`.

- **Read in code, never a model**: fund-house / registrar / broker / bank SMS and mail for SIP confirmations,
  failures, registrations, cancellations and upcoming debits; dividend payment advices (gross, TDS, net) and
  announcements (per share, record date, payment date); IPO bids and blocks, allotments, non-allotments, releases and
  debits. Marketing ("start a SIP", "upcoming IPO") is skipped. SIP dates are no longer deadline cards (H1).
- **SIPs** also come from SIP purchases in a CAS and from the same debit to a fund platform a month apart.
  Instalments link to the bank debit. A missed one is only called missed while the member's bank lines keep arriving.
- **Dividends**: booked only when two sources agree (notice and credit, same net within 10 days) or the bank
  narration says dividend and names the company; a declared dividend's gross is per share x shares held before the
  record date (from trades), and a credit up to 15% under it counts (TDS). Mutual-fund dividends stay with the CAS.
- **IPOs**: the debit for allotted shares moves to `Assets:Investments:<owner>:IPO` and counts as an investment
  settlement. The shares themselves still arrive through contract notes / the depository CAS.
- **AIS**: dividends per company (SFT-015 / TDS-194 deduplicated), interest per bank (savings vs deposit by
  narration), and the year's securities sales against disposals; differences above ₹10 or 1% are cards.
  Salary, rent and purchases are listed, not compared. The AIS layout is written from the published description
  and synthetic samples; it has not been checked on a real AIS PDF.
- App 0.17.0: Investments page shows the AIS check (with the two answers), SIPs, the year's dividends and IPOs.
- Not yet: IPO shares as a trade (cost and date for capital gains) before the depository statement shows them;
  bonus/split corporate actions from registrar mail; TIS (the summary view) and 26AS.
## N4: email drafts for money actions

- `backend/drafts` writes the email behind each action from the records (templates, no model): dispute a
  charge (charged twice, overcharged, charged after cancelling) to the merchant, report a charge the member
  doesn't know to their bank, cancel a subscription, request a missing statement, chase an order that never
  came, ask for a return, claim a warranty. Each has the steps if the email doesn't work.
- To is an address seen in the household's own mail from that merchant or bank (support/care/help first;
  no-reply, alerts and order-update senders never), else empty for the member to fill in. Nothing is guessed.
  From is the address the sender already writes to (the member's alias on a shared mailbox), shown as
  "Send it from ...".
- Where they appear: the tap that opens a refund ("Charged twice", "Overcharged", "Not mine", "Refund due",
  "Returning it", "Never came") and "Cancel" on a subscription card post a card with the draft; warranty
  cards carry the claim; overdue refund and reimbursement cards open their follow-up; accounts that had
  statements but none for 45 days while still in use get a "No statement since ..." card (obligations job).
  The agent has a `draft_email` tool (logged, undo dismisses the card).
- The phone's new `email` action opens the mail app (mailto: plus extras) with everything filled in; the
  member edits and presses send there. Gmail stays read-only; the server never sends mail. No migration.
  App 0.19.0.
- Splitwise writes after confirmation were already built in #59.

## System 1 stages A and B: graph, decisions, chips, order, look-alikes (built, synthetic data only)

Kairav, 2026-12-11, design doc "System 1 model driving the app UI" (points 1 to 7 decided). Migration 210.

- `assoc` edge table kept by a trigger on `txn_proposal` (same transaction as filing, re-filing takes the old
  edges out), backfilled from every filed payment. Embeddings only for payees never filed.
- Router: `decide` kind for System One models (`router/decide.go`), Workers AI request `{state, questions}` read
  leniently (the published examples differ on the envelope). Models `clef` (`@cf/cloudflare/clef`) and `jev`
  (`@cf/typesafe/jev`, the id is unconfirmed; a wrong id errors and steps to the rules). Task `s1_decide`,
  fixed order Clef then Jev. Workers AI is billed past the free neurons (Kairav), so there is no daily-share cap.
- `backend/system1`: state builder, decisions logged in `s1_decision` (with the member's outcome), card order in
  `s1_order`. Runs after phone syncs and in the `system1` /tick job; Home never waits on it.
- Live for chips, card order below the pinned safety band, and look-alike grouping (`payment_group` card, no app
  change: built from existing blocks and actions). Auto-fill (stage C) is off.
- Tests: graph and decay (`system1`), decision parsing and step-up (`router/decide_test.go`), chip count and
  dropped ids, grouping (`home/s1_test.go`), pinned order (`cards`), and the API flow from sync to one-tap filing.

## System 1 stages C, D, E (built, synthetic data only)

Kairav, 2026-12-13 ("build all what's left"). Migration 230.

- C: per-slot trust (`s1_trust`) from sure answers vs what was filed; trusted slots auto-fill as sure steps. Filing still needs a tap.
- D: agent tool `note_payee` writes undoable `note` edges; System 1 reads them.
- E: payment page orders plan/Splitwise/people editors by the payee's graph.
- Jev disabled (wrong Workers AI id). No app change.

## L1 medical claims and emergency information (built, synthetic data only)

Phase 4 package from the next-phases plan. Migrations 113–114, `backend/medical`, `agent/medical.go`, app 0.25.0.
Open to every member of the household with no gated access (Kairav, 2026-12-07).

- Claims found from sources: insurer and TPA SMS and mail are read in code by the one classify pass over
  raw_event (`classify.Classify` hands them to `medical.File`): registered or intimated, documents asked for, approved, settled, rejected, cashless pre-auth. One
  `medical_claim` per claim number (redacted numbers keep their last 4); each message once
  (`medical_claim_event`). Motor and travel claims and "claim your cashback" offers are skipped. Gmail triage keeps
  claim, cashless and pre-auth mail; the phone sends claim SMS up unparsed.
- Hospital bills: once a day, hospital, clinic or lab payments of ₹3,000+ filed under Expenses:Health:Medical in the
  last 45 days are asked about when the household shows health cover (a claim, a health policy deadline or
  emergency item, or a premium under Expenses:Health:Insurance). A later claim message whose amount is within 15%
  of the bill, or that names the hospital, takes that payment over.
- Money owed: a filed or approved reimbursement opens a `reimbursement` obligation from the insurer (approved amount
  with 5% room, else claimed with 60%; insurer words, claim number as reference, open-ended window), closed by the
  bank credit through the obligation matcher, which then marks the claim settled. Rejected, dropped or cashless
  cancels it. Nothing writes the ledger.
- Cards without a model: `medical_bill` (I'll claim it / Cashless, covered / Not claiming), `medical_to_file` after
  7 days, `medical_query`, `medical_rejected`, and `emergency_nominee` (one per holder at a time; words are the
  nominee). Words on claim cards go to the model with read tools `medical_claims` and `emergency_info`.
- Emergency list: every registry account, card, demat and loan, insurance and FD deadlines, and claim insurers,
  plus what members add (lockers, property, papers, contacts, notes). Nominee, where kept, whom to call. Last digits
  only, never balances. A found row a member hides stays hidden.
- Tests: reader fixtures (`medical/read_test.go`), bill to claim to approved to bank credit settled, rejection,
  emergency sync and edits under row-level security (`medical_test.go`), cards and replies (`agent/medical_test.go`),
  API (`api/medical_api_test.go`), Gmail triage and phone capture words.

## Emailed documents: invoices, broker reports, trades lists and other PDFs (built, synthetic data only)

Kairav 2026-12-15: "start developing parsers and ingestion for those as well / an invoice from amazon should be
read and context should be added to txn". Migration 390, `backend/docread`, `backend/ingest/email/docs.go`.

- Every PDF no importer reads (PR 101 set them aside as `ignored`) is named by rules on sender, subject and file
  name (from the prod backlog's senders and file names), then on first-page words, then by `pdf_classify` (cheap
  route, redacted first page). Migration 390 sends the set-aside ones and the broker "couldn't find the closing
  balance" failures back to pending, so the next ticks read them.
- Readers: dividend intimations in code (dividend tracker, no model); bills and deadlines in code (`found.Read`);
  broker funds statements by `brokermail.ParseFunds`, else `pdf_extract`; invoices, receipts, tickets, bills,
  policies, TDS certificates, exchange trade lists by `pdf_extract` with literal checks.
- Invoice context: matched to the payment of the part paid by bank, card or UPI; the payment's page shows what was
  bought, the seller and invoice number, and lists the invoice as a source. Proposal evidence kind `invoice`.
- Broker ledgers and NSE/BSE balance reports only check the funds account (`funds_mismatch`). Exchange trade lists
  are checked against contract-note trades after 3 days (`trades_unconfirmed`).
- Backfill processor: `pdf_read` items for old mail while a run is external.
- Unverified: broker, exchange and registrar layouts (no real files read; many are locked and the PDFs are in R2),
  so the model does the reading. Invoice numbers are masked by the redactor like any long number. Prod broker
  funds accounts are keyed by demat last 4 while ledgers print the UCC, so many ledgers may not find their account
  until the UCC is known. An invoice that comes only as a link in the mail (not a PDF attachment) is not
  fetched; that mail still adds context through order mail (`backend/orders`).
- Tests: `docread/docread_test.go` (rules, schemas compile, literal checks, dates, funds sign), `email/docs_test.go`
  (invoice to payment, late payment, model naming, dividend in code, broker ledger, trades without contract note,
  backfill processor). Fixtures: `testdata/documents/make_pdfs.py`.
