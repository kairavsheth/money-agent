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
    "template": "hdfc.upi.debit.v1"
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
