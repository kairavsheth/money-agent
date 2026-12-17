# AGENTS.md: Money agent

A money agent for one household (several members, each with their own phone), made of two parts:

- **Android app** (`android/`): reads bank SMS and app notifications, nudges the owner for context the moment a transaction lands, takes dictation, and opens UPI apps with payments prefilled.
- **Backend** (`backend/`): keeps a double-entry ledger, syncs email and Splitwise, tracks budgets, obligations, people and investments, works out spend analytics, keeps the data a CA needs, and runs the agent.

## Guiding principle

Kairav's goal (2026-12-14, full text in docs/spec.md, Goal): a holistic financial secretary for the household. It cuts the effort of tracking expenses, budgets and accounts; remembers all money activity that has happened and all that is pending; takes input on its own with minimal interaction; reports simply and alerts. It automates the account maths and outputs everything a CA needs (tax calculations are set aside for now). It tracks and calculates investments, family loans and running settlements, and splits with friends. Analytics come to the member: sudden jumps in a category are flagged for review, drops get kudos, and spends (avoidable) are kept apart from obligations (unavoidable).

Check every change against it:

- Does it remove a step for the member, or add one? Prefer finding facts in SMS, mail, statements and Splitwise over asking. Ask only through cards, with one sure chip, a few likely ones, or words.
- Does it remember something the household would otherwise have to keep in their heads?
- Does it come to the member as a card, instead of waiting on a screen they must open?

Sources of truth, in order:

1. The product spec: `docs/spec.md`. It covers what to build and why.
2. `schema.sql`: data shapes.
3. This file: how to build it.

If they disagree, stop and ask the owner.

## Invariants (never break these)

1. **Money is integer paise** (`BIGINT` in SQL, `Long` in Kotlin). Never use a float near money. Rates use `Decimal`/`NUMERIC`.
2. **The LLM never produces a number that lands in the ledger or a tax figure.** It parses, classifies, proposes and explains. Arithmetic is code.
3. **Append-only history.** Never edit or delete `raw_event`, `journal_entry`, `posting` or approved `rule_version` rows. Fix mistakes with reversing entries or superseding rules.
4. **Two write lanes for the agent.**
   - *Context lane*: it may write context tags, obligations, reminders and person notes directly. These are logged and can be undone.
   - *Money lane*: it may only propose (`txn_proposal`, Splitwise drafts). Money moves through the confidence gate or the owner's confirmation.
