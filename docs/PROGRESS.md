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
- Nightly books check: deterministic Beancount export for the household and for each member's own view
  (through RLS), `bean-check` via `backend/books/beancheck.py`, every account balance compared with
  Postgres; differences open a "books don't add up" item. Files go to R2 by date.
- Nightly encrypted `pg_dump` (AES-256-GCM) to R2.

### Not yet / deferred

- CAS import: moved to P5 by the owner on 2026-12-03, where lots and capital gains are built.
- Reading statements straight from email (P1's Gmail ingestion will call the same import with the
  email's hint). Scanned PDFs with no text layer go to docling, which runs OCR; untested on real ones.
- Formula cells in legacy .xls files are not read (the reader skips them; bank exports carry values,
  not formulas).
- Realised capital gains cross-check in the books check (no lots or disposals exist before P5).
- Member-to-member balances in `GET /balances` (attribution lands in P3).

### Exit check evidence

Pending: deploy, link Splitwise, import one month of real statements, then record here the
statement closing balances against ledger balances and the Splitwise friend balances against the ledger.

## P2 Learning (in progress)

Exit check: at least 60% auto-posted with under 2% edited.

### Built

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

### Not yet / deferred

- Live smoke test of both providers once keys exist: Workers AI's `response_format` json_schema on
  Qwen3 and gpt-oss, and Claude structured outputs, are tested only against canned responses.
- Tool-use (multi-turn) calls for the agent loop; `Run` is single-shot structured output.
- Jev: no provider client yet; add it to `models.yaml` as a candidate when one exists.
