# Backfill processor: a Claude session does a backfill's model work

Kairav, 2026-12-12. Reading a backfill through Workers AI used the whole free daily allowance (10k
neurons, gone by about 00:16 UTC) and starved System 1 and dictation. So a backfill's leftover model
work is done by a Claude session instead, and the app skips its own model queue for those items.

## What changes

A backfill run has `processing`: `external` (the default for new runs) or `model` (as before).
`POST /backfill` takes an optional `"processing"`; the app sends none, so its runs are external.

While the household's newest run is external and not released, four kinds of old work are set
aside as `external_item` rows (migration 220) instead of going to a model (five kinds now):

| Kind | What | Old means | The processor sees | Its answer |
| --- | --- | --- | --- | --- |
| `sms_parse` | An SMS, notification or bank alert email that neither the phone's txnTracker engine, the seed templates nor the active templates could read (notices like "SIP processed" are still set aside in code first) | received before the run started | sender and the redacted text (what the model would see) | the `sms_parse` schema object; or `{"give_up": true}` |
| `email_triage` | A mail the triage rules (sender rules, registry senders, labels, subject words) can't decide | Gmail received it before the run started | redacted sender and subject, date, mailbox | `{"keep": bool, "kind": "alert"\|"other"}` |
| `s1_decide` | System 1's decision for a pending payment | the payment happened before the run started | the same state and typed questions a System One model gets | `{"decision": {question: {option id: p}}}` |
| `pdf_tables` | An emailed statement or contract note PDF that docling would read (text layer didn't parse or add up) | the mail was sent before the run started | document type, sender, subject, file name, and the PDF's `pdftotext -layout` text with account and card numbers masked to the last 4 (balances kept: Kairav 2026-12-15) | `{"markdown": "..."}` (the document as Markdown pipe tables, numbers as printed); or `{"give_up": true}` to hand it to docling |
| `pdf_read` | Any other emailed PDF (invoice, receipt, ticket, bill, policy, TDS certificate, broker ledger, exchange trades list or balance report, ...) the rules or code readers can't finish (migration 390) | the mail was sent before the run started | sender, subject, file name, the kind the rules gave (or none) and the redacted text (numbers masked; balances kept only for funds statements) | `{"kind": "invoice", "reading": {...}}` with the reading in the `pdf_extract` schema for that kind's group (instructions come with the items); `{"kind": "corporate"}` for a kind with nothing to read; or `{"give_up": true}` |

Live messages (received after the run started) keep using the models, so System 1 and dictation keep
their allowance.

Every answer goes through the same checks and filing path a model answer takes:

- `sms_parse`: the router's schema, literal checks (every amount, digit, reference and name must be
  printed in the text) and the 0.8 confidence floor; the amount becomes paise in code; the parser's
  own amount check; then `capture.Propose` (dedupe across phones and statements, sources, the gate,
  never auto-posted: confidence is capped at 0.9) and a template is drafted from the reading, so later
  messages of the same wording need no model at all. "Not a transaction" closes it like a model's.
- `email_triage`: a skip leaves nothing behind (as a model's skip). A keep puts the message back at
  the front of its mailbox queue and asks the mailbox job to run; the next sync fetches and stores it
  through `email.Intake` (the reason is logged as "backfill processor").
- `s1_decide`: checked against the questions (only listed ids, every question answered). System 1's
  next run (after a phone sync or the next /tick) logs it in `s1_decision` with model
  `backfill-processor`, and Home's chips and look-alike groups use it as usual. If the payment's
  questions change before it is used (a new filing at the same payee), it is asked again. A payment
  filed meanwhile drops its item.

- `pdf_tables`: the Markdown must hold a table. The next /tick reads the attachment with it through
  the same parsers and checks as docling's output (statement balance checks, contract-note parser,
  account matching); a reading that doesn't parse or add up ends unreadable with a card, as docling's
  would. A released or given-up item goes to docling.
