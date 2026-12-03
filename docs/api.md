# Phone ↔ backend API (P1 contract)

All bodies are JSON, amounts are integer paise, times are RFC 3339. Base URL is the Cloud Run service.

## Device auth

Register once with an invite code, then sign every request.

`POST /devices/register` (unsigned)

```json
{"invite_code": "ABCD-EFGH", "public_key": "<base64>", "key_alg": "p256", "label": "Pixel 8", "fcm_token": null}
```

- `key_alg` `p256`: an Android Keystore EC key (secp256r1). `public_key` is the 65-byte uncompressed
  point (`0x04 || X || Y`), base64. Signatures are `SHA256withECDSA`, ASN.1 DER.
- `key_alg` `ed25519` (default): raw 32-byte key, used by tests and the CLI.
- Answer `201 {"device_id": 7, "member_id": 2, "household_id": 1}`.

Every other request carries:

| Header | Value |
| --- | --- |
| `X-Device-Id` | the `device_id` |
| `X-Timestamp` | Unix seconds; must be within 5 minutes of the server clock |
| `X-Signature` | base64 signature over the signing string |

Signing string (UTF-8, `\n` separators, no trailing newline):

```
METHOD
PATH?QUERY        (exactly as sent, e.g. /events or /proposals?status=pending)
UNIX-SECONDS
hex(sha256(body)) (lowercase; the hash of an empty body for GET)
```

Errors: `401 {"error":"unauthorized"}`, `400 {"error":"..."}`, `403`, `404`, `409`.

## Capture

`POST /events`: up to 200 events per batch. Resending the same `client_id` from the same device is safe.

```json
{"events": [{
  "client_id": "sms-1733200000123-42",
  "source": "sms",                       // sms | notification
  "sender": "VM-HDFCBK",                 // SMS header, or the app package for a notification
  "text_redacted": "Rs.450.00 debited from a/c XX2210 on 02-12-26 to VPA zepto@ybl ...",
  "received_at": "2026-12-02T13:05:11+05:30",
  "place_id": null,
  "parsed": {                            // null when no template matched: the backend keeps it for the LLM fallback
    "amount_paise": 45000,
    "direction": "debit",                // debit | credit
    "account_last4": "2210",
    "account_kind": "bank",              // bank | card | upi | wallet (optional)
    "reference": "403011111111",         // UTR / RRN / approval code, unredacted (optional)
    "counterparty": "Zepto",             // optional
    "vpa": "zepto@ybl",                  // optional
    "occurred_at": "2026-12-02T13:05:00+05:30",  // optional, defaults to received_at
    "template": "17"                     // id of the served template that matched (see GET /templates)
  }
}]}
```

Redaction on the phone (the server redacts again): numbers of 8+ digits become `XX` + last 4, masked
numbers keep their last 4, OTPs become `[OTP]`, balances become `[BALANCE]`. `parsed` is read from the
unredacted text, so `reference` survives.

Answer `200 {"results": [...]}`, one per event, in order:

```json
{"client_id": "sms-...", "status": "new", "proposal_id": 31, "nudge_id": 12, "suggested": "Expenses:Food:Groceries"}
```

`status`: `new` (nudge the member), `duplicate` (same payment already seen, maybe on another phone: no
nudge; `proposal_id` is the original), `unparsed`, `rejected` (`message` says why).

`auto_posted: true`: the confidence gate posted it to `suggested` without asking (a merchant the member
has confirmed enough times, under the cap). The phone shows a silent notification with **Change**,
which answers the proposal with `change`.

An `unparsed` event is read on the server within about 15 minutes, by its templates and then by an
LLM; the member is nudged then (`GET /proposals`, FCM later). LLM reads always ask; they never
auto-post.

## Templates

`GET /templates`: `{"templates": [{"id": 17, "sender_pattern": "^[A-Z]{2}-HDFCBK(?:-[A-Z])?$",
"doc_kind": "upi", "spec": {"pattern": "...", "direction": "debit", "account_kind": "bank"}}]}`.

`sender_pattern` is matched against the upper-cased sender, `spec.pattern` against the whole
redacted text (anchored, surrounding whitespace allowed). Named groups: `amount` (rupees, `1,23,456.70`),
`last4`, `ref`, `vpa`, `counterparty`. The syntax (`(?<name>...)`, `\s`, classes) is the same in Go and
Kotlin. Report the template's id as `parsed.template`; confirmations and rejections of its proposals
promote (5 confirmed, no failures) or retire (2 failures) it. Templates are drafted by the server from
LLM reads; phones only read them. Refresh daily.

## Nudges and answers

`GET /proposals?status=pending`: the member's open proposals, newest first:
`{"proposals": [{"id", "occurred_at", "amount_paise", "direction", "counterparty", "account", "suggested", "nudge_id"}]}`.

`GET /categories`: `{"expense": ["Expenses:Food:Groceries", ...], "income": [...]}`.

`POST /answers`:

```json
{"proposal_id": 31, "action": "confirm"}                                   // take the suggestion
{"proposal_id": 31, "action": "change", "category": "Expenses:Food:Dining", "note": "team lunch"}
{"proposal_id": 31, "action": "reject", "note": "failed payment"}          // not a real transaction
```

