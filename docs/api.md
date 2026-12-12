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

`GET /proposals?status=pending`: proposals the member reported or is asked about, newest first:
`{"proposals": [{"id", "occurred_at", "amount_paise", "direction", "counterparty", "account", "suggested",
"nudge_id", "nudge_kind", "spent_by_member_id", "spent_for"}]}`.

`nudge_kind` says what this member is asked:

- `details`: what it was, and who it was for. Goes to whoever spent, which may not be the phone that
  got the SMS.
- `auto_posted`: posted already; offer **Change**.
- `who_made`: the account's manager is asked who made the payment, with one button per member from
  `GET /members` (`{"members": [{"id", "display_name", "role"}], "me": 3}`).

`GET /categories`: `{"expense": ["Expenses:Food:Groceries", ...], "income": [...]}`. A new household
starts with a standard set.

`POST /answers`:

```json
{"proposal_id": 31, "action": "confirm"}                                   // take the suggestion
{"proposal_id": 31, "action": "change", "category": "Expenses:Food:Dining", "note": "team lunch"}
{"proposal_id": 31, "action": "confirm", "spent_for": "family"}            // member | family | shared
{"proposal_id": 31, "action": "confirm", "spent_for": "member", "spent_for_member_id": 4}
{"proposal_id": 31, "action": "who", "spent_by_member_id": 3}              // answers who_made
{"proposal_id": 31, "action": "reject", "note": "failed payment"}          // not a real transaction
```

A category may be new; it must be a Beancount name under `Expenses:` (debits) or `Income:` (credits).
Answer `200 {"proposal_id": 31, "status": "confirmed", "entry_id": 88}`; `who` answers
`"status": "attributed"` and sends that member the details question. Answering twice is `409`. Any
member who was asked about a proposal may answer it.

`spent_for` defaults to the spender (or to the family for a family account); the spender confirming
without it accepts that. Unanswered questions move to the evening digest after 12 hours. After 3 days
the account's manager gets a reminder.

## Balances

`GET /settle/balances`: what the member owes and is owed. The admin also sees the family pool's
balances. Member id `0` is the family pool.

```json
{"balances": [{"debtor_member_id": 4, "creditor_member_id": 3, "amount_paise": 125000}],
 "allowances": [{"giver_member_id": 3, "receiver_member_id": 4, "amount_paise": 50000}],
 "unattributed": 2}
```