- `pdf_read`: the kind must be one of the listed kinds, and the reading must pass the same schema and
  literal checks as a model's (every amount, date and name printed in the text). The next /tick files it
  exactly as a model reading: an invoice is linked to its payment, a broker ledger checked against the
  funds account, a trades list checked against contract notes. A released or given-up item goes to the
  `pdf_classify`/`pdf_extract` models.

A rejected answer leaves the item pending with the reason in `error`; answer it again.

## Endpoints (admin only, signed like a phone)

- `GET /external/status`: the latest run, whether it is open (`open_run` with its cutoff), counts by
  kind and state.
- `GET /external/items?kind=&limit=` (limit up to 500): pending items, oldest first, with `tasks`:
  the instructions, answer format and (for SMS) the schema the models get.
- `POST /external/answers` `{"answers": [{"id": 12, "answer": {...}}]}` (up to 200): per item
  `filed`, `answered` (waits for a sync or System 1), `skipped` (given back) or `rejected` with the
  reason. Each answer is its own savepoint.
- `POST /external/release`: hands everything still pending back to the models and closes the run's
  external processing (old items from then on go to the models too). Use it if the backfill should
  not wait for a Claude session any more.
- `POST /external/hold`: puts the newest run back on the processor (for a run started with
  `processing: model`, or released by mistake).

## The client

`cmd/backfillworker` signs requests with its own device key, so it needs no database access or
secrets. It is a device of the admin's member, labelled "Claude backfill".

```
go run ./cmd/backfillworker pair -url https://money.nitinsheth.com -code <invite code>
go run ./cmd/backfillworker get /external/status
go run ./cmd/backfillworker get "/external/items?kind=sms_parse&limit=100" > batch.json
go run ./cmd/backfillworker post /external/answers answers.json
```

The key file defaults to `~/.config/money-agent/backfill-worker.json` (`-key` or
`$BACKFILL_WORKER_KEY` to change it). Cloud sessions lose their disk, so keep it in the project's
files (`/mnt/project-files/backfill-worker/`) to reuse it across sessions, or pair again with a new
code. When the backfill is done, revoke the device: `moneyctl revoke-device -device <id>`.

## Runbook

What Kairav does:

1. Wipe and start over, add the devices, link the mailboxes and Splitwise as usual.
2. Make an invite code for his own member (another device for the admin), on the laptop with the prod
   env loaded: `moneyctl invite -household <id> -member <your member id>`. The code is good for
   `household.InviteTTL`. Or ask a Claude thread to run it through Remote Control.
3. Start the backfill from the app (Read past history), as before. The run is external by default.
4. Tell the backfill thread the invite code and that the backfill has started.

What the Claude session does:

1. `pair` with the code (once), then `get /external/status` to check the run is open.
2. Wait until the phones report done and the mailboxes have listed their look back (the status in
   the app, or `GET /backfill`); items keep arriving until then, so it can work in rounds.
3. For each kind, in this order: `email_triage` (keeps bring more mail, whose alerts become
   `sms_parse` items), then `sms_parse` (readings become payments), then `s1_decide`:
   - pull a batch (100 to 200),
   - read each item exactly as the model would, following `tasks.<kind>.instructions`; for SMS copy
     values exactly as printed and use null for anything not printed; never compute a value,
   - post the answers, and re-answer any `rejected` ones using the reason.
4. Repeat until `GET /external/status` shows nothing pending for a round, after the sources are done.
   The mailbox job and System 1 use the answers on their next run (every /tick, 15 minutes).
5. Report counts (filed, not transactions, kept mail, decisions), then revoke the device.

If the processor can't finish, `POST /external/release` hands the rest to the models.

## Limits

- Only the model work is moved: rules, templates, txnTracker on the phone, embeddings of new payees
  (`embed_text`, once per payee, small) and the card order still run in the app.
- Booking, bill and payout mail parsed with `email_extract` (Claude Haiku/Sonnet on the Claude API,
  not Workers AI) is not moved.
- Answers are checked like a model's, but nothing checks the processor's judgement beyond that: a
  member still confirms every payment it read, as for a model's reading.
