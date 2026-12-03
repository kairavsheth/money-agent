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

## Splitwise matching (inbox)

Splitwise items the member paid, and settle-ups they paid or received, are matched to the bank or card
entry that moved the money. One no entry explains three days after its date shows in `GET /inbox` as
kind `splitwise_unmatched`, titled like "₹3,400 Dinner on Splitwise has no matching payment", with
`payload` `{splitwise_link_id, splitwise_expense_id, amount_paise, date, description, payment,
candidates: [{entry_id, date, amount_paise, narration, score}]}` (up to five near misses). It resolves
on its own when a match is found later; dismissing it is how the member says it is explained.