Balances come from who paid (the account's owner, or the pool for a family account), who spent, who
it was for, and the settlement policy for (account, member). Money moved between two household
accounts is paired automatically: it is neither spending nor income, and it settles balances.

A balance of ₹100 or more shows in `GET /inbox` for the debtor (the admin for the pool) as kind
`settle_up`, titled like "Pay Kairav ₹400 to settle up", with `payload` `{debtor_member_id,
creditor_member_id, amount_paise, creditor_name, vpa, upi_link}`. `upi_link` is empty when the
creditor has no UPI ID on an account they own. The amount follows the balance, and the item resolves
on its own once the balance is gone. An unanswered details question becomes a `details_overdue` item
for the account's managers after three days.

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

Contract notes, consolidated account statements (NSDL / CDSL depository CAS, CAMS / KFintech fund
CAS) and broker funds / ledger / running-account settlement statements that arrive by email are
imported the same way and fail into the same three kinds (the title names the document). `POST
.../import` with `account_id` picks the demat account for a contract note or for a depository CAS that
lists one account. An imported attachment's `detail.document` is `contract_note`, `depository_cas`,
`fund_cas` or `funds_statement` (with `as_of`, `statement_paise`, `books_paise`, `mismatch`). A funds
statement goes to the funds account with the client code it prints, else the recipient's only funds
account with the sending broker. Payout emails (no attachment needed) are read by the daily job.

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
- `POST /tax/broker-pnl` (optional; not the exit check) (multipart: `file` = the broker's realised / tax P&L report as csv, xlsx or
  xls, `account_id` = the demat account, `fy`): compares it, per instrument and sale date, with the
  sales worked out here for the account's legal owner. `200 {"groups": [{"instrument", "isin",
  "sold_on", "status" (match | explained | unexplained), "broker_qty", "our_qty", "sale_value",
  "cost", "profit" (each `{"broker_paise", "ours_paise", "diff_paise", "explanation", "explained"}`),
  "problem", "broker_rows", "disposal_ids"}], "matched", "explained", "unexplained", "items_opened",
  "items_resolved", "warnings"}`. A difference is explained only when it equals a known difference
  in method exactly (charges left out of cost or the profit, sale value after charges, STT, the 31 Jan
  2018 value), within a paisa per lot of charge splitting, or within 50 paise a row for a report in
  whole rupees. Each unexplained one opens a `broker_pnl_mismatch` inbox item; a later check that no
  longer shows it resolves the item.
- `POST /invest/prices` `{"isin", "as_of": "2026-03-01", "price_paise": "150000"}`: a unit price for
  planning. Fund NAVs also come from each CAS, and from AMFI's daily file each night (`AMFI_NAV_URL`
  overrides the URL; `off` turns the job off).

The daily job opens inbox items of kind `tax_harvest` (15 Feb, 1, 15 and 24 March, when there is
something to take or the plan is blocked) and `advance_tax` (the week before an instalment, when tax on
realised gains is owed or can't be worked out).

Problems needing a person open inbox items: `missing_acquisition` (a sale with no purchase on record,
or a CAS opening balance bought before any statement here), `holdings_mismatch` (a statement's closing
units, or a depository CAS's, differ from the replayed lots), `cas_unhandled` (a CAS line the importer does not understand),
`payout_unmatched` (a broker's payout email with no bank credit of that amount 3 days on; `payload`:
`payout_id`, `broker`, `amount_paise`, `paid_on`), `broker_txn_unmatched` (a credit from a broker
with no payout email, `reason: "no_payout_email"`, or a narration that could be either of two funds
accounts with one broker, `reason: "ambiguous"` with `funds_registry_ids`; `payload` also `entry_id`,
`amount_paise`, `date`), `mf_settlement_unmatched` (a CAS purchase, redemption or dividend payout with
no bank entry 3 days on; `payload`: `fund_settlement_id`, `kind`, `amount_paise`, `trade_date`) and
`funds_mismatch` (a broker funds statement's closing balance differs from the funds account's;
`payload`: `funds_statement_id`, `funds_registry_id`, `as_of`, `statement_paise`, `books_paise`,
`difference_paise`). Each resolves itself once matched. (`settlement_unmatched` is no longer opened.)

Each broker and client code has a funds account in the registry (kind `wallet`, purpose
`investment`, ledger `Assets:Broker:<broker>:<code>:Funds`): contract notes post their net to it, and
bank pay-ins and payouts are transfers with it, not spending.

## Contacts

Phones link only the contacts the member picks, and never send a phone number: `phone_sha256` is the
lowercase hex SHA-256 of the number (64 characters; anything else is `400`). Contacts are per member;
nobody else in the household sees them.

`POST /contacts`, 1 to 500 contacts:

```json
{"contacts": [{"name": "Priya Shah", "phone_sha256": "3f1c...e9", "vpas": ["priya.s@okhdfc"], "splitwise_user_id": 200}]}
```

Keyed by `phone_sha256`: sending a contact again renames it, sets the Splitwise user if given and adds
UPI IDs (nothing is removed). UPI IDs sent here are confirmed. One the server learned from a payment
(below) keeps its `learned_from` and becomes confirmed when the phone sends it. Answer
`200 {"contacts": [...]}` with the contacts as stored, in the order sent.

`GET /contacts`: the member's contacts by name, confirmed UPI IDs first:

```json
{"contacts": [{"id": 4, "name": "Priya Shah", "phone_sha256": "3f1c...e9", "splitwise_user_id": 200,
  "vpas": [{"vpa": "priya.s@okhdfc", "learned_from": "manual", "confirmed": true},
           {"vpa": "9800000001@ybl", "learned_from": "sms", "confirmed": false}]}]}
```

`learned_from` is `manual` (sent by the phone), `sms` or `notification` (learned from a confirmed UPI
debit to someone with the same name as exactly one of the member's contacts; unconfirmed until the
member sends it back), or `splitwise`. The app shows unconfirmed IDs for the member to accept before
paying to them.

Pay and settle links are built on the phone as
`upi://pay?pa=<vpa>&pn=<name>&am=<rupees.paise>&cu=INR&tn=<note>` (values percent-encoded, spaces as
`%20`; no `am` when the payer should type the amount). The backend's `upi.Link` builds the same string
for links it sends.