5. **No autonomous payments.** The app only builds a `upi://pay` link and hands it to the owner's UPI app. It never handles a PIN, and it never calls a payment API.
6. **Idempotent ingest.** Re-running anything must not duplicate it. Dedupe on `raw_event(source, source_ref)` and `txn_proposal.dedupe_key`, built from UTR or reference, amount and time.
7. **Redact on the phone.** Raw SMS and notification text stays on the device, encrypted. The backend and any LLM only see redacted text: account and card numbers reduced to the last 4 digits, and no OTPs or balances. Unit tests cover the redactor. One exception (Kairav 2026-12-15): a statement or contract note read for import (the backfill processor's `pdf_tables` items) keeps its balances, numbers still masked (`ingest.RedactNumbers`), because the balance checks need them. The same holds for a broker funds statement read as an emailed document (`pdf_read`, `pdf_extract`): its closing balance is only checked, never posted.
8. **Tax rules are data.** Read rules with `rule_at(key, date)`. Each `rule_def.lookup` says which date to pass:
   - `transaction_date`: the sale or transaction date (rates, holding periods).
   - `tax_year`: the first day of the financial year (exemptions, slabs, deductions, cess).
   - A missing approved rule is an error, never a default.
9. **Every tax figure carries a trace**: the `rule_version` id, the source reference and the working.
10. **No secrets, real statements or real SMS in the repo.** Fixtures are synthetic but realistically shaped.
11. **Household scoping.**
    - Every row belongs to a household.
    - Every read is filtered by what the requesting member may see: accounts they own, manage or use, accounts shared with them, and transactions where they paid, spent or benefited.
    - This is enforced with Postgres row-level security keyed on a session variable for the member, not only in app code. The admin gets no implicit access to other members' private accounts.
12. **Three facts per transaction.** Every ledger entry from an account gets a `txn_attribution`: `paid_from_account`, `spent_by_member`, `spent_for` (a member, `family`, or `shared`). Balances between members are derived from these facts plus `settlement_policy`. Never post them by hand.
13. **Transfers between household accounts are not income or spending.** Pair the debit and the credit and post one transfer entry. A household transfer that can't be paired stays a proposal until it is. Card bill payments are transfers too.
14. **Read a payment's current lines with `entry_lines(entry_id)`**, never the head entry's own postings: edits and reversals are separate entries grouped by raw event (`ledger.Reverse` keeps the original's date and raw event).
15. **Spends and obligations stay apart.** Analytics, jump alerts and kudos look at voluntary spends only (`backend/spending`); obligations are never a target to reduce.
16. **Tax calculations are behind `TAX_FEATURES`** (`backend/features`, off). With it off, no tax cards, jobs, routes or agent tool; the inputs a CA needs (holdings, sales, SIPs, dividends, TDS, AIS, the data pack) are still collected and shown.

## Stack

| Part | Choice |
| --- | --- |
| Android | Kotlin, Jetpack Compose, Room + SQLCipher, WorkManager, Hilt, minSdk 29, target current. Sideloaded, never published to Play |
| Backend | Go (version pinned in `go.mod`), standard `net/http`, `pgx` for Postgres, one container on Google Cloud Run (asia-southeast1, Singapore, next to Neon; https://money.nitinsheth.com), scales to zero, deployed by GitHub Actions. No long-running worker: periodic work runs through `POST /tick`. The nightly books check runs `bean-check` (Python Beancount) as a subprocess in the same container |
| Database | Neon Postgres (free plan) is the only database. Enable `btree_gist` (and `pgvector` when semantic search lands) in P0 and confirm both are available |
| Files | Cloudflare R2: raw emails, statement PDFs, dictation audio. Postgres stores pointers only |
| Telemetry | PostHog (`backend/telemetry`, optional `POSTHOG_API_KEY`): `$exception` for 5xx, 4xx on known routes (warning), panics, Error logs and failed jobs; `job_run`; LLM analytics: `$ai_generation` per model call grouped into `$ai_trace` per request or job, tools as `$ai_span` (prompts and answers only with `POSTHOG_AI_CONTENT`). Queued events are flushed before each request returns. Phones get the key from `GET /telemetry` and send screens, card events (kind and time to act), crashes. Events and ids only: never amounts, payees, SMS, mail or typed words; error text is scrubbed. No session replay. `model_call` stays the record of AI spend |
| Scheduling | One Cloud Scheduler job calls `/tick` every 15 minutes (OIDC-authenticated) |
| Backups | Nightly encrypted `pg_dump` to R2 from `/tick`. The owner's home machine pulls a copy. The home machine does no other work |
| Email intake | Gmail API, read-only scope, through the owner's External Google OAuth client (published, unverified; owner's choice on 2026-12-05). Anyone in the household links any number of mailboxes (personal, shared, alias-per-member); `/tick` triages each new message on sender and subject and fetches only money mail. Forwarding and the Cloudflare Email Worker were removed |
| Push | FCM from server to phone |
| Models | Chosen per call by `backend/router` from `models.yaml` and `tasks.yaml` (see Model routing). Providers: Workers AI (free plan: Gemma 4 26B-A4B, gpt-oss-120b, Qwen3-embedding-0.6b, Whisper large-v3-turbo, Clef 2 and Clef for System 1), Amazon Bedrock (Claude Haiku 5.5 and Sonnet 5.5, GPT-6 Luna and Sol, gpt-oss-120b, Nemotron Nano 3 30B, Qwen3-Next 80B-A3B) and Vercel AI Gateway (free-credit models only: Gemma, gpt-oss, gpt-5-nano; prompt training always disallowed). The direct Claude API provider is commented out: Claude runs through Bedrock only. Jev and Qwen3-30B are removed. A backfill's model work for old items is done by a Claude session through `cmd/backfillworker`; no local LLMs |

## Layout

```
android/
  capture/      SmsReceiver, NotificationListener, sender templates, redactor, dedupe
  nudge/        heads-up notifications, action buttons, RemoteInput, digest batching
  dictation/    recorder, upload, on-device SpeechRecognizer fallback
  people/       contacts, UPI IDs, upi:// link builder, settle-up flow
  context/      last-known location, place clusters, active-context cache
  sync/         device auth, event queue, FCM handler
  ui/           Home cards, History, Ask; menu: Spending, Coming up, Budgets and goals, People, Accounts and cards, Investments, Family info, Settings
backend/
  ingest/       device events, email, Splitwise sync, statement and CAS importers, contract-note CLI bridge
  parsers/      templates, LLM fallback, template promotion
  gate/         confidence gate, merchant memory, autonomy ladder
  ledger/       postings, reversals, balance assertions, reports
  matching/     scorer shared by Splitwise, settlements, refunds and obligations
  contexts/     contexts, bookings, trip detection
  obligations/  open/close/escalate, reminder scheduling
  agent/        event + daily loop, tools, digest, chat
  invest/       lots, corporate actions, disposals, broker reconciliation
  tax/          pure functions: (inputs, rule snapshot) -> (result, trace)
  rules/        rule store tooling, golden tests, drafting pipeline
  notify/       FCM sender
  household/    members, invites, account registry, settlement policies, row-level security helpers
  attribution/  spender inference (payment-app notification, phone location, patterns), nudge routing, member balances
  router/       model registry + task profiles, selection, validation, step-up, shadow evaluation, budgets, call log
  books/        nightly Beancount export (one per member's visibility + household), bean-check, cross-check against Postgres
  tick/         /tick dispatcher: Splitwise poll, reminders, obligation escalation, daily agent pass (21:00 IST), nightly books check, nightly backup
tally-export/   P6 only, runs on the home machine: account mapping review, Tally XML voucher generation, trial-balance check
schema.sql      baseline (P0); later changes are migrations/NNN_*.sql
docs/PROGRESS.md  phase log with exit-check evidence
```

## API between phone and backend

All requests are HTTPS to the Cloud Run service. Every phone request is signed with the device key, and Scheduler requests use Google OIDC. Google's sign-in redirect (`/gmail/callback`) carries a single-use state instead. Reject anything else. All bodies are JSON with amounts in paise.

| Endpoint | Purpose |
| --- | --- |
| `POST /household/invite` | Admin creates a one-time invite code for a new member |
| `POST /devices/register` | Enrol a phone with an invite or device code; binds it to one member |
| `GET/POST /accounts` | Account registry: owner, managers, users, purpose, spend default, visibility, settlement policies |
| `POST /attribution` | Answer "who made this?" or "what was it for?" for an entry |
| `GET  /balances`, `GET /settle/balances`, `POST /settle/transfers/{id}`, `POST /settle/transfers/{id}/reply` | Balances between members and with the family pool; suggested settle-ups. Each balance carries its `lines` (the payments that add up to it, signed; the app's People page shows them on tap). Money moved between two members' accounts counts only once someone answers what it was (Kairav 2026-12-15, more answers 2026-12-16, migration 410, `settle.Purposes`): `loan` or `paying_back` (the receiver owes the sender), `pocket_money`, `gift` or `support` (no debt, shown as support), `family` (money to run the house: the pool owes the sender, the receiver owes the pool), `own_money` or `other` with the member's words (counts nowhere), or `not_transfer` (undoes the pair; both payments are asked about again, `not_transfer` table, migration 350). The old `owed`/`support` still work. Until then it is in `unanswered` and a `transfer_counts` card asks both sides: the three likeliest answers as chips (this pair's earlier answers first, paying back when the sender owes the receiver), "Something else" opening People with every answer, and a reply in words (`settle.ParsePurpose`). Money leaving a credit card is never auto-paired as a transfer (the matcher used to pair card purchases with unrelated credits); old such pairs are undone on the next pairing run |
| `POST /events` | Batch of redacted capture events, each with `client_id`, `source` (sms/notification), `sender`, `text_redacted`, `parsed` (nullable), `received_at`, `place_id` |
| `POST /answers` | Owner's response to a nudge: `{nudge_id, action, category?, context_id?, split?, note?}` |
| `POST /dictation` | Audio upload; returns the parsed intent and a confirm card |
| `POST /confirm` | Confirm or reject a proposal or card |
| `GET  /inbox`, `/timeline`, `/people`, `/contexts`, `/reminders` | Screens |
| `GET  /home` | The phone's one screen: glance figures (month spent, active budget, net with people) and the cards that need the member, each with the one-tap actions the phone runs (`call`, `change`, `pay`, `copy`, `share`, `link_splitwise`, `link_gmail`, `snooze`, `edit_account`, `open`, `calendar`). Every card is drawn from `blocks` (`backend/home/blocks.go`), in order, by one renderer on the phone: display blocks (text, bullets, amounts, share_bar, progress, compare, countdown, facts, rows, sparkline, people) carry raw paise and ISO dates, and a type the app doesn't know draws as "This needs a newer app" with Update. Every card takes words: to its own `reply`, else to Ask. A payment card's first block is `payment`, whose `txn` holds amount, payee, account, the category (filled in when known), and `ask`: likely whole answers ranked from the payee's filed history (one chip when one answer is usual, else at most 3, never padded; each names everything it files), then one question at a time for whatever is left, skipping anything history is sure of (`backend/home/chips.go`). `POST /proposals/{id}/reply` with `fills` answers with the next question (`next`), and asks "Which Rohan?" when a name fits several contacts (names and nicknames, imported from the phone) |
| `GET  /timeline` | History and search, one page at a time (`?q=`, `?context_id=`, `?kind=` spend/income/transfer/split, `?cursor=` the last page's `next_cursor`, `?limit=`). One row per transaction with a stable `key` (its head entry), the clean payee `name`, and the shares worked out on the server: `paid_by_me_paise`, `my_share_paise`, `others_share_paise`, `payer`, `share_status` (final/expected/none), `relation` (settle_up, loan, for_member, by_member, paid_for_you, refund, card_bill) and `person`. `days` is what the member spent each day (their share, over the whole day). Filters run in SQL (`backend/home/timeline.go`) |
| `GET /txn/{entry_id}/page`, `GET /proposals/{id}/page` | A transaction as one page of blocks (`home.TxnPage`): who carries what (`share_bar`), then editor blocks naming the phone's native parts (payment, category, plan, splitwise, people, comments, facts, sources) in the order this payment needs them: an open question or a split still missing on Splitwise first |
| `POST /cards/events` | What the member did with each card (shown, tap, chip, dismiss, snooze, hide, not_useful, reply; time to act), queued on the phone and sent with its sync (`backend/cards`, migration 190). A snooze or hide holds on the server: home leaves the card out on every phone. "Not useful" mutes a low-stakes card (never a safety or deadline card, which can only be snoozed to a day). Home's ranker (`backend/cards/rank.go`) orders cards by fixed rules (urgency from a due date or an unsure payment, money on a log scale, freshness, the kind's class); low-stakes kinds fade when shown for days with nothing done or called not useful, and a kind is muted after three "Not useful"; after 10 events of a kind (the member's, else the household's) its act rate reorders by at most 0.1. Each card carries `why` and `fixed` for its ⋮ menu. Below the pinned safety band, System 1's stored scores alone set the order (rules only as fallback); see System 1 below. Model cost per month, task and member: view `model_cost` (migrations 200, 210) |
| `POST /proposals/group/file\|split\|reply` | Look-alike payments as one card (`payment_group`, `home/s1.go`): open payments at one payee that System 1 says are alike and that share the same top answer (Go checks every one). "Yes, all …" files them all (`{ids, fills}`), "One at a time" splits the card back into single cards, `reply?ids=` reads words once and files every one |
| `POST /inbox/{id}/dismiss` | "Got it" on a card |
| `GET  /txn/{entry_id}/sources`, `GET /proposals/{id}/sources` | Where a transaction came from: every SMS, notification, email, statement line, Splitwise expense and location fix that made, confirmed or enriched it, and which fact each gave. History rows and cards carry `sources` (kinds) and `place` for small icons |
| `GET/POST /txn/{entry_id}/comments`, `GET/POST /proposals/{id}/comments`, `DELETE /comments/{id}` | Comments on a transaction by anyone who can see it (a card's comments stay with it once filed; only the author deletes). History rows carry `comments` (a count) |
| `POST /proposals/{id}/ask`, `GET /proposals/{id}/asks` | "Ask Dad": hand one payment (never a period) to another member, who gets it as a card to file, change or explain; the asker gets a `shared_answer` card back. A payment is also shared with a member when its order, invoice or bill email lands in their mailbox (`backend/orders`, matched across members' mailboxes) or its alert reaches their phone too. Shares are `nudge` rows (`asked`/`context`); a nudged member may read the proposal under row-level security (migration 119) |
| `GET /txn/{entry_id}`, `POST /txn/{entry_id}/category` | A posted transaction's detail sheet: its budgets, and for a Splitwise share someone else paid, its category (moved out of Expenses:Splitwise; kept when Splitwise sends a new version). Splitwise shares count in category spending and budgets, never in tax |
| `GET /txn/{entry_id}/splitwise`, `POST /txn/{entry_id}/splitwise/add\|match\|not-split`, `POST /splitwise/items/{id}/match` | A split payment and its Splitwise expense (migration 160, `splitwise/expect.go`). Marking a split makes a `splitwise_expect` row; the matcher pairs it with the Splitwise expense, and a match whose people or shares differ opens `splitwise_split_differs`. With none after 3 days a `splitwise_expected` card offers "Add to Splitwise" (a draft with people and shares, created through Composio's `SPLITWISE_CREATE_EXPENSE` only on the member's tap), "It's …" (unmatched Splitwise items near it) and "Not splitting". The detail sheet has the same. A `splitwise_unmatched` card offers its likely payments; a settle-up matched to an unanswered payment card files it as money to or from the person (never income). History folds a matched Splitwise item into its bank payment's row (`splitwise_paise`) |
| `GET /sources/health` | Sources screen: for each member, whether their phones (last heartbeat, app version, SMS and notification access from the heartbeat, migration 270), SMS, notifications (last message, count in 7 days, messages not read yet), mailboxes (Google sign-in, last read, the sync job's last error, older mail still being read) and Splitwise (link, last read, last error) are working, with a `fix` the phone runs (sign in again, link, open permissions). Household mailboxes apart; `backlog` is messages the classifier pass hasn't read. Counts and labels only, never message text |
| (no endpoint) classifier pass | `backend/classify` reads each new SMS, notification and email once (cursor `raw_event_scan`, migration 270) at the start of the obligations job and hands card statements and points to `cardstmt.Keep`, bills and deadlines to `found.Keep`, and 'other' mail to `orders.Keep`. Capture asks the same `classify.Classify` whether an unparsed SMS is a notice. Refund, failed-payment, mandate and trial/price notices stay at ingest (`oblig.FromMessage`/`FromNotice`): they need the phone's parsed fields and should reach the member at once |
| `POST /locations` | The phone's coarse fixes (with permission), clustered into household places; raw fixes kept 30 days |
| `GET /proposals/{id}/card`, `POST /proposals/{id}/reply`, `POST /proposals/{id}/say` | A payment as an editable card (also after it was filed); a reply in the member's own words (typed or spoken) that is read and filed; `say` only reads it back |
| `PATCH/DELETE /accounts/{id}`, `POST /accounts/{id}/restore`, `POST /accounts/{id}/reply` | Rename an account, fix its kind, bank or digits, hand it to another member, set who uses it, confirm one registered from a message; DELETE is "not ours" (new payments ignored, history and unanswered payments kept, hidden); restore is its Undo; reply takes "Dad's" or a name, and answers "not ours" with a question (words never archive) |
| `GET /found`, `POST /found/{id}/accept`, `POST /found/{id}/ignore`, `POST /found/{id}/reply` | Bills and deadlines found in the household's mail, SMS and payments (`backend/found`, H1): a `bill_found` / `deadline_found` card asks who pays or takes care of it (one tap per member, "Not ours", or words). A notice for a bill or deadline already tracked updates its amount and due date and raises `bill_jump` before the bill is paid. `bill_due` / `deadline_due` cards and the Plans lists carry "Add to calendar" (`calendar` action: the phone's calendar app, no Google scope) |
| `GET/POST /allowances`, `PATCH /allowances/{id}`, `GET/POST /money-requests`, `POST /money-requests/{id}/approve\|decline\|paid\|cancel\|reply` | Pocket money (weekly or monthly, optional spending budget) and money requests ("₹2,000 for books"), `backend/allow`, migrations 090–091. The approver's card is "Approve & pay" (a `pay` action with `method`/`path`: the phone approves, then opens the UPI app); each period's pocket money becomes an approved request with a pay card for the payer. The payer's debit naming the requester, or the requester's credit of the same amount, closes it; "paid in cash" by hand. Agent tools `pocket_money` (read) and `request_money` (undoable) |
| `GET /people/ledger`, `POST /people/loans`, `/people/forgive`, `/people/later`, `POST/DELETE /people/gifts`, `GET /people/gifts/matches`, `POST /people/confirm/{id}`, `/people/found/{id}/loan`, `/people/cards/{id}/reply` | Loans and gifts with people outside the household (`backend/people`, migration 161). Found from payments: a payment to or from a person offers "Lent to Ravi", "Ravi paid back", "Gift to Ravi" on its card (one sure chip only when a loan open with them fits the amount or the payment's text says loan or gift words); filing to `Assets:Loans:<member>:<person>` / `Liabilities:Loans:<member>:<person>` or a gift category records it. Money out and the same back is asked about (`loan_found`). Gentle reminders (`loan_reminder` with a message to share, `loan_owed` with Pay), cash and earlier loans the member states, "let it go" to Expenses:Gifts. A gift added by hand says how it was paid (Kairav 2026-12-14, migration 162): cash is booked from or into the member's cash wallet against Expenses|Income:Gifts (shows in History; deleting reverses it); UPI or bank links the payment the member picks from `matches` (filed as the gift, so it counts once), or is noted until that payment is filed as a gift and takes the note over; a thing is a note. Splitwise balances are shown beside, never copied. Agent tools `people_ledger`, `record_gift` (cash: a `gift_confirm` card; otherwise an undoable note), `note_loan` (a `loan_confirm` card) |
| `POST /ask` | Chat with the agent: answers from the member's records with tools, follow-ups by `conversation_id`, `deep` for "think harder". The model names only a `view` (total, by_category, list, none) for the rows it cites; `blocks` under the answer are worked out in code from those rows read as the member (`home.AskBlocks`) |
| (no endpoint) emailed documents | Every emailed PDF that no statement, CAS, contract-note, funds or AIS importer reads (`backend/docread`, `email/docs.go`, migration 390). It is named by sender, subject and file-name rules, then first-page words, then the cheap `pdf_classify` model on the redacted first page. Code readers come first: dividend intimations (`invtrack.Read`, the dividend tracker), bills and deadlines (`found.Read`), broker funds statements (`brokermail.ParseFunds`). Otherwise `pdf_extract` (Haiku, then GPT-6 Luna, then Sonnet) reads it on the redacted text against a schema whose amounts, dates and names must be printed in it. Invoices, receipts, tickets and bills become `pdf_document` facts matched to the payment of the part paid by bank, card or UPI (points and cash parts left out; 3 days before to 5 after; seller name, else the member's lone payment of that amount), shown on the payment's page ("Bought", "Seller", "Invoice", "Items") and as an `invoice` source; an unmatched one waits up to 10 days for its payment. Broker ledgers and exchange balance reports only check the funds account (`funds_mismatch`), never post. Exchange trade lists are checked against contract notes 3 days later (`trades_unconfirmed`). Policies and FD advices become deadlines. Nothing here writes the ledger |
| (no endpoint) purchases | Order, shipping, delivery and invoice emails with the same merchant and order number are one `purchase` (`backend/orders/purchase.go`, migration 121), linked to the payment the order total matched. Code reads the event, item, expected delivery, return window ("7 days replacement", "returnable until …") and warranty ("1 year warranty", "valid till …"). `agent.ReviewPurchases` (obligations job) posts cards to the mailbox member: return window closing in 2 days (Keeping it / Returning it, which expects the refund), warranty ending within 30 days, and an order paid for with no delivery email from a merchant that sends them (It arrived / Never came). Return windows show on the weekly review. Agent tool `list_purchases` (read) |
| `GET /review/week`, `GET /due/{src}/{id}` | The weekly review (Your week). Each "Coming up" row carries `ref` (`obligation/`, `bill/`, `deadline/`, `purchase/` + id); tapping it opens `/due/{ref}`, read as the member: its facts, the messages it was read from, and its payments as History rows (a refund: the credit that settled it, the debit its failure notice was filed on, else the likely debit to that payee for that amount in the 60 days before; a card bill: payments to the card since the statement; a bill: past cycles; a return window: the order payment), with "Not expecting it any more" for a refund or reimbursement |
| `POST /agent/cards/{id}/reply`, `GET /agent/actions`, `POST /agent/actions/{id}/undo` | Answer an agent card (option or words); list and undo what the agent did |
| `GET /subscriptions`, `PUT /subscriptions/{id}` | Subscriptions (from repeated charges, mandate SMS, trial and price-change mail) with spend over the last year, trial end, announced price, who each charge is split with and whether the member still uses it; and every autopay mandate (UPI AutoPay, e-mandate/NACH, standing instruction, card) with its status. PUT takes `verdict` (`using`/`cancel`) and `split_with`. Trials ending, possibly unused, paid-twice and repeat-split subscriptions become cards (`agent.ReviewSubscriptions`, after the obligations job) |
| `GET /invest/income`, `POST /invest/sips/{id}/stop\|paid`, `POST /invest/dividends/{id}/yes\|no\|not-mine`, `POST /invest/ipos/{id}/released\|withdrawn`, `GET/POST /tax/ais`, `POST /tax/ais/checks/{id}` | SIPs, dividends, IPO money and the AIS cross-check (N3, migration 180, `backend/invtrack`, `backend/ais`), all found from sources: fund-house, registrar, broker and bank SMS and mail (read in code by the settlements job, after the fund-house matches), bank lines, and SIP purchases in a CAS. A SIP's monthly instalment is paid (confirmation, CAS line or the bank debit), failed (`sip_missed`, the fund house said so) or missed (nothing 5 days after the date while bank lines keep arriving). A dividend notice (gross, TDS, net) plus the bank credit, or a credit whose narration says dividend and names the company, is booked to `Income:Dividends:<owner>` with TDS to `Assets:Tax-Credits:<owner>:TDS` (the filing pack reads both); a dividend credit with no payer asks (`dividend_check`); an announced dividend on shares held at the record date that never arrives is `dividend_missing`. IPO bids, allotments, non-allotments and releases are tracked per member and company; money still blocked after a non-allotment, a partly allotted bid or two quiet weeks is `ipo_blocked`; the debit for allotted shares is an investment (`Assets:Investments:<owner>:IPO`, `ipo_settlement` in `investment_settlement`). The AIS (PDF by mail or upload, opened with PAN + date of birth) is read in code and each dividend, interest and securities-sale figure is checked against the books per year; a difference is `ais_mismatch` ("AIS is right" / "My books are right"), and the filing pack carries the AIS and stays incomplete while one is unanswered. The AIS never writes the ledger. Agent read tool `investment_income` |
| `GET /invest/overview`, `POST /invest/instruments/{isin}/confirm`, `GET /tax/rules`, `POST /tax/rules/{id}/approve\|reject` | Investments and tax screen (T1, `backend/taxview`): the member's own holdings at FIFO cost and latest price, broker cash, this year's capital gains and advance tax worked out live on approved rules (`?fy=`), instruments whose facts are only guessed ("That's right" confirms them). The admin sees each draft rule with its source, what it replaces, golden tests with it laid over the approved rules, and their own tax with and without it; approving needs a citation (title, section, the passage itself, stored as the source and quoted in full) and no failing golden test, and only ever happens on the admin's own signed request. While some rule has drafts but no approved version today, the admin's home gets a `tax_rules` card that opens the screen. Harvesting nudges are off (owner, 2026-12-07) |
| `GET/POST /staff`, `PATCH /staff/{id}`, `POST /staff/{id}/events`, `/confirm`, `/dismiss`, `/reply`, `POST /staff/events/{id}/sort` | Domestic staff (cook, driver, help): salary, pay day, cash or UPI, advances (recovered from the next salary unless spread), leave (cut only when the household says so), festival bonuses (paid or added to the next salary). Found from payments first: the same UPI payee about the same amount each month is asked about (`staff_found`); later payments to them link as salary or are asked about (`staff_payment`). Cash pay (said, or tapped on the `staff_payday` card) is an ordinary proposal from the payer's float or wallet. A bonus card comes three weeks before Diwali. ATM withdrawals are suggested as cash moved to the owner's wallet, and cash deposits (bank text "CASH DEP", "BY CASH", CDM) as cash from it (`backend/staff`, the family job). A reply in words on any payment card or payment page saying "cash deposit", "transfer from cash to a/c" or "took out cash" files it against the speaker's wallet (`capture.FileAsCash`, Kairav 2026-12-17): neither income nor spending |
| `GET /forecast`, `POST /forecast/reply\|skip`, `GET/POST /goals`, `GET/PATCH /goals/{id}`, `POST /goals/{id}/accept\|dismiss\|close\|contribute\|skip\|reply` | Money ahead (N2, `backend/plan`, migration 170). The forecast walks the caller's own bank, wallet and cash accounts (last stated balance plus the books since) through the next 30 days (`?days=` up to 90) from what was already found: bills they pay, card bills still due, subscriptions and autopay on bank accounts, deadlines with an amount (an FD maturing is money in), staff salaries, pocket money they pay, and income that repeats monthly (credits from one payer, same amount and day, never household transfers). It gives the lowest point, any shortfall, what goals still want set aside this month and what is free after that; `?spend_paise=&on=` answers "can I afford it?". Words ("rent is already paid", "not my salary") leave an item out (`forecast_skip`). Goals are savings goals (own or shared; shared ones show each member's share) and sinking funds for yearly costs; money set aside is an earmark the member records, or a ledger transfer into the goal's own account, never a posting. The daily `plan` job (08:30 IST) offers funds for yearly bills, premiums, yearly subscriptions and card annual fees 45 days to a year out, and goals for budgets that start later (`goal_found`, two a day at most), asks for each month's set-aside from the 5th (`goal_checkin`), says when a goal is reached, moves a fund to the next due date once its cost is paid, and sends one `forecast_short` card when the member's accounts may go below zero within 3 weeks. Agent tools `cash_forecast` (with a spend to test) and `list_goals`; the weekly review carries `ahead` |
| `GET/POST /medical/claims`, `PATCH /medical/claims/{id}`, `POST /medical/claims/{id}/answer`, `GET /emergency`, `POST /emergency/items`, `PATCH/DELETE /emergency/items/{id}` | Medical bills, health-insurance claims and emergency information (L1, `backend/medical`, migrations 113–114), open to every member with no gated access. Found from sources first: insurer and TPA SMS and mail (registered, documents asked for, approved, settled, rejected, cashless pre-auth; read in code by the one classify pass over raw_event, one `medical_claim` per claim number) and hospital, clinic or lab payments of ₹3,000+ filed under Expenses:Health:Medical when the household shows health cover (`medical_bill`: I'll claim it / Cashless, covered / Not claiming; a later claim message with a fitting amount or hospital takes the payment over). A filed or approved reimbursement is a `reimbursement` obligation from the insurer (approved amount, else claimed), closed by the bank credit; rejected or cashless cancels it. Cards (`agent.ReviewMedical`): claim still to file after 7 days, documents asked for, rejected. The emergency list (`emergency_item`) shows every registry account, insurance policy and FD deadline and claim insurer, never balances or full numbers; members add lockers, property, papers and contacts and note nominees and where things are kept; holders get one `emergency_nominee` card at a time (words are the nominee). Agent read tools `medical_claims`, `emergency_info`; app page Family info |
| `GET /spending`, `POST /spending/classes\|quiet` | Spending analytics (Kairav 2026-12-14, `backend/spending`, migration 280). Money splits into voluntary spends (could be avoided: the target of analytics) and obligations (insurance, investments and SIPs, EMIs, rent, utilities and bills, staff pay, school fees, bank fees, taxes, medical). Each category has a default class in code; the household overrides a category or a whole group (`spend_class`, longest match wins), and a payment that paid a household bill, a SIP instalment or staff pay is an obligation whatever its category. `GET /spending` gives this week (last 7 days) and this month (1st to today), each against "usual": the median of the 8 weeks or 3 months before (same days of the month), only once 3 earlier periods exist (`learning` before that). Spends by top-level category with sub-categories and biggest payments, spends inside a budget apart (their budget watches them), obligations apart. All rules and arithmetic on History rows read as the member, no model. The daily `spending` job (09:00 IST) posts `spend_jump` when a category is ≥1.5× usual and ≥₹1,000 more over at least 2 payments (or ≥₹3,000 with nothing usual), at most 2 a day and one a week per category; on Mondays last week and on the 1st–5th last month (all spends ≥1.3× and ≥₹2,000/₹5,000 more: `spend_jump`; ≤0.8× and ≥₹1,000/₹2,500 less: `spend_kudos`); and "back to usual" `spend_kudos` after a jump. Cards: See what changed (opens Spending), It's expected (`/spending/quiet`, 30 days), It's an obligation (`/spending/classes`); words go to Ask. The weekly review's `spent_paise` leaves obligations out (`obligation_paise`). Agent read tool `spending_trends` |
| `GET /categories`, `GET /categories/manage`, `POST /categories`, `POST /categories/{id}/rename\|hide\|show\|merge`, `POST /categories/groups/rename\|hide\|show` | The family's one category list (Kairav 2026-12-14, `backend/categories`, migration 320). Categories are household-level `Expenses:*` and `Income:*` accounts plus `Assets:Investing:*` (money put into investments: a transfer, not spending; the fund-house and broker matchers move it on to the exact holding, and analytics counts it as an obligation). Every picker, chip, System 1, the agent (`list_categories`) and the reports read the same accounts, so a change applies to every member. Anyone adds; the admin renames or moves (the account row is renamed in place so filed payments follow; the old name becomes a `category_alias`, which `ledger.EnsureAccount`/`Resolve` follow, so code and replies that say it land on the new one), hides (`closed_on`: out of pickers and guesses, filed payments keep it) and merges (a move entry per payment on its own date and raw event, so History shows it once under the new category; proposals, merchant memory, budgets, Splitwise links and System 1 edges repointed; `merged_into_id` set). Categories the app books into by name (Health:Medical, Health:Insurance, Home:Staff, Gifts, Investments, Dividends, Capital-Gains) can be hidden but not renamed or merged away. New standard categories (Investments, Family:PocketMoney, Insurance, Loans:EMI, ...) reach existing households once (`household.categories_version`), never re-adding one the family renamed, merged or hid. A typed name reads as words ("PocketMoney" → "Pocket Money") |
| `POST /contacts/link` | Link a contact to a Splitwise user and UPI IDs (phone hash only) |
| `POST/GET/DELETE /splitwise/link` | The member links (consent URL), checks or unlinks their own Splitwise through Composio |
| `GET /gmail/mailboxes`, `POST /gmail/link`, `PUT/DELETE /gmail/mailboxes/{id}` | The household's mailboxes: link (Google sign-in URL), relabel, set whose mail it is or share it, edit aliases, remove |
| `GET/PUT /email/senders`, `DELETE /email/senders/{id}` | Senders the household always or never wants read |
| `GET/PUT /me/details`, `DELETE /me/passwords/{id}`, `POST /household/holders`, `PUT/DELETE /household/holders/{id}` | "My details": the member's legal name, date of birth, PAN, mobile and bank customer IDs (one per bank; HDFC locks account statements with the Customer ID), which banks build statement passwords from. Write-only: PUT sets or replaces what is sent and `clear`s fields (`customer_id:<bank>` for one ID); GET (and PUT's answer) says only which are set, with the last two characters of the PAN, mobile and each ID. Sealed with `SECRETS_KEY` in `member_secret`. The same answer lists `remembered` statement passwords (sender and account, never the password; DELETE forgets one) and, for the admin only, `holders`: account holders who don't use the app (an HUF, a grandparent) with the same write-only fields, sealed in `account_holder` (migration 380). A locked statement tries remembered passwords for its sender, then patterns from every member's and holder's details. Saving details, a holder or a password retries locked statements on the next tick. A `statement_locked` card opens this screen, and its reply box hides the password and offers an unticked "Remember it" box (Kairav 2026-12-15: the member chooses); the password is kept, sealed in `statement_password` per member and sender, only when ticked and it opened the file |
| `GET /family`, `PUT /family/members/{id}/relation\|nicknames`, `POST /family/members/{id}/reply` | Who members are to each other (`backend/kin`, migration 330). `member_relation` reads "other is member's <relation>", stored per speaker; setting one side derives the other (gender from what others call a member; "child" until known) and never overwrites a side someone said. `called` is the speaker's own name for them, `member.nicknames` the family's. `kin.Load(...).Resolve(word)` resolves "dad", "papa", "my wife", a nickname or a name from the speaker's side; several hits mean ask which one. Used by dictation, card replies (`Fill.By`: "Dad spent it" answers "who made it" and hands the details question to him; `Fill.Which` asks), account and bill replies, `request_money`, chips and Ask buttons (`home.Member.Label`), and `household_overview` ("Nitin (your dad)"). Home shows `family_relation` cards ("Who is Nitin to you?", a derived side as the one chip) until each member is placed. An invite may carry `relation` (moneyctl `-relation dad -of MEMBER`). Members set their own side; the admin may set anyone's (`for_member_id`). App: Family info, Family |
| `GET/POST /backfill`, `POST /backfill/{id}/device` | Read every source (mailboxes, Splitwise, each phone's SMS inbox) back to a date a member picks, with per-source progress (docs/api.md) |
| `GET /funds/{registry_id}` | A broker funds account line by line (Kairav 2026-12-17), read as the member: every line newest first with the balance after it, and each balance the broker reported (`funds_statement`) next to the books that day. A `funds_mismatch` card's "See the lines" (`open`, page `funds`, `account_id`) opens it. Statement and password cards also say when their mail came and to which address (`email_message.sent_to`, the alias that decided it; migration 505) |
| `POST /admin/jobs/{kind}/run[?scope=]` | Temporary hook (Kairav 2026-12-17) while the books are being fixed: the household admin's device runs one of the household's jobs now (`settlements` for funds and broker cards, `people`, `books_check`, `parse_fallback`, ...), and the job's schedule is left as it was (`tick.RunNow`). From a thread: `go run ./cmd/backfillworker post /admin/jobs/settlements/run` with the worker's key. Don't change job frequencies to see a fix sooner |
| `GET /external/status\|items`, `POST /external/answers\|release\|hold` | The backfill processor (Kairav 2026-12-12): a run's model work for old items (unread SMS/alerts, mail the triage rules can't decide, System 1 decisions for old payments) waits in `external_item` (migration 220) for a Claude session signed in as an admin device (`cmd/backfillworker`), and its answers are filed through the same checks and paths as a model's. Admin only; docs/backfill-processor.md |

## Module contracts

- **capture (Android)**
  - Parse on the device with sender templates first.
  - Never drop an event: if parsing fails, send it with `parsed = null`.
  - Dedupe SMS against notifications for the same transaction (same amount and reference within 10 minutes).
  - Attach a place cluster, never raw coordinates.
- **nudge (Android)**
  - A heads-up notification goes out within 5 seconds of a debit, with actions: Confirm guess, Change, Split, Voice.
  - Suppress it if the gate has already auto-posted (send a silent notification instead).
  - Respect quiet hours.
  - Unanswered nudges roll into the evening digest and are never re-sent.
- **people (Android)**
  - Build the link as `upi://pay?pa=<vpa>&pn=<name>&am=<x.xx>&cu=INR&tn=<note>` with URL encoding and a two-decimal amount.
  - Always use the system chooser.
  - If an app rejects the payment, fall back to opening the link with the payee only and copying the amount to the clipboard.
  - Confirmation comes only from the resulting debit SMS or notification. The app never assumes the payment went through.
- **parsers**
  - Order: active template, then LLM structured output validated against a schema, then mark unparsed.
  - A successful LLM parse drafts a candidate template. It is promoted after 5 confirmed parses with 0 failures, and demoted after 2 failures.
  - A market sender's own mail (broker, exchange, registrar, depository, fund house: `docread.MarketSenders`) is never a payment (Kairav 2026-12-16). Its reading is a `money_notice` (`parsers/market.go`, migration 417): matched to the bank's payment of the same amount 5 days either side (the mail's member first; direction may differ) as `broker_mail` evidence and a "<Broker> says" fact on the payment's page; with no single bank line 10 days on, a `notice_unmatched` card (notices over 45 days old stay unmatched quietly) that settles if the line comes later. Payments read from such mail earlier are set aside by the funds job and become notices.
- **gate**
  - Auto-post only when all of these hold:
    - confidence ≥ the policy minimum
    - the merchant has ≥ N confirmations
    - the amount is ≤ the cap
    - the merchant is not new
  - Otherwise create a nudge.
  - A confirmation bumps merchant memory. An edit counts as an override and resets that merchant's confirmations.
- **matching**
  - One scorer for every kind of match: amount (exact or within tolerance), date window, counterparty similarity, context.
  - Above the threshold it links automatically. Between thresholds it proposes. Below that it leaves an "unmatched" suggestion.
- **splitwise**
  - Poll `get_expenses` incrementally from a `sync_cursor`. Store `splitwise_expense_id` on links.
  - Reach Splitwise through the `splitwise.API` interface. Each member links their own Splitwise through the deployment's Composio project (Composio-managed OAuth, `splitwise.Linker`, `POST/GET/DELETE /splitwise/link`); sync then reads through Composio's tool-execution API with that member's connected account. Store only the member's Composio user and connected-account ids, never a token. The REST client (Pro accounts) and the legacy MCP gateway client stay for connections linked that way. Composio's backend (`backend.composio.dev`) and a gateway URL the owner configures are the approved network destinations; nothing else is.
  - A connection whose grant stops working is marked expired and the member gets one `splitwise_relink` inbox item; synced data is never removed on unlink or expiry.
  - `create_expense` and settle-ups only after confirmation: the member's tap on a draft that shows the people and shares (`splitwise.Create`), or on a settle-up approval card that shows who paid whom and how much (`agent.SuggestSettleUps` after the matcher: a bank payment to or from a Splitwise friend of exactly the balance, 2 to 21 days old, with no Splitwise settlement matched; or the agent's `propose_splitwise_settle_up`). A job or the agent may only post the card; the write happens on the tap.
  - Never delete anything in Splitwise unless explicitly told to. The one delete is the member's Undo of a settle-up they approved here.
  - Balance check after each sync: in a group with "simplify group debts" on, Splitwise nets debts across members, so pairwise balances inside a group are never compared. The member's net per group (`get_groups` members' balance) and each friend's balance outside groups (`get_friends` `groups[group_id=0]`) are; when the gateway gives neither, only the overall net. When everything agrees, a zero-sum entry between the person accounts (`Splitwise simplified debts`, left out of History) moves them to Splitwise's figures, and stale `splitwise_mismatch` items resolve.
  - Each member's groups and friends are read every 6 hours (`splitwise_contact`) and offered on a split card as "Split with who?"; the chosen group is stored on the proposal (`split_group_id`) and helps the matcher.
- **email (Gmail)**
  - Read mail only through `gmail.Syncer` with the read-only scope. Every new message is triaged on its headers first (sender rules, registry senders, labels, subject words; then the `email_triage` task on redacted sender and subject lines). Only money mail is fetched in full and stored; skipped mail leaves nothing behind.
  - A mailbox is the household's thing, not a member's: it has a default member or is shared, and aliases send mail addressed to them to a member. Anyone in the household may link, edit or remove one.
  - Refresh tokens are sealed with `SECRETS_KEY`; a refused grant marks the mailbox expired with one `gmail_relink` item. Google's OAuth and Gmail endpoints are the approved network destinations for this.
- **contexts**
  - Propose a context from bookings, new Splitwise groups, calendar events, out-of-city spending clusters or dictation. It becomes active only after confirmation.
  - Tag transactions in the window, and ask when confidence is low.
- **obligations**
  - Every obligation has a kind, expected amount and window, counterparty, matcher spec and escalation plan. Kinds: refund, card bill, settlement, reimbursement, subscription, return window.
  - A match closes it. A missed due date escalates it: nudge, then a drafted email or a UPI link.
- **ledger**
  - Every statement or alert balance becomes a balance assertion.
  - A failed assertion opens a "missing transaction" item. It is never auto-fixed. Two things are not missing money and open none: whatever the books lack at an account's earliest balance is its opening balance (`ingest.SyncOpenings` posts it, and moves it when an older statement arrives later), and a gap that closes again within 7 days is a dating difference.
  - Statements are imported only from a reading whose figures add up (running balance and summary, `statement.Check`). When neither the text layer nor docling adds up, the backfill processor reads the file (`pdf_tables`), with or without a run open; a reading taken back is listed in `statement_void`, reversed, and its raw events reused by the next reading (migration 460). A combined statement (one file, several accounts) is read per account; a reading that leaves an account out fails the check too (`Statement.Accounts`, migration 480).
  - Statement lines meet the alerts of the same payment from any member's phone in `capture.ReconcileStatements` (people job, as the system; the import itself can only touch its own member's captures): a waiting capture gets the line's entry, a capture already booked makes the line a repeat (reversed, recorded as `statement_line` on the capture's entry), and a second alert of a payment the statement has once is left out. A line read again on a raw event that already confirms a capture's entry is reversed as that repeat again.
- **household and attribution**
  - Find accounts by sender ID and last 4 digits. An unknown account opens a registry prompt to whichever phone saw it. The message's own words name the kind ("Account Number XX9260" is a bank account, "Credit Card XX4250" a card), over the parser's guess, unless the household set the kind themselves.
  - Debit cards (Kairav 2026-12-16, `backend/debitcard`, migration 430): a debit card has its own number and may draw on several bank accounts (`debit_card_link`). It is registry kind `debit_card`, never a credit card, and holds no money: a spend or ATM withdrawal is booked to the account the message names, else the card's only linked account, else held on the card's `Assets:DebitCard:*` account until the bank's alert (same money, so one payment) or statement line for a linked account settles it with a move entry on the payment's raw event. Never guessed; after 7 days with no proof a `debit_card_paid_from` card asks, with the linked accounts as chips (`POST /proposals/{id}/paid-from`). A new card asks "Which account does it draw from?" (`PATCH /accounts/{id}` `add_draws_from`, or words like "9260 and 1492"). The family job (`capture.DebitCards`) also turns debit cards registered as credit cards into debit cards.
  - Deduplicate one transaction across all household phones before attribution.
  - Infer `spent_by` from these signals, in order:
    1. the phone that got the payment app's notification
    2. the member whose phone was near the merchant at that time
    3. patterns for (account, merchant)
    4. dictation
  - If unsure, ask the account manager "Who made this?". Ask `spent_for` and details of the spender, never the manager.
  - Routing:
    - bills go to the manager
    - settlement reminders go to the debtor
    - family-pool items go to the admin
    - unanswered items move to the digest after 12 hours and remind the manager after 3 days
  - Settlement policy modes:
    - `reimburse`: creates a balance between the members
    - `allowance`: no balance; reported as support from owner to member
    - `family`: charged to the family pool
  - Tax and investments are computed per legal owner of each account.
- **books (nightly check)**
  - Generate the `.beancount` file deterministically from Postgres. Same data, same bytes.
  - Run `bean-check` (balances, statement balance assertions, FIFO lot booking).
  - Compare Beancount's balances for every account and its realized capital gains for each owner and tax year with Postgres. Any difference opens a "books don't add up" item naming the accounts and dates. Never auto-fix it.
  - Store each night's file as a versioned R2 object. The export is one-way: never parse edits back from it.
- **tally-export (P6, human in the loop)**
  - Input: the checked Beancount file for the quarter. Output: Tally XML vouchers, one Tally company per legal owner.
  - Mapping (account to Tally ledger and group):
    - An LLM may propose it.
    - Each line needs the owner's approval before it's used.
    - An unmapped account blocks the batch. Never guess one.
  - Voucher generation is plain code. Each voucher carries a stable ID derived from the ledger entry, so re-importing creates no duplicates.
  - The owner reviews each quarterly batch and runs the import. The agent never imports into Tally on its own.
  - After import, Tally's trial balance must equal the Beancount balances for the quarter, or the batch is marked failed.
  - Tally is a read-only mirror. Corrections are made in the app and flow out next quarter.
- **tick**
  - Every 15 minutes `/tick` runs whatever is due, using a `job` table claimed with `SELECT ... FOR UPDATE SKIP LOCKED`.
  - Each job is idempotent and finishes well inside Cloud Run's request timeout. Long work is split into chunks.
  - Nothing may poll Neon or hold connections open between requests: idle compute must be allowed to sleep, or the free CU-hours run out. Use a short-lived connection per request (or Neon's pooled endpoint).
- **agent**
  - Runs after new events (at most every 2 hours), daily at 21:00 IST and weekly on Sundays through `/tick`, for each member with a phone, as that member (row-level security). Built so far: read tools over transactions, budgets and their burn, dues, bills, deadlines, balances, cash floats, holdings, capital gains, transaction sources and notes, plus `post_card`, `tag_context`, `remember` and `expect_refund` (`backend/agent`, docs/PROGRESS.md). Money-lane tools only propose: `propose_recategorize`, `propose_split` and `propose_splitwise_settle_up` check the change and post an approval card (`payload.proposal`); the member's first tap applies it in Go without a model, as the member (`capture.Apply`), logged in `agent_log` with an undo (refile back, unsplit, delete the Splitwise settle-up) (`backend/agent/approve.go`). Duplicate charges, large first payments to unknown payees and charges far above a payee's usual become cards without a model (`agent.FlagCharges`, after the obligations job); a tap that says the charge is wrong opens a refund to expect. A failed payment that took money (SMS, alert or refund email, or a failure notice matched to the debit already recorded) opens a refund and a "watching for it" card.
  - Every figure it states comes from a tool; an answer or card naming a rupee figure no tool returned goes back to the model.
  - Tools: `sql_read` (read-only role, views only), `propose_txn`, `propose_split`, `upsert_context`, `open_obligation`, `close_obligation`, `schedule_reminder`, `draft_email`, `explain_tax_run`, `ask_user`.
  - Every call is written to `agent_log`. Context-lane writes can be undone from the app.
- **spending**
  - Spends against usual (median of the prior 8 weeks or 3 months), jump and kudos cards from the daily `spending` job: rules and arithmetic on History rows read as the member, no model. Budget-tagged spends are watched by their budget, not here.
  - New categories need a default class in `DefaultClass`; the household overrides it in `spend_class`.
- **tax** (only with `TAX_FEATURES=on`)
  - Pure and deterministic.
  - F&O is business income, handled on a separate path.
  - Classification comes from `cg.classify` and the instrument's facts, never from a hardcoded switch on asset type.

## Model routing

No code calls a model provider directly. Everything goes through `router.run(task_id, input, schema)`.

**`models.yaml`**, one entry per model:
- `id`, and `provider` + `endpoint`, or `routes`: several providers and endpoints in priority order, each with an optional own monthly cap and price, quota or privacy overrides (a failing provider falls through to the next route)
- `price_in` and `price_out` (USD per million tokens, or per minute for speech)
- `context_tokens`
- `capabilities`: `json_schema`, `tools`, `long_context`, `reasoning`, `embeddings`, `asr`
- `privacy` (region, retention)
- `quota` (free daily allowance, requests per minute)
- `status`: `active`, `candidate` or `disabled`

**`tasks.yaml`**, one entry per task:
- `id`
- `needs` (capabilities)
- `risk`: `money`, `context` or `text`
- `latency_ms`
- `quality_floor` (accuracy on confirmed answers)
- `candidates` (ordered model ids)
- `shadow_rate` (default 0.05)

**Selection for each call:**
1. Filter out models that lack a capability, whose context is too small, that are over quota or budget, or whose circuit breaker is open.
2. Rank the rest by score on this task from `model_eval`, keeping only those at or above the floor, then by price, then by latency.
3. Call the first, then validate:
   - The output must match the JSON schema.
   - Every extracted amount, date and reference must appear literally in the input text.
   - Confidence must be at or above the task threshold.
4. If validation fails, step up to the next candidate. If every candidate fails on a `money` task, create an ask for the owner. Never use a default value.

**Evaluation:**
- Confirmed and edited answers are written to `labelled_example`.
- Shadow calls run asynchronously from `/tick`, never on the user's critical path, and are scored against confirmed answers in `model_eval` (task, model, n, accuracy, calibration, recency).
- Promotion needs at least 200 examples at or above the floor. It's automatic for `context` and `text` tasks; `money` tasks need the owner's approval.
- A model is demoted automatically when its rolling accuracy falls below the floor.

**Budgets:**
- There's a monthly cap per provider, and optionally per route of a model.
- Above 80% of a cap, `text` tasks use cheaper candidates.
- `money` tasks never drop below their floor; their items queue for the owner.

**Logging:** each call writes `model_call` (task, model, tokens, cost, latency, outcome, step-up count). The weekly digest shows the totals.

**Fixed assignments:**
- Tax-rule extraction uses Sonnet. The independent check uses a model from a different family (gpt-oss-120b).
- No model is used for ledger maths, tax maths, attribution or routing.

## System 1 (fast decisions driving Home)

Kairav, 2026-12-11 (design doc "System 1 model driving the app UI"). Stages A to E are built (C, D, E in migration 230).

- **Graph**: one Postgres edge table, `assoc` (migration 210), of decayed counts (60-day half-life): merchant → category, for, person, group, plan, account; place → plan, merchant; person → group; merchant ↔ merchant (same member, same day). A trigger on `txn_proposal` updates it in the same transaction as each filing, and takes a re-filed answer's old edges back out. No graph database. Embeddings (`embed_text`, stored as `real[]` in `merchant_embedding`) only find similar payees for a payee never filed.
- **Decisions**: router task `s1_decide` (kind `decide`, capability `decisions`): Clef 2, then Clef, both on Workers AI, then the rules. Workers AI stays on the free plan (Kairav, 2026-12-14): when the daily quota is used, the rules decide. The model gets a state built in Go from the graph and typed questions (choice, yes/no, score) and returns only probabilities over the ids it was given; unknown ids are dropped and Go fills every label and figure.
- **Ahead of time**: decisions run after a phone's `POST /events` and `POST /cards/events` commit, and in the `system1` /tick job (catch-up, embeddings, card order). Home only reads `s1_decision` and `s1_order` and never waits on a model.
- **Live straight away**: chips (top answer ≥ 0.85 is one chip, else up to 3 of ≥ 0.10 covering 0.85), card order below the pinned safety band (score per card, stored with 0.08 hysteresis so nothing flickers), and look-alike grouping. Every card keeps its reply box. A payment without a stored decision, or one whose answers are no longer candidates, gets the counting rules.
- **Auto-fill (C)**: the `system1` job tallies, per slot (category, for, split, plan), the latest 60 answers System 1 was ≥ 0.95 sure of against what was filed (`s1_trust`). A slot is trusted at ≥ 30 checked and ≥ 95% right. Then a ≥ 0.95 answer for it comes as a sure step (filled, shown, changeable; `ask.auto` names the slots) and chips that disagree go. Nothing is filed without the member's tap.
- **Agent notes (D)**: the agent's `note_payee` tool (also nudged in the evening pass) adds `note` edges (merchant → category, for). System 1 sees them in the state and the noted category becomes a candidate answer. Each note is an agent action: listed in `GET /agent/actions`, undone with `POST /agent/actions/{id}/undo`.
- **Payment page (E)**: the non-urgent editors (plan, Splitwise, people) are ordered by how often the payee is split or put in a plan in the graph. Urgent ones (open question, split missing on Splitwise) stay first.
- **Jev** was removed from the registry and `s1_decide` (no working route on Workers AI).
- **Logging**: `s1_decision` keeps the state, candidates, probabilities, what Go showed and what the member filed. Calls name the member in their subject (`s1:m<member>:...`), so `model_cost` shows System 1's cost per member.

## Tax rule system

- **Tier 1**: values such as holding periods, rates, slabs, thresholds and exemption amounts. The LLM may draft them.
- **Tier 2**: JSONLogic predicates (`cg.classify`, `cg.deemed_short_term`). The LLM may draft them; tests must pass.
- **Tier 3**: new algorithms or categories. These need a code PR. The LLM may only write an `unsupported` note and failing tests.

Workflow for a change in law:

1. Store the official text in `rule_source`.
2. The LLM drafts rows, each with a verbatim `source_quote`. Reject any draft whose quote is not a literal substring of the stored text.
3. Run the golden tests. Results dated before the change's effective date must not change.
4. Show the impact on the owner's own figures.
5. The owner approves with `activate_rule_version()`.

Seeds in `schema.sql` are unverified drafts that cannot be activated until real source text is attached. Only listed equity and equity funds are seeded. Load everything else (gold and silver ETFs, other funds, bonds, property, physical gold, slabs) through the workflow from primary sources.

## Autonomy ladder

- Start with confidence 0.97, 3 confirmations and a ₹5,000 cap (`gate_policy`).
- Widen a scope after 30 days with under 1% of auto-posts edited.
- Disable it automatically and tell the owner if edits exceed 2% over 14 days.
- Track auto-accept rate, edit rate and nudge response time. These are the product metrics.

## Phases (log each exit check in `docs/PROGRESS.md`)

| Phase | Build | Exit check |
| --- | --- | --- |
| P0 Foundation | Backend skeleton, migration 001 (spec's data-model and household tables, row-level security), invites, account registry, bank and card statement import, Splitwise read sync, balance assertions, nightly Beancount books check | One month of ledger matches the bank statement and Splitwise balances |
| P1 Capture and nudge | Android capture with sender templates written from scratch, redactor, nudges with actions, sync, device auth | 2 weeks: at least 95% of debits captured, no duplicates, redaction tests green |
| P2 Learning | Gate, merchant memory, LLM fallback, email intake, evening digest | At least 60% auto-posted with under 2% edited |
| P3 People and pay | Contacts and UPI IDs, pay/settle links, Splitwise matching, attribution and routing across phones, family settlements and household transfer pairing | UPI flow verified in each UPI app the owner uses; every Splitwise item matched or explained; one month of household balances agreed by every member |
| P4 Context | Dictation, contexts and trips, bookings, refunds, card bills, subscriptions, cash floats, household bill ownership, family deadline calendar | One real budgeted context (a trip, event, project or renovation) tagged at least 90% correctly; no refund missed |
| P5 Investments and tax | CAS import (moved from P0 on 2026-12-03), lots, multi-broker gains, family portfolio, advance tax, filing pack per legal owner. Tax calculations now off behind `TAX_FEATURES`; harvesting nudges out of scope | Last FY matches broker P&L to the paisa or each diff is explained |
| P6 Accounting export (last stage, or a separate project) | Quarterly Tally export on the home machine: mapping review, voucher batches the owner approves and imports | Tally trial balance matches the checked Beancount books for the quarter |

## Built after the phases, and what's next

Built (2026-12-14): agent loop and Ask (A1, A2), shared payments and "Ask Dad" (X1), refunds and odd charges (C1), subscriptions and mandates (C2), returns and warranties (C3), card statements (C4), bills and deadlines (H1), pocket money and requests (F1), staff and cash (F2), loans and gifts (N1), forecast and goals (N2), SIPs, dividends, IPOs, AIS (N3), email drafts (N4), medical claims and emergency info (L1), joint accounts, System 1 (A–E), the one-pass classifier and sources health, spend analytics, the 8-entry menu, ledger current lines.

Next: family-wide custom categories (in progress), A3 card tuning on real data, the backfill run. Not scheduled: tax-relevant family flags.

Deferred until the app is shared beyond this household: scam watch for older members, and a simple large-text mode in Indian languages.

## Device setup notes (sideloaded app)

- On Android 13 and later, open App info, choose "Allow restricted settings", then grant notification access and the SMS permissions.
- Exempt the app from battery optimisation and enable autostart on phones from makers that kill background apps.
- Do not run a foreground service (Kairav, 2026-12-08: the app must work passively, never show as active in the background). Send a heartbeat to the backend every 6 hours. The backend alerts the owner if heartbeats stop.

## Cost guardrails

- Set a Google Cloud budget alert (around ₹100 a month) and an AWS budget alert for Bedrock. Provider caps in `models.yaml`: Workers AI $2, Bedrock $5, Vercel $5 (its free credit, so it never bills). No overall AI cap for now; keep test spend low and read cost per task and member from `model_cost`.
- Workers AI stays on the free plan; System 1 falls back to rules once the daily neurons are used. Alert when Neon CU-hours pass 70% of the monthly allowance.
- GCP Secret Manager stays on the free tier: bundle secrets into one secret (`BACKEND_ENV`), never one per key.
- Keep everything exportable (pg_dump, R2 objects) so any free tier can be left in an afternoon.

## Working agreements for coding agents

- Write tests first for the redactor, parsers, matching and anything in `tax/`. Each parser ships with at least 3 synthetic fixtures.
- Don't edit `schema.sql` after P0. Add numbered migrations instead.
- Never write to `rule_version` with ad-hoc SQL.
- If a rule or a requirement is unclear, stop and ask. Don't guess.
- Keep PRs small. Exit checks need real usage, so building ahead of them is fine (Kairav, 2026-12-03); log what is still unverified in docs/PROGRESS.md. Claude may merge its own PRs once CI is green.
- Never copy code from kairavsheth/tally-integration except for contract-note imports. SMS reading uses the engine from kairavsheth/txnTracker.
- Ask before adding a permission, a third-party SDK or a network destination.