A category may be new; it must be a Beancount name under `Expenses:` (debits) or `Income:` (credits).
Answer `200 {"proposal_id": 31, "status": "confirmed", "entry_id": 88}`. Answering twice is `409`.

## Device housekeeping

- `POST /heartbeat` `{"app_version": "0.1.0", "sms_permission": true, "listener_enabled": true}` every 6
  hours. No heartbeat for 12 hours opens an inbox item for the member.
- `POST /devices/fcm` `{"fcm_token": "..."}` when Firebase issues or rotates a token.

## Emailed statements

Statements that arrive by email are imported on their own. When one can't be, `GET /inbox` holds an
item of kind `statement_locked` (no password worked; `payload.password_hint` is the email's hint),
`statement_unmatched` (which account? `payload.candidates` lists `{registry_id, kind, institution,
last4}`) or `statement_unreadable`. Every payload has `attachment_id`, `file_name`, `from`, `subject`
and `reason`.

`POST /email/attachments/{attachment_id}/import` `{"account_id": 12, "password": "..."}` (both
optional) retries it. Answer `200 {"id", "file_name", "status", "import": {...}, "reason"}` where
`status` is `imported`, `locked`, `unmatched` or `unreadable`. Choosing an account whose number differs
from the statement's is `400` and changes nothing. Only the member the email was sent to may answer;
anyone else gets `404`.

## Investments and capital gains (P5)

All signed like any other request. Imports are multipart forms with `file`, and optionally `password`
and `password_hint` (the email's description of the PDF password; passwords are then built from the
household's stored details, the investor's first).

- `POST /invest/contract-notes` with `account_id` (a demat account's registry id). PDF, Zerodha XML,
  xlsx/xls, CSV or docling Markdown. The caller must manage the account (legal owner, admin or
  manager), else `404`. Answer `201 {"account", "already_imported", "notes", "notes_new",
  "duplicate_contract_nos", "trades_new", "warnings"}`. A note whose figures don't add up, whose client
  code or PAN is someone else's, or a file that isn't a contract note is `400`; reconciliation problems
  come back as `{"error", "issues": [...]}` and nothing is imported.
- `POST /invest/cas`: the caller's own mutual-fund CAS (CAMS / KFintech). The PAN printed on it must be
  the caller's stored PAN. Answer `201 {"import_id", "already_imported", "folios", "schemes",
  "rows_total", "rows_new", "trades_new", "unhandled", "period_from", "period_to", "warnings"}`.
- `GET /invest/holdings`: the caller's holdings per pool (demat account or folio) at FIFO cost,
  `200 [{"pool_id", "pool", "instrument_id", "isin", "symbol", "name", "qty", "cost_paise"}]`.
  `qty` is a decimal string.
- `POST /tax/capital-gains?fy=2025-26`: computes the caller's capital gains for the year from approved
  rules and stores the run. Answer `201 {"id", "ran_at", "result"}`; `result.complete` is false (and no
  tax figure is given) while any sale is blocked, with each reason under `result.blocked`: an
  instrument whose facts are only a guess, no approved rule, or a missing 2018 fair market value.

Planning (computed for the caller, today in IST):

- `GET /tax/harvest`: `200 {"fy", "complete", "blocked", "exemption_limit_paise", "exemption_used_paise",
  "exemption_left_paise", "tax_so_far_paise", "gains": [...], "losses": [...], "skipped"}`. Each gain
  candidate is the most units of one holding (pool and instrument) that can be sold FIFO today without
  raising the year's tax; each loss candidate is selling a whole holding at a loss, with
  `extra_tax_paise` negative. Candidates are worked out one at a time: the exemption left is shared.
  Holdings without a price from the last 10 days are listed under `skipped`.
- `GET /tax/advance-tax`: `200 {"fy", "instalments": [{"due", "cumulative_pct"}], "next",
  "capital_gains", "trace"}`. No instalment amount is given (it depends on total income). `409` when no
  advance-tax schedule is approved.
- `POST /tax/filing-pack?fy=2025-26` (`&format=csv` for the capital-gains schedule as CSV): the
  year-end pack, stored as a tax run. `201 {"tax_run_id", "owner", "complete", "capital_gains",
  "schedule", "speculative", "dividends" (by advance-tax period), "dividend_total_paise", "tds_paise",
  "stt_paise", "open_issues", "warnings"}`.
- `POST /invest/prices` `{"isin", "as_of": "2026-03-01", "price_paise": "150000"}`: a unit price for
  planning. Fund NAVs also come from each CAS, and from AMFI's daily file only when `AMFI_NAV_URL` is
  set (off by default until Kairav approves the new network destination).

The daily job opens inbox items of kind `tax_harvest` (15 Feb, 1, 15 and 24 March, when there is
something to take or the plan is blocked) and `advance_tax` (the week before an instalment, when tax on
realised gains is owed or can't be worked out).

Problems needing a person open inbox items: `missing_acquisition` (a sale with no purchase on record,
or a CAS opening balance bought before any statement here), `holdings_mismatch` (a statement's closing
units differ from the replayed lots), `cas_unhandled` (a CAS line the importer does not understand).