## Splitwise linking

Each member links their own Splitwise through the deployment's Composio project (Composio-managed
OAuth; set up in docs/deploy.md). The backend never sees a Splitwise password or token. All three
routes act on the calling member's own link; `503` when the deployment has no
`COMPOSIO_API_KEY` / `COMPOSIO_SPLITWISE_AUTH_CONFIG_ID`.

`POST /splitwise/link` (no body) starts a link and answers `201`:

```json
{"status": "pending", "provider": "composio", "linking": true,
 "url": "https://connect.composio.dev/link/lk_..."}
```

Open `url` in the browser (`Intent.ACTION_VIEW`); the member signs in to Splitwise as themselves and
allows access on Composio's consent page. Starting again drops an unfinished link. If the member is
already linked, the old link keeps syncing until the new one is allowed.

`GET /splitwise/link` checks with Composio and answers the state; it is also what finishes a link the
member has just allowed (call it when the app comes back to the foreground):

```json
{"status": "active", "provider": "composio", "linking": false, "splitwise_user_id": 100,
 "splitwise_user": "Kairav", "linked_at": "2026-12-04T10:00:00Z", "last_synced_at": "2026-12-04T10:15:00Z"}
```

`status`: `none` (never started), `pending` (started, never linked), `active`, `expired` (the grant
stopped working: link again; `reason` says why) or `revoked` (unlinked). `linking` is true while a
link waits in the browser. `reason` also carries why the last attempt failed (Composio refused, or
the member signed in as a different Splitwise user than the one already synced, which is refused).

`DELETE /splitwise/link` unlinks: the connected account is deleted at Composio and sync stops;
everything already synced stays. Answers the new state (`revoked`); `404` when there is no link.

`GET /splitwise/linked` (unsigned) is the page Composio sends the browser to after consent when
`PUBLIC_URL` is set: it says "Splitwise is linked, you can close this page" and finishes the link for
the `connected_account_id` in its query, if Composio passes one.

When a linked account stops working, sync stops and the member gets one inbox item of kind
`splitwise_relink` ("Splitwise stopped syncing: link your Splitwise again", `payload` `{reason}`); it
resolves when they link again.

## Splitwise matching (inbox)

Splitwise items the member paid, and settle-ups they paid or received, are matched to the bank or card
entry that moved the money. One no entry explains three days after its date shows in `GET /inbox` as
kind `splitwise_unmatched`, titled like "₹3,400 Dinner on Splitwise has no matching payment", with
`payload` `{splitwise_link_id, splitwise_expense_id, amount_paise, date, description, payment,
candidates: [{entry_id, date, amount_paise, narration, score}]}` (up to five near misses). It resolves
on its own when a match is found later; dismissing it is how the member says it is explained.

## Obligations (P4)

Money the household expects to move later: refunds, card bills, subscriptions and autopay,
reimbursements, return windows (settlements stay with settle-ups). Each has an expected amount, a due
window, a counterparty and a `matcher` saying which ledger entry settles it.

`GET /obligations?status=&kind=`: the member's obligations (their own and any assigned to nobody), due
date first. `status` defaults to open and escalated; `closed`, `cancelled`, `open`, `escalated` or
`all` filter. Answer `200 {"obligations": [{id, member_id, kind, title, expected_paise, due_from,
due_by, counterparty, matcher, status, escalation, opened_by, created_at, closed_at, matches:
[{entry_id, score, matched_by, created_at}]}]}`.

`POST /obligations`: the member opens one by hand, for themselves.

```json
{"kind": "refund", "counterparty": "Acme Stores", "expected_paise": 50000, "due_from": "2026-11-02",
 "due_by": "2026-11-09", "registry_id": 12, "reference": "ABC1234567", "context_id": null, "client_ref": "r1"}
```

`kind` is `refund`, `reimbursement` or `return_window` (which needs `due_by`); `title` or
`counterparty` is required; `registry_id` (an account the member can see) and `context_id` are
optional; `client_ref` makes a retried request return the same obligation. `201 {"id", "new": true}`,
or `200` with `new: false` for a retry.

