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
- Statement import (CSV): `generic` bank and `generic_card` profiles; opening balance from the first
  running balance (or a given closing balance); one assertion per statement day; idempotent across
  overlapping statements; descriptions redacted. Lines post against `Expenses:Uncategorized` /
  `Income:Uncategorized` until P2 categorises them.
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
- PDF and XLS statements; bank-specific profiles (pending which banks and cards are in use).
- Realised capital gains cross-check in the books check (no lots or disposals exist before P5).
- Member-to-member balances in `GET /balances` (attribution lands in P3).

### Exit check evidence

Pending: deploy, link Splitwise, import one month of real statements, then record here the
statement closing balances against ledger balances and the Splitwise friend balances against the ledger.
