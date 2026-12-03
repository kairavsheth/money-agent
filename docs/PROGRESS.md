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
- Reading statements straight from email: built in P2 (see below). Scanned PDFs with no text layer go to docling, which runs OCR; untested on real ones.
- Formula cells in legacy .xls files are not read (the reader skips them; bank exports carry values,
  not formulas).
- Realised capital gains cross-check in the books check (no lots or disposals exist before P5).
- Member-to-member balances in `GET /balances` (attribution lands in P3).

### Exit check evidence

Pending: deploy, link Splitwise, import one month of real statements, then record here the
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

### Not yet

- The Android app (its own thread; integrated through its PR).
- Cross-phone routing of nudges (P3: the account manager is asked "who made this?").
- A capture and its statement line can fall on different dates; a running-balance assertion on the
  earlier date then reports a gap until the next day's balance. Rare (card posting lag); watch for it.

## P2 Learning (in progress)

Exit check: at least 60% auto-posted with under 2% edited.

### Email intake (built)

- Cloudflare Email Worker (`email-worker/`, plain JavaScript, no dependencies, `node --test`) posts each
  raw message to `POST /ingest/email`, signed with HMAC-SHA256 over timestamp, envelope and body hash
  (`EMAIL_INGEST_SECRET`, 5-minute window). Unknown recipient: 422, and the Worker rejects the mail. Any
  other failure: the Worker parks it in R2 `mail/pending/`, and the `email_intake` /tick job drains it.
- Migration 020: `email_route` (recipient address to member), `email_message` (pointer to the raw mail in
  R2), `email_attachment` (each possible statement and its state), three inbox kinds, RLS so members see
  only their own mail.
- Every email is one `raw_event` with source `email`, keyed on its Message-ID (else its bytes), holding
  the redacted subject and text (HTML bodies flattened to text). Alerts stop there for the parsers.
- Statement attachments go through `ingest.ReadStatement`. The password hint is the email's sentences
  about the password, and passwords are built from every household member's sealed details, the
  recipient's first. The account is found by the statement's last four digits among accounts the
  recipient can see, else from the email text, narrowed by sender domain via `sender_ids`. Imports run
  as the recipient under RLS, so the existing idempotency holds (the same PDF in two emails imports once).
- Docling never runs inside the Worker's request: a PDF that needs it waits for /tick.

### Not yet / unverified

- No real Cloudflare account yet: the Worker is tested with stand-ins only. Deploy steps are in
  `email-worker/README.md` and `docs/deploy.md`.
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

## P3 People and pay (in progress)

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
  (case, word order and honorifics ignored) and no contact of theirs has the ID yet. Not yet called
  from the answers flow.
- `upi.Link` builds `upi://pay?pa=&pn=&am=&cu=INR&tn=` with percent-encoding (spaces as `%20`),
  two-decimal amounts, no amount for the type-it-yourself fallback, notes cut to 50 characters, and
  `""` for anything that isn't a UPI ID.

### Not yet

- A screen or endpoint to confirm or reject a suggested Splitwise match by hand (`method =
  'confirmed'`); the borderline LLM step from the spec.
- Learning UPI IDs from Splitwise friends (`learned_from = 'splitwise'`).
- Matching for non-INR Splitwise items (still an `unsupported_currency` inbox item).