`POST /obligations/{id}/close` `{"entry_id": 345}`: settles it by hand with a ledger entry the member
can see (`matched_by: user`). A subscription records the charge and rolls to its next period instead of
closing. `404` for an obligation or entry the member can't see (or, for one assigned to nobody, a
member who isn't the admin), `409` when the obligation is no longer open or the entry already settles
another obligation.

`POST /obligations/{id}/cancel`: the money is no longer expected. Same checks; `409` when not open.

The `matcher` JSON (all fields optional): `direction` (`credit`: money arrived; `debit`: it left),
`registry_id` (only entries on that account; else any account the obligation's member owns, manages or
uses), `counterparty_words`, `merchant_key` and `reference` (text evidence: when any is given the entry
must share some), `amount_tolerance_pct` (a different amount within this percentage still matches when
the text agrees; subscriptions use 25 and report the price change), `open_ended` (any date after the
window opens counts: refunds and reimbursements arrive late), `window_days` (slack around the window,
default 3), `recurrence` (`monthly` | `yearly`), `mode: "sum"` (card bills: payments add up) and
`minimum_paise` (a card bill's minimum due). Without text evidence a `registry_id` and the amount are
needed; a bare amount never settles anything.

What opens them on its own:

- a captured SMS or notification saying a payment failed or was declined after money left the account
  (refund due in 7 days), or that a refund was initiated (7 working days); a second message about the
  same refund updates it rather than opening another;
- an e-mandate, UPI AutoPay or standing-instruction message (subscription; next charge on the date it
  gives, else a period later), and three or more similar debits to one merchant a month (or a year)
  apart (subscription);
- an imported card statement that states its due date or total due (card bill, for the card's manager).

Escalations arrive in `GET /inbox`:

| kind | when | payload |
| --- | --- | --- |
| `card_bill_due` | 5 days and 1 day before the due date, overdue, and when a payment covers only the minimum | `{obligation_id, stage: 5d\|1d\|overdue\|minimum_only, due_by, total_due_paise, minimum_due_paise, paid_paise, ...}` |
| `subscription_alert` | a charge not seen 5 days after its date, or charged at a price more than 2% off | `{obligation_id, alert: missed\|price_change, expected_on \| old_paise, new_paise, ...}` |
| `refund_overdue` | the day after the due date | `{obligation_id, counterparty, expected_paise, due_by, reference, follow_up: {subject, body, steps}}` |
| `reimbursement_followup` | weekly once due (a week after opening when no due date) | `{obligation_id, counterparty, expected_paise, due_by, follow_up}` |

`follow_up` is a drafted email (not sent) and what to do if it gets no answer: the merchant, then a
bank dispute or chargeback, then for UPI the in-app complaint, the bank's grievance officer and the RBI
Ombudsman.

## Contexts and bookings (P4)

A context is any budgeted context: a trip, an event (a wedding, a party), a club activity, a project or
renovation, or anything else (`kind`: `trip`, `event`, `club`, `project` or `other`). It has a date range,
places (trips; none for a context at home), members, an optional linked Splitwise group, vendor or payee
`match_terms`, linked categories, a budget and a reimbursable flag. Dates are `YYYY-MM-DD`. Any member of the
household may read contexts; only a context's members (or the household admin) may change one
(`403` otherwise; another household's context is `404`).

`GET /contexts?status=proposed|active|closed|rejected` (status optional): `{"contexts": [Context]}`, newest
first. `GET /contexts/{id}` returns one, with the entries tagged to it:

```json
{"id": 4, "kind": "trip", "name": "Trip to Goa", "starts_on": "2026-12-12", "ends_on": "2026-12-17",
 "status": "active", "budget_paise": 2000000, "reimbursable": false, "reimbursed_by": null,
 "proposed_from": "booking", "splitwise_group_id": null, "created_by_member_id": null,
 "member_ids": [3], "places": ["Goa"], "match_terms": [], "category_account_ids": [], "learned_terms": [],
 "spent_paise": 1400000, "pct_spent": 70, "days_left": 3, "summary": "70% spent, 3 days left",
 "entries": [{"entry_id": 88, "date": "2026-12-13", "narration": "POS SEA SHACK GOA IN", "amount_paise": 230000, "set_by": "agent"}]}
```

`spent_paise` and `entries` count only entries the caller may see (a member never sees another's private
account through a shared context). `learned_terms` are the payee words (four letters or more, payment noise
left out) and merchant keys (`name:…`, `vpa:…`) of the captured payments members tagged to it by hand;
tagging uses them like `match_terms`. Without a budget `pct_spent` is null and the summary reads
`"₹14,000 spent, 3 days left"`; `days_left` is null without an end date.

- `POST /contexts` `{"name", "kind"? (default `other`), "starts_on"?, "ends_on"?, "budget_paise"?, "reimbursable"?,
  "reimbursed_by"?, "splitwise_group_id"?, "member_ids"? (default: the caller), "places"? (city names),
  "match_terms"?, "category_account_ids"?}`: made by a member, so it is `active` at once and its window is
  tagged. Answer `201` with the context.
  - `match_terms`: vendor or payee words ("tiles", "contractor", a caterer's name), at most 20, each 2 to 40
    characters; spaces are squashed and repeats (ignoring case) dropped.
  - `category_account_ids`: categories (`Expenses:…` or `Income:…` accounts of the household, not a registered
    bank, card or wallet account), at most 20; e.g. `Expenses:Home:Repairs` for a renovation.
  - Anything else is `400`.
- `PATCH /contexts/{id}` with any of `name`, `kind`, `starts_on`, `ends_on` (`""` clears), `budget_paise` (`0`
  removes the budget), `member_ids`, `places`, `match_terms`, `category_account_ids` (`[]` clears either),
  `reimbursable`, `reimbursed_by`. Answer `200` with the context.
- `POST /contexts/{id}/confirm` (a proposal becomes active and is tagged at once), `/reject` (a proposal is turned
  down and never proposed again), `/close` (an active context ends; a reimbursable one opens a reimbursement
  obligation for everything tagged to it). Answer `200 {"context": ..., "reimbursement_obligation_id": null}`;
  the wrong state is `409`.
- `POST /contexts/{id}/tag` `{"entry_ids": [88, 91]}`: these entries belong to the context. The tag is the
  member's (`set_by: "user"`), replaces any agent tag and is never changed by the agent.
- `DELETE /contexts/{id}/tag` `{"entry_ids": [91]}`: not part of it. The tag goes and the agent never tags the
  entry to this context again. Entries the caller can't see are `404`.

Proposals. The agent proposes a context (status `proposed`) from booking emails (kind `trip`; overlapping
bookings form one trip; the home city, where the first journey starts, is not a place of it), from a Splitwise
group whose first item is recent (kind `other`, named "Splitwise group N": Splitwise sync keeps no group names),
from spending in a city other than the member's home city (the most frequent city of their debits over 60
days) on two or more consecutive days (kind `trip`), and from dictation ("in Goa till Sunday": a trip;
"wedding budget 5 lakh": an event with that budget). A Splitwise group or booking over the dates of a context
already proposed or active joins it.
Each member of a proposal gets an inbox item of kind `context_proposed` (`payload`: `context_id`, `name`, `kind`,
`starts_on`, `ends_on`, `places`, `proposed_from`), resolved by confirm or reject.

Tagging. Every 15 minutes (and on confirm), debits of the context's members' accounts dated inside its window
(an open-ended context: up to 30 days from its start) are decided by these rules, in order:

1. the Splitwise item they paid is in the context's group: tagged;
2. the narration or payee names one of the `match_terms` or `learned_terms` (whole words, any case), or the
   payee's merchant key is a learned one: tagged;
3. their category (the capture's latest, else the entry's expense account) is one of
   `category_account_ids`: asked about;
4. only when the context has places: the phone was at one of them: tagged; somewhere else: left alone; the
   narration or payee names one of them: tagged. Without places, location says nothing;
5. otherwise: asked about when the context has places (a spend away is likely part of the trip); left alone
   without places (at home, the date alone says nothing, so a three-month renovation doesn't ask about every
   grocery bill).

Asking is one inbox item of kind `context_question` per context and member ("Were these 3 payments part of
Kitchen renovation?"), listing up to 10 entries (`payload`: `context_id`, `context_name`, `entries: [{entry_id,
date, amount_paise, narration}]`), answered with the tag endpoints above; it resolves when every entry in it is
answered. An entry is asked about once. A member's own tag and a "not part of this" are never changed.

Budget. When the spending a member can see on an active context crosses 80% and then 100% of its budget, they
get an inbox item of kind `context_budget` (once per threshold; the 100% item resolves the 80% one), titled like
"Trip to Goa: 85% spent, 3 days left (budget ₹20,000)".

Capture. A capture event may carry `"context_id"`: the active context the phone had on. It is kept only if it is
an active context of the member's household, and the entry is tagged to it (as the member's) when it is posted.

`GET /bookings`: the caller's bookings read from email, newest trip first:

```json
{"bookings": [{"id": 2, "kind": "flight", "provider": "Skyline Air", "pnr": "K7QX2M", "starts_on": "2026-12-12",
  "ends_on": "2026-12-17", "origin": "Pune", "destination": "Goa", "amount_paise": 984000,
  "cancellation_terms": "₹3,000 per passenger up to 2 hours before departure.", "status": "cancelled",
  "refund_paise": 684000, "context_id": 4, "obligation_id": 9, "read_by": "template"}]}
```

A cancellation email marks its booking `cancelled` and opens a refund obligation for the member (expected: the
refund stated, else the booking amount; due: the date stated, else within the days stated, else 7 days after
the email).

## Dictation (P4)

`POST /dictation`: what the member said, as JSON `{"client_id": "d-17", "transcript": "auto ke 120
cash", "recorded_at": "2026-12-03T09:40:00+05:30"}` or as a multipart form with an `audio` file (plus
optional `client_id`, `transcript`, `recorded_at`). Audio is stored and transcribed through the model
router (task `dictation_transcribe`); without a router or audio store, send the phone's own
transcript. Resending a `client_id` answers as before. Answer `200` with the confirm card:

```json
{"id": 41, "status": "done", "transcript": "auto ke 120 cash", "parsed_by": "parser",
 "parsed": {"intent": "expense", "amount_paise": 12000, "amount_text": "120", "paid_with": "cash",
            "what": "auto", "category": "Expenses:Transport", "confidence": 0.9},
 "outcome": "proposal", "result": {"proposal_id": 908}}
```

The transcript is read by a deterministic English/Hinglish parser first; only when it can't read it is
the router task `dictation_intent` asked (it copies amount and date words, code turns them into paise
and dates). `status` is `done`, `needs_confirm`, `not_understood`, `rejected` or `failed`. `outcome`:

| outcome | what happened |
| --- | --- |
| `proposal` | an expense became a transaction proposal (`capture.Propose`, channel `dictation`): cash draws down the member's open float, else their wallet; a named account (`"hdfc card"`, `"4417"`) is used when it resolves |
| `linked_capture` | no source was said and an SMS/notification proposal for the same amount already exists (24 h before to 2 h after): the dictation adds its category, note and `spent_for` to it |
| `float` | "gave Mom 5000 for the house": a float for that member is opened or topped up (`result.float`) |
| `obligation` | "remind me if Zepto hasn't refunded 450 by 10th": a refund obligation (`oblig.Open`) |
| `reminder` | any other "remind me ...": a `dictation_reminder` inbox item for the speaker, due on the date said |
| `answer` | a question ("how much did I spend on food this month?"), answered from what the member may see: `result.answer` (the sentence), `result.total_paise`, `result.count` |
| `context_proposed` | "going to Goa from 20 to 24 Dec": a proposed trip context; "wedding budget 5 lakh", "start a project for the kitchen renovation, budget 2 lakh", "Diwali party budget 30k": a proposed event / project / other context with that budget, no places (confirmed on the Contexts screen) |
| `needs_confirm` | the reading isn't sure (`parsed.unsure` says why) or came from a model: nothing was written yet |
| `not_understood` | nothing could be read |

A split ("dinner 2400 split with Rahul and Priya") is proposed like an expense with `spent_for: shared`
and the names kept in the result; posting it to Splitwise is not built yet.

`GET /dictation/{id}`: the card again (the speaker only; anyone else gets `404`).

`POST /dictation/{id}/confirm` `{"reject": false, "edits": {...parsed fields...}}`: acts on a
`needs_confirm` card with the member's edits (they replace the reading, so send the whole reading back; `parsed_by` becomes `member`),
or `{"reject": true}` drops it. `404` for someone else's card, `409` when already decided.

## Cash floats (P4)

Cash handed to a member for household spending lives in its own account
`Assets:Cash:Float:<holder>` (a cash registry account the holder owns, the giver a viewer). The
holder's dictated cash spends draw it down.

`POST /floats` `{"holder_member_id": 2, "amount_paise": 500000, "account_id": null}`: the caller gives
cash. `account_id` is where it came from (an account they own, manage or use; default their own
wallet `Assets:Cash:<name>`). Tops up the holder's open float (`200`) or opens one (`201`). Answer the
float:

```json
{"id": 3, "giver_member_id": 1, "holder_member_id": 2, "account_id": 77, "amount_paise": 500000,
 "balance_paise": 420000, "drawn_paise": 80000, "pending_paise": 12000, "left_paise": 408000,
 "low": false, "opened_on": "2026-12-01", "status": "open", "givers": [1]}
```

`GET /floats`: floats the caller holds or funded, open first. Nobody else sees them.

`POST /floats/{id}/close` `{"action": "return" | "write_off", "note": "..."}`: the holder or a giver
closes it. `return` posts what's left back to the giver's wallet; `write_off` (note required) books it
to expenses. Overspend is booked from the holder's wallet. `400` while dictated spends are still
pending, `404` for anyone else.

The tick raises `float_low` for the holder when what's left falls below 10% of the amount given (or
below zero), and resolves it on a top-up or close.

## Household bills (P4)

`POST /bills`:

```json
{"kind": "electricity", "name": "Electricity", "payer_member_id": 1, "expected_paise": 200000,
 "cadence": "monthly", "due_day": 10, "match_words": ["bescom"], "next_due_on": "2026-12-10"}
```

`kind` is `electricity`, `gas`, `broadband`, `maintenance`, `rent`, `school_fees` or `other`;
`cadence` `monthly` (default), `bimonthly`, `quarterly` or `yearly`; the payer defaults to the caller;
`next_due_on` defaults to the next date with `due_day`. `201` with the bill (plus `last_paid_paise`,
`last_paid_on`, `active`, `created_by_member_id`).

`GET /bills`: every bill of the household (everyone sees them). `PUT /bills/{id}` changes the given
fields; `DELETE /bills/{id}` switches it off (history kept). Only the creator, the payer or the admin
may change one (`403` otherwise, `404` for an unknown id, `400` for bad values).

The tick, per bill cycle, for the payer: `bill_due` 3 days before; a payment from 20 days before
the due date on (a debit on one of the payer's accounts whose text names the bill or one of its
`match_words`, nearest the expected amount, never on amount alone, and never a guess between two
look-alikes) marks it paid and moves the bill to its next date; unpaid after the due date raises
`bill_missed` (given up 15 days later, the cycle left missed); a payment more than 20% above the last
one (else the expected amount) raises `bill_jump`.

## Family deadlines (P4)

`POST /deadlines`:

```json
{"kind": "vehicle_insurance", "title": "Car insurance", "responsible_member_id": 1,
 "due_on": "2027-01-15", "recurrence": "yearly", "amount_paise": 1850000, "notes": "policy with ..."}
```

`kind` is `insurance_renewal`, `insurance_premium`, `fd_maturity`, `sip`, `property_tax`,
`vehicle_insurance`, `puc` or `other`; `recurrence` `none` (default), `monthly`, `quarterly`,
`half_yearly` or `yearly`; the responsible member defaults to the caller. `201` with the deadline
(plus `status` `active` | `done` | `cancelled` and `created_by_member_id`).

`GET /deadlines`: the household's deadlines, active first, soonest first. `PUT /deadlines/{id}`
changes the given fields; `DELETE /deadlines/{id}` cancels it. Same rule as bills: creator,
responsible member or admin.

The tick sends the responsible member one `deadline_due` item 30, 7 and 1 days before (a later one
resolves the earlier; one created 5 days out gets the 7-day one only). Once the date passes, its
items resolve and a recurring deadline rolls to its next date (day clamped to short months); a
one-off becomes `done`.

## Backfill: read past history

Any member picks a date in the app ("Read past history" in the menu) and every source of the
household is read back to it. Re-running is safe: everything dedupes on its source id.

| Source | What happens | Limit |
| --- | --- | --- |
| Gmail (every active mailbox) | Lists mail from the date up to what the mailbox has already read (`covered_from`), a page per `/tick`, through the usual two-pass triage. Only money mail is fetched and stored; stored mail is never fetched again. The mailbox's job keeps running each tick while there is a backlog. | Undecided senders cost one `email_triage` model call per 25 messages |
| Splitwise (every linked member) | The first sync already reads the whole history. The cursor moves back to the date and the next poll re-checks every expense changed since; one already seen is skipped. | None |
| Phones (SMS) | Each phone sees the run (`GET /backfill`, from the page or its 6-hourly heartbeat), reads its SMS inbox back to the date through the same filter, parser and redactor as live SMS (needs `READ_SMS`), queues bank messages for `POST /events` with the same `client_id` a live capture would have, and reports. Old payments go to the pending list without a notification. | Only what is still in the phone's SMS inbox |
| Notifications | Can't be read back: Android keeps no history of them. | |

`POST /backfill` `{"since": "2026-04-01"}` starts a run (at most ten years back) and answers like `GET /backfill`:

```json
{"run": {"id": 3, "since": "2026-04-01", "requested_by": 2, "created_at": "...", "processing": "external"},
 "mailboxes": [{"id": 1, "address": "k@gmail.com", "state": "reading", "listed": 900, "queued": 120, "covered_from": null}],
 "splitwise": [{"member_id": 2, "member": "Kairav", "state": "done"}],
 "phones": [{"device_id": 5, "label": "Pixel", "member": "Kairav", "state": "done", "scanned": 4200, "captured": 310, "oldest": "2024-02-01T..."}],
 "done": true}
```

States: mailbox `reading | done | waiting | expired`; Splitwise `waiting | done | expired | pending`;
phone `waiting | reading | done`. `done` covers mail and Splitwise; phones report on their own.

`POST /backfill/{id}/device` `{"scanned", "captured", "oldest"?, "note"?, "done"}` is the phone's report.

A run's `processing` is `external` by default (`"processing": "model"` in `POST /backfill` keeps the
old behaviour): what the rules can't read from before the run started (unread SMS and alerts, mail
the triage rules can't decide, System 1 decisions for old payments) waits for the backfill processor,
a Claude session signed in as an admin device, instead of using the models' daily allowance.
`GET /external/status`, `GET /external/items`, `POST /external/answers`, `POST /external/release`,
`POST /external/hold` (admin only); see [backfill-processor.md](backfill-processor.md).

## Agent

All phone-signed. Amounts in answers are text the tools produced (`₹1,240`); the agent never invents one.

`POST /ask` `{question, conversation_id?, deep?}` → `{conversation_id, answer, entry_ids, follow_ups, model}`.
The agent answers from what the member may see, with tools over transactions, budgets, obligations and
notes. Send the returned `conversation_id` to ask a follow-up. `deep: true` is "think harder" (Sonnet).
Without a configured model it answers dictation's fixed questions (`{answer, entry_ids: []}`); an empty
question is 400.

`POST /agent/cards/{id}/reply` `{option}` or `{text}`: the member's answer to an `agent_question` or
`agent_insight` card (their own card only; 404 otherwise). → `{answer, entry_ids, done?, question?}`:
`done` means the card closed; `question` means it stays open with that follow-up question.

`GET /agent/actions?limit=` → `{actions: [{id, at, tool, summary, undone, undoable}]}`: what the agent did
for the member (cards posted, payments put into a budget, notes kept), newest first.

`POST /agent/actions/{id}/undo` → the action with `undone: true`. Dismisses the card, takes the payments
back out of the budget (restoring any earlier tag) or forgets the note. Undoing twice is a no-op.

Agent cards on `GET /home`: kind `agent_question` (tag "Question") with one `call` action per option
(`POST /agent/cards/{id}/reply` `{"option": ...}`) and "Not now"; kind `agent_insight` (tag "Noticed")
with "Got it".
