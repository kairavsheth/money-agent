# Money agent: product and system spec

Updated 2026-12-14 · @Kairav Sheth

> First copied from the Claude Doc https://claude.ai/artifact/B2v4mY1TfQ2iT4kYs6h5Pq (rev 25) on 2026-12-02. Since 2026-12-14 this file is the current spec; the Doc is older. AGENTS.md says how to build it, `schema.sql` and the migrations hold the data shapes.

## Goal

In Kairav's words (2026-12-14, lightly edited):

> A holistic financial assistant for the household. It is a proactive money agent whose job is to cut the effort of tracking expenses, budgets and accounts, doing what a financial secretary would: it tracks every expense and remembers all money activity that has happened and all that is still waiting to happen. It is easy to use, reports simply, and takes input on its own or very efficiently, so that the people using it have to do as little as possible.
>
> It automates the maths of accounts and prepares the data needed for filing tax. Tax calculations are set aside for now because of the tax rules, but the inputs are not: everything a CA would need must come out of it. It calculates and tracks investments, keeps family loans and running accounts that need settling, and splits with friends.
>
> Analytics are a focus. Reports and alerts come to me; I shouldn't have to go looking. If food or any other category suddenly costs more than usual, it warns me to review it and keeps track of it, and when spending drops it says so. Spends (what could be avoided) and obligations (insurance, investments and anything else I can't avoid) are kept apart: analytics aim to reduce spends, never obligations.
>
> The aim is a universal financial assistant, proactive and partly autonomous, working towards minimal human intervention.

Every feature is judged against this: does it cut effort, remember something, or tell the household something it would otherwise have to look for?

## Summary

A money agent for your household that captures every transaction as it happens, asks for context while you still remember it, and handles splits, settlements, loans, refunds, bills, budgets and investments for you. It runs mostly on free tiers (cost section).

It has two parts. An **Android app** is both the main feeder and the interface. It reads bank SMS and app notifications, nudges you the moment a transaction lands, takes dictation, and opens your UPI app with payments prefilled. A **backend** holds the ledger, syncs with email and Splitwise, and runs the agent.

**Goals**

- Capture at least 98% of transactions without manual entry, verified against monthly statements.
- Get the context you can add yourself (what, who, which budget) within seconds of a transaction, in one or two taps or a voice note.
- Keep splits, settlements, family loans, refunds and bills from slipping through, with reminders and one-tap actions.
- Bring analytics to the member: category jumps flagged for review, kudos when spending drops, spends kept apart from obligations.
- Hand a CA everything needed to file: holdings, sales, dividends, interest, AIS, documents. Tax calculations themselves stay off for now (`TAX_FEATURES`).
- Ask less each month as the system learns.

**Non-goals**

- Moving money or trading on its own. Every payment goes through your UPI app and PIN.
- Storing bank or broker login credentials.
- Specific investment advice.
- Publishing on Google Play. Play allows SMS access for non-default SMS apps only through a reviewed exception (one exists for SMS-based money management), so this app is sideloaded for personal use. Apply for that exception later if you ever publish it.

**Principles**

1. The money path is deterministic: ledger, matching rules and tax maths are code. The LLM parses, classifies, proposes and explains.
2. The agent is free with context (tags, trips, reminders) and careful with money (entries go through a confidence gate or your confirmation).
3. Statements are the source of truth. Alerts and dictation are the fast early record and are reconciled against statements monthly.
4. Data stays private: redacted before it reaches any LLM, encrypted on the phone, with a full backup kept on your own machine.
5. It comes to you. Findings, alerts and analytics arrive as Home cards with one-tap answers where the system is sure, approvals for confirmations, and words or voice always available. Nobody should need to open a report to learn something.

## Architecture

```
Phone (Android app) --redacted alerts, answers, dictation--> Backend (Go on Cloud Run + Neon + R2)
Backend --FCM pushes--> Phone
Email / Splitwise / statements --> Backend   (Splitwise writes only after you confirm)
Agent: reads ledger + context, writes context and reminders, money entries go through the gate
```

The phone is both feeder and interface. It captures alerts the moment they arrive and puts the agent's questions in front of you. The backend holds the record, and only redacted text crosses from phone to backend.

- **Phone → backend:** alerts, location and contact links, your answers, dictation audio.
- **Backend → phone:** FCM pushes for reminders and anything that arrived by email.
- **Outside services → backend:** email, Splitwise and statements. Splitwise also receives writes, but only after you confirm.
- **The agent:** reads the ledger and context engine, writes context and reminders directly, and sends money entries back through the gate.

## Android app

The app is a Kotlin and Jetpack Compose client that works offline first. It captures transactions, nudges you, takes dictation and launches payments. It is a new codebase, built from scratch.

### Permissions

| Permission | Used for | Notes |
| --- | --- | --- |
| RECEIVE_SMS, READ_SMS | Live bank alerts; one-time backfill of past SMS | On Play, only with an approved money-management exception. Sideloaded, you grant it yourself |
| Notification listener | Alerts from bank, UPI and broker apps, which often arrive as notifications rather than SMS | Android 13+ blocks this for sideloaded apps until you tap "Allow restricted settings" in App info |
| Location (coarse; background optional) | Where a transaction happened, to detect trips and label merchants | Store a place cluster and city by default, not raw coordinates |
| READ_CONTACTS | Matching people to Splitwise friends and UPI IDs | Only contacts you link are synced to the backend |
| POST_NOTIFICATIONS | Nudges, reminders, digest | One channel per kind so you can mute each |
| RECORD_AUDIO | Dictation | Only while you hold the button |

### Capture

1. An SMS or notification arrives. The app keeps the raw text locally, encrypted (SQLCipher), and deduplicates by UTR, reference number, amount and time.
2. Sender templates on the device parse it: amount, direction, account suffix, counterparty, reference, balance. If none match, the app sends redacted text to the backend for LLM parsing.
3. It attaches the last known location and any active context (an ongoing trip).
4. It sends a redacted event to the backend, queued with WorkManager when offline.

### The nudge

Every new debit gets a heads-up notification within seconds, showing the parsed amount, the merchant or person, and the agent's best guess at category and context.

- **Action buttons:** Confirm guess · Change · Split · Voice note.
- **Inline reply** (RemoteInput): type "dinner w rohan, split 3 ways" without opening the app.
- **Split** opens a sheet with the Splitwise group or friends preselected from context, then posts to Splitwise after you confirm.
- **Ignored nudges** collect into the evening digest rather than being re-sent. Quiet hours and a per-merchant "don't ask again" setting keep it from nagging.
- **Learning:** once a merchant is auto-confirmed reliably (see the gate), its nudge becomes a silent notification you can edit.

### Dictation

You can dictate from a home-screen widget, a quick-settings tile, the notification's Voice button, or inside the app. Audio goes to the backend for transcription, then an LLM turns it into one of these:

- an expense ("600 cash for the auto, split with Rohan")
- context ("in Goa till Sunday with the ACM folks")
- a reminder ("remind me if MakeMyTrip hasn't refunded by Friday")
- a question ("how much this trip so far?")

You get a confirm card back. Android's on-device speech recognizer is a free fallback that works offline.

### Contacts and UPI pay

- Each contact can hold one or more UPI IDs. They're learned from the counterparty in UPI SMS and notifications, and you confirm before one is saved.
- **Pay** builds a UPI deep link (`upi://pay?pa=&pn=&am=&cu=INR&tn=`) and opens the Android chooser so you pick GPay, PhonePe, Paytm or BHIM. You check the details and enter your PIN there.
- **Settle up** uses the same flow, with the amount from the Splitwise balance and a note like "Goa trip settle". When the debit SMS arrives, the app records the settlement in Splitwise after one confirm tap.
- **Risk:** some UPI apps reject person-to-person payments opened from another app with a prefilled amount, showing a "for your safety" error. Test each app in P3. Fallbacks: open the link with the payee only, copy the amount to the clipboard, or try a different UPI app. The app never handles your PIN or the payment itself.

### Screens

The app opens on **Home**: the cards that need you. The top bar has the menu, one "Search or ask" bar (a question goes to Ask, the agent chat with cited answers) and History (every transaction, searchable). The menu (2026-12-14) has eight entries:

- **Spending**: your week and month against usual, spends apart from obligations, the weekly review.
- **Coming up**: next 30 days, bills and dues, subscriptions.
- **Budgets and goals**: budgets of any kind, savings goals and sinking funds.
- **People**: friends and family (Splitwise, loans), staff, household cash.
- **Accounts and cards**.
- **Investments**: holdings, SIPs, dividends, IPO money, AIS; tax figures only when `TAX_FEATURES` is on.
- **Family info**: medical claims and emergency information.
- **Settings**: this phone, what's being read (sources health), mailboxes, read past history, my details, captured messages.

## Backend and integrations

The backend is a Go container on Google Cloud Run in Singapore (asia-southeast1, next to the Neon database), served at money.nitinsheth.com, with Neon Postgres as the only database and Cloudflare R2 for raw files. It scales to zero when idle. A single Cloud Scheduler job calls /tick every 15 minutes, which runs polling, reminders and the daily agent pass. Your home machine only pulls nightly backups.

| Source | How | Notes |
| --- | --- | --- |
| Android app | HTTPS with a per-device key; FCM for server-to-phone pushes | Events arrive already redacted |
| Email | Gmail API with the read-only scope. Each mailbox (personal, shared, or one with an alias per member) is signed in once from the app through your own External OAuth client, published but unverified | Works for @gmail.com and Workspace accounts alike. A published app keeps its refresh tokens (a "Testing" app loses them every 7 days); unverified apps are capped at 100 users, plenty for a household. The whole inbox is triaged on sender and subject; only money mail is fetched and kept |
| Splitwise | Each member links their own Splitwise through Composio's managed OAuth (no API key; Pro is paid). Poll expenses every 15 minutes; create expenses and settle-ups only on your tap | Store `splitwise_expense_id` against each matched ledger entry |
| Statements | Password-protected PDF attachments in mail are the main source; the password is built from member details (DOB, PAN) as the email describes. CSV or Excel import is a fallback. Bank and card statements, CAS, broker tradebook and P&L, AIS | The source of truth that alerts are reconciled against |
| Contract notes | Your existing Rust parser, run as a CLI that prints JSON | Lots and fees |

**Ledger.** This is `schema.sql` from the earlier work: double-entry in integer paise, append-only, a balance check on every entry, lots consumed FIFO. Add balance assertions: the closing balance in each statement and alert is checked against the ledger, and any gap opens a "missing transaction" item.

**Nightly books check.** Every night, /tick exports the ledger to a Beancount file and runs bean-check. That confirms:

- every entry balances
- every statement balance assertion holds
- investment lots book correctly

It then compares Beancount's account balances and realized capital gains with Postgres. Beancount is a second, independent implementation, so any difference points to a bug. A difference opens a "books don't add up" item naming the accounts and dates. Each night's file is kept as a versioned copy in R2, and the home machine pulls it with the backups. The export is one-way: nothing is ever edited in the Beancount file.

**Ledger lines after edits.** A transaction is its entry plus every entry from the same raw event (category moves, Splitwise re-classes) plus the reversals of any of them. A reversal keeps the original's date and raw event and folds into the row it undoes. The payment page shows the net current lines and a change trail; SQL `entry_lines(entry_id)` gives a payment's current category.

**Spends and obligations.** Every payment is either a voluntary spend (could be avoided) or an obligation (insurance, investments and SIPs, EMIs, rent, utilities and bills, staff pay, fees, taxes, medical). Each category has a default class, the household can override a category or a group, and a payment that paid a tracked bill, SIP instalment or staff pay is always an obligation. Analytics, jump alerts and kudos look at spends only. All of it is rules and arithmetic, no model.

**Tax rules** (built, behind `TAX_FEATURES`, off since 2026-12-14). Rules are stored as rows with effective dates and source citations. One correction to the earlier design: each rule declares its lookup key. Rates and holding periods are looked up by **transaction date**, because they changed mid-year on 23 Jul 2024. Exemptions, slabs, deductions and cess are looked up by **tax year**. For example, the ₹1.25 lakh LTCG exemption [applied across all of FY 2024-25](https://www.bajajfinserv.in/investments/section-112a-income-tax-act), not ₹1 lakh before July. Rule updates are LLM-drafted pull requests with golden tests, approved by you.

**LLM routing.** Workers AI (free plan) and free-credit models on Vercel do routine parsing, categorizing and triage; Claude Haiku and Sonnet 5.5 through Amazon Bedrock do the agent, chat and hard cases. Only redacted text reaches any model. The full rules are in Model routing, next.

## Model routing

A plain-code router, not an LLM, picks the model for every call. It reads a registry of the models you've given access to and a profile for each task. It chooses the cheapest model that has proven good enough on that task, and steps up to a stronger one when an output fails validation. Ledger maths, tax maths and attribution never use a model.

### Models to give access to

The registry is `backend/router/models.yaml` (2026-12-14). Providers: Cloudflare Workers AI (free plan), Amazon Bedrock, and Vercel AI Gateway for free-credit models only. The direct Claude API is commented out: Claude runs through Bedrock only.

| Model | Routes | Used for |
| --- | --- | --- |
| Gemma 4 26B-A4B | Workers AI, then Vercel | First try for routine parsing, categorizing, dictation intent, email triage |
| gpt-oss-120b | Workers AI, Vercel, Bedrock | Next step for routine tasks; independent tax-rule check |
| Nemotron Nano 3 30B, Qwen3-Next 80B-A3B | Bedrock | Open-weights fallbacks for routine tasks |
| gpt-5-nano | Vercel | Last cheap fallback |
| Qwen3-embedding-0.6b, Whisper large-v3-turbo | Workers AI | Similar-payee lookup; transcription |
| Claude Haiku 5.5 | Bedrock | Step-up for anything uncertain; daily agent pass; chat |
| Claude Sonnet 5.5 | Bedrock | Think harder, weekly review, tax-rule drafting, SMS template and Tally mapping drafts |
| GPT-6 Luna, GPT-6 Sol | Bedrock | Alternatives listed after Haiku and Sonnet, same prices |
| Cloudflare Clef 2, Clef | Workers AI | System 1 decisions (chips, card order, look-alike groups); the rules take over once the free daily quota is used |

Jev and Qwen3-30B were removed (Jev has no working route; Cloudflare retired Qwen3-30B). The tax-rule checker is from a different model family on purpose. Skip China-hosted APIs and any free tier or "-free" promo model whose terms let it train on your data; every Vercel call disallows prompt training.

**Backfill.** Reading past history once produced more model work than the free quota allows, so a backfill's model work for old items is done by a Claude session through an external worker (`cmd/backfillworker`, `/external/*`), checked and filed exactly like a model's answer. No local LLMs for now.

### Which model each task uses

| Task | Order of attempts |
| --- | --- |
| SMS or notification the txnTracker engine and templates don't recognize; email triage; category; dictation intent | Merchant memory and rules first, then Gemma 4, gpt-oss, Nemotron, Qwen3-Next, gpt-5-nano, Haiku, GPT-6 Luna |
| Who made the payment | No model: phone signals and patterns, then ask the account manager |
| Splitwise, refund and settlement matching | Deterministic scorer, then Haiku for borderline cases |
| Dictation | Whisper, then the routine chain for intent |
| Booking and bill emails | Template, then Haiku |
| Daily agent pass, chat | Haiku, then Sonnet |
| Think harder, weekly review | Sonnet |
| System 1 decisions | Clef 2, Clef, then the rules |
| Spend analytics, jump alerts, kudos | No model |
| Tax-rule drafting (only with `TAX_FEATURES`) | Sonnet extracts, gpt-oss-120b checks independently, you approve |
| SMS template drafting, Tally mapping proposals | Sonnet, you approve |

### How the router decides

1. **Registry.** `models.yaml` lists each model's provider, price, context window and capabilities. Capabilities include JSON-schema output, tool use, long context, reasoning, embeddings and speech-to-text. Each entry also records privacy (region, retention), quotas, and a status of active, candidate or disabled. Adding a model is one entry with status candidate.
2. **Task profiles.** `tasks.yaml` gives each task the capabilities it needs, a latency budget, and a quality floor (minimum accuracy on your confirmed answers). Each task also has a risk class (money, context or text) and a list of candidate models.
3. **Choosing.**
   - Drop models that lack a needed capability, can't fit the input, are over quota or budget, or are failing.
   - Of those left, keep the ones whose measured score on this task meets the floor, and take the cheapest. Ties go to lower latency.
4. **Validating.** Output must match the schema, and every amount, date and reference it extracts must appear literally in the source text. If validation fails, the model errors, or confidence is low, the next candidate runs. If every candidate fails on a money task, you're asked; nothing is guessed.
5. **Learning.** Every answer you confirm or edit becomes a labelled example. 5% of live calls also run a cheaper candidate in shadow mode, where its answer is scored but never used. After 200 or more examples at or above the floor, it's promoted automatically for context and text tasks. Money tasks need your approval. A model whose score drops after a provider update is demoted automatically.
6. **Budgets.**
   - Each provider has a monthly cap (Workers AI $2, Bedrock $5, Vercel $5 = its free credit). Past 80%, text tasks drop to cheaper models. There is no overall AI budget cap for now, but cost is logged per task and member (`model_cost`).
   - Money tasks never drop below their floor. Their items wait for you instead.
   - Every call is logged with its model, tokens, cost, latency and outcome. The weekly digest shows the totals.

## Context model

Three things beyond the ledger make the agent context-aware: contexts, bookings and obligations. Each transaction gets a category (what it was) and optionally a context (why it happened).

**Contexts** cover any budgeted context: trips, events (a wedding, a party), club activities, projects and renovations, or anything else.

- **Fields:** date range, places, people, linked Splitwise group, budget, and a reimbursable flag with who pays back.
- **Proposed from:**
   - a booking email (flight, train, hotel)
   - a new Splitwise group
   - a calendar event
   - spending clustered in another city
   - dictation
- **Confirming:** once you confirm a context, the agent tags transactions in its window. It uses the Splitwise group, vendor or payee words (set by you or learned from your own tags), linked categories, and for trips location and merchant city, and asks when unsure.
- **Club trips:** these link the club's Splitwise group. If the club reimburses, a reimbursement obligation is opened.

**Bookings** are parsed from email: PNR, provider, dates, origin and destination, amount, and cancellation terms. They seed contexts, and cancellations seed refund obligations.

**Obligations** are money you expect to move later. Each has an expected amount, a due window, a counterparty, a matcher that closes it, and an escalation plan.

| Kind | Opened by | Closed by | Escalation |
| --- | --- | --- | --- |
| Refund | Cancellation email, failed-payment SMS, return pickup | Matching credit from that merchant or bank | Reminder after due date, with a drafted follow-up email and dispute steps |
| Card bill | Statement email | Payment to that card | Nudges 5 and 1 days before; warns if you pay only the minimum |
| Settlement | Splitwise balance older than N days | Settle-up in Splitwise or a matching UPI transfer | Nudge with a prefilled UPI link; drafted Splitwise reminder |
| Reimbursement | Club or employer expense marked reimbursable | Matching credit | Weekly reminder to follow up |
| Subscription or autopay | Recurring pattern or mandate SMS | Each expected charge | Alert on a missed charge, price change or trial ending |
| Return window or warranty | Invoice email | Window expiry | Reminder before expiry |

**Matching** uses deterministic scoring: amount (exact, or within tolerance for forex and fees), a date window, counterparty similarity, and context. Above the threshold it links automatically. Below it, the LLM proposes and you confirm. The same matcher pairs Splitwise expenses with bank debits, settle-ups with UPI transfers, and refunds with credits. Anything left unmatched becomes a suggestion, for example: "₹3,400 at a bar Friday, not in Splitwise. Split with the Goa group?"

## Household

The system serves one household. Each member has their own phone and login, and every account has a known owner, manager and purpose. Every transaction records whose money paid, who spent it, and who it was for. Those three facts decide who gets nudged and who owes whom.

### Members and phones

- **Setup:** you create the household as admin and invite members with a one-time code. Each phone belongs to one member.
- **Roles:**
   - The admin manages the account registry and settlement policies.
   - Members manage their own accounts and answer their own nudges.
- **Visibility:**
   - Each member sees their own accounts, accounts shared with them, and transactions where they paid, spent or benefited.
   - Nothing else is visible, not even to the admin, unless it's shared.
- **Connections:** each member links their own Splitwise and email intake. Raw SMS never leaves the phone that received it.
- **Who is who (Kairav, 2026-12-14):** each member says who the others are to them (dad, mom, wife, son, in-laws, and so on), plus an optional own name for them ("Bade Papa"); the family can add nicknames for anyone. Relations are read from the speaker's side, so "Dad paid" from Kairav means Nitin, while "my son" from Nitin means Kairav. Saying one side fills in the other when it can be worked out, and the other member confirms it with one tap on a "Who is Kairav to you?" card. An invite can carry the relation ("inviting my dad"). Dictation, card replies ("Dad spent it" hands the payment to him), bill replies, chips ("For Dad", "Ask Dad") and the agent all use them; a word that fits two members is asked about, never guessed. Relations are family facts, readable by every member.

### Account registry

Every account gets basic context once, when it's first seen.

| Field | Example |
| --- | --- |
| Account | Credit card ending 4417, savings account ending 2210, a UPI ID, a demat account |
| In whose name | Dad (the legal owner, which decides tax) |
| Managed by | Dad (gets bills and "who made this?" questions) |
| Also used by | Kairav (add-on card, or the card saved in his apps) |
| Purpose | Personal, family household, savings, investment, business |
| Spends default to | The owner personally, or the family pool |
| Visible to | Private, whole household, or chosen members |
| Settlement policy | Per member who uses it (see Family settlements) |

Onboarding: each phone scans its past SMS to find accounts by sender and last 4 digits, and proposes registry entries. The manager fills in the rest in one short form.

### Three facts per transaction

| Fact | Meaning | How it's filled |
| --- | --- | --- |
| Paid from | Which account, so whose money | Read from the alert (sender and last 4 digits) |
| Spent by | Which member made the payment | Inferred, then confirmed |
| Spent for | One member, the family, or shared with others through Splitwise | Asked of the spender |

The agent infers the spender from several signals:

- which phone got the payment app's notification
- whose phone was near the merchant at that time
- past patterns ("Kairav uses Dad's card on Swiggy")
- dictation

When it isn't sure, the account manager gets a one-tap "Who made this?".

### Who gets nudged

1. The alert arrives on whichever phone receives that account's SMS, usually the manager's.
2. If the spender is unknown, the manager gets "Who made this?" with a button per member.
3. Once the spender is known, the details nudge (what it was, who it was for, any split) goes to the spender, not the manager. The manager sees a quiet note that it was tagged.
4. Unanswered after 12 hours, it moves to that person's digest. After 3 days, the manager gets a reminder.
5. Bills and due dates go to the account's manager, settlement reminders to whoever owes, and family-pool items to the admin.

The same transaction seen on several phones (a joint account, or alerts sent to two numbers) is deduplicated across the household.

### Family settlements

The family pool is an entity in the ledger, like a member, backed by one or more family accounts. Balances between members and the pool update automatically from the three facts.

| Situation | Result |
| --- | --- |
| You pay a family expense from your personal account | The family pool owes you |
| You spend on Dad's card for yourself | Set by the policy for (Dad's card, you) |
| You spend on Dad's card for the family | The family pool owes Dad, unless his card is registered as a family account |
| The family account transfers money to your account | Settles what the pool owed you. Not counted as income |

A settlement policy is set for each pair of (account, member who uses it):

- **Reimburse:** tracked as a debt and settled.
- **Allowance:** no debt. Reports count it as support from the owner to the member.
- **Family-covered:** charged to the family pool.

Transfers between household accounts are recognised by matching the debit on one with the credit on the other, so they never count as spending or income. Money leaving a credit card is a purchase, never one side of an automatic pair. Money moved between two members counts in a balance only once someone says what it was (Kairav, 2026-12-15): a loan or paying back counts; pocket money, a gift or support is shown as support and owed by nobody; money for family expenses counts as the family's money the receiver holds; their own money or anything else (in the member's words) counts nowhere; and "not a transfer" undoes the pair (more answers, Kairav 2026-12-16). Until then a one-tap card asks. Every balance shows the payments that add up to it. The agent suggests netted settle-ups weekly or monthly. One tap builds a UPI link to the right family account, and the resulting debit and credit close the balance.

### Reports

- Per person, whatever account paid (what each member actually spent).
- Per account.
- Family against personal spending.
- Allowances given and received, and open balances between members.

Tax stays per legal owner: investments and capital gains are computed for the person whose name the account is in.

Cost barely changes. A household of four phones fits the same free tiers, and Claude usage grows roughly with the number of members (about $1–2 a month on Haiku).

### Family features

| Priority | Feature | What it does |
| --- | --- | --- |
| First | Cash floats | "Gave Mom ₹5,000 cash" opens a float that her dictated spends draw down, closing the biggest gap in family records |
| First | Bill ownership | Each recurring bill (electricity, gas, broadband, society maintenance, rent, fees) has a payer and a due date, with alerts when it's missed or jumps in price |
| First | Family deadline calendar | Insurance renewals and premiums, FD maturities, SIP dates, property tax, vehicle insurance and PUC. Each reminder goes to the responsible member |
| Next | Allowances and money requests | Recurring pocket money with an optional budget. "Request ₹2,000 for books" is approved with a prefilled UPI link |
| Next | Domestic staff | Salaries, advances, leave and festival bonuses, mostly paid in cash or by UPI |
| Next | Family portfolio | Net worth and asset allocation per member and for the household |
| Next | Loans and gift ledger | Money lent to relatives and friends, with reminders. Who gave what at weddings and festivals |
| Next | Shared goals and handing a payment over | Goals with each member's contribution. "Ask Dad" on a payment he should explain or approve |
| Later | Medical bills and claims, emergency information | Insurer reimbursement tracked as an obligation. A record of accounts, policies, nominees and document locations, open to every member |
| Later | Tax-relevant family flags | Health premiums paid for parents, rent paid to parents, large gifts. Flagged for a CA because of the income-clubbing rules, never advised on |

**Deferred until the app is shared beyond this household:** scam watch for older members, and a simple large-text mode in Indian languages.

**Out of scope:** quietly monitoring adult members. Every account a member shares is their own choice.

## Agent scope

The agent runs on every new event and once a day. Each run looks at new events, open obligations and active contexts, then does three kinds of thing:

- **Writes freely:** context tags, obligations, reminders and notes about people.
- **Proposes:** money entries, which go through the gate.
- **Sends:** nudges and an evening digest.

Once a week it gives a 2-minute review of what changed, what's due and what needs a decision.

| Priority | Capability |
| --- | --- |
| Core | Capture, nudge, categorize, Splitwise sync and matching, settlements with UPI pay, dictation |
| Core | Refunds: failed payments, cancellations and returns, with follow-up drafts |
| Core | Card bills and due dates; subscription and autopay tracking |
| Core | Budgets of any kind (trip, event, wedding, project, renovation) from bookings and location, with budget burn ("70% spent, 3 days left") |
| Core | Spend analytics: spends apart from obligations, category jumps flagged for review, kudos when spending drops |
| Core | Family loans and running accounts, Splitwise splits with friends |
| Next | Return windows and warranties from invoices; orders charged but not delivered |
| Next | 30-day cash-flow forecast; sinking funds for annual costs; "can I afford X" |
| Next | Cash lent or borrowed outside Splitwise; shared subscriptions |
| Next | Anomalies: duplicate charges, unknown merchants, unusual amounts |
| Investments | Lots and capital gains across brokers, missed SIPs, IPO refunds still blocked, allocation drift |
| CA inputs | AIS cross-check, a year-end data pack for the CA (gains, dividends, TDS, documents). Advance-tax and tax calculations are built but off (`TAX_FEATURES`) |
| Later | Card reward points and expiry, which card to use, annual-fee waiver progress; a receipt vault; insurance and KYC renewals; developer and cloud spend |

**Out of scope:** moving money on its own, placing trades, holding bank credentials, and recommending specific investments.

**Autonomy ladder:** auto-posting starts at confidence 0.97, at least 3 prior confirmations for the merchant, and a ₹5,000 cap. A scope widens after 30 days with under 1% of auto-posts edited. It shuts off automatically if edits exceed 2% in 14 days.

## Feature catalogue

Kairav's full list (2026-12-07). ★ marks his priorities. Each item names the work package that builds it; the phased plan with status per item is the Claude Doc "Money agent: next phases plan" (https://claude.ai/artifact/4Tg7PXfoaGB4yn4htKJJ3S). Every package reads its facts from email, SMS, statements or Splitwise first, gives the agent a read tool for what it stores, asks through cards, and keeps money entries behind the gate.

**The agent itself**

- ★ The agent sees everything the household has: obligations and dues, bills, deadlines, balances (accounts, member dues, cash floats), budgets, holdings and the tax plan, and where each transaction came from (A1).
- ★ App screens for Ask: cited entries you tap to open, follow-up questions, "think harder"; a weekly 2-minute review page: what changed, what's due, what needs a decision (A2).
- ★ Tuning on real data: each card scored useful, wrong or noise, then prompts, thresholds and silencing adjusted (A3).

**Payments that involve more than one member**

- Hand a payment to another member: "Ask Dad" on a payment card puts it on his phone, where he adds context or approves it, for example when you paid on his behalf. Delegation is per payment, never for a period (X1).
- Context across members: a payment alert can reach one member while the order, invoice or booking email reaches another (your card on Dad's Amazon account, and every similar case). Those messages match the same payment, and either member can add context to it (X1).

**Money moving within the family**

- ★ Allowances and money requests: recurring pocket money with an optional budget; "request ₹2,000 for books" is approved with a prefilled UPI link, and the UPI debit closes it (F1).
- ★ Cash tracking: "gave Mom ₹5,000 cash" opens a float that her dictated spends draw down (F2).
- ★ Domestic staff: salaries for cook, driver and help, plus advances, leave and festival bonuses, mostly cash or UPI with nothing else to match against (F2).
- Loans to relatives and friends, with gentle reminders (N1).
- Gift ledger for weddings and festivals: who gave what, so you know what to give back (N1). Every gift says how it was paid: cash moves the member's cash wallet and shows in History; UPI or bank is the payment itself, so it is never counted twice.

**Running the household**

- ★ Who owns each recurring bill (electricity, gas, broadband, society maintenance, rent, school or college fees): payer, due date, alerts when unpaid or when the amount jumps. Bills are found from biller emails and SMS (H1).
- ★ Family deadline calendar: insurance renewals and premiums, FD maturities, SIP dates, property tax, vehicle insurance and PUC, fee deadlines, each sent to the person responsible and addable to the phone calendar (H1).
- Shared goals (a family trip, education, a wedding) showing each member's contribution (N2).

**Protection**

- Medical bills and insurance claims, with the expected insurer reimbursement tracked as money owed (L1).
- Emergency information: which accounts, policies and investments exist, nominees, where the documents are. Open to every member, with no gated access, for transparency within the family (L1).

**Catching problems**

- ★ Failed UPI or card payments where money left but never came back open a refund obligation automatically (C1).
- ★ Duplicate charges, unknown merchants, and charges above your usual for a merchant, as deterministic cards the model only words (C1).
- ★ Subscription creep: free trials about to convert, price hikes, services you've stopped using, and a list of every active autopay mandate (C2).

**After you buy something**

- ★ Return-window and warranty reminders, read from invoice emails and linked to the transaction (C3).
- Orders charged but never delivered (C3).

**Cards**

- ★ Statement and due-date tracking, with a warning before you pay only the minimum (C4).
- Reward points about to expire (C4).

**Planning**

- ★ Budgets for trips, events and any other purpose, with burn rate: "70% spent, 3 days left" (phase 0).
- A 30-day cash-flow forecast from bills, SIPs and subscriptions against your balance (N2).
- Sinking funds for annual costs like insurance, domains and card fees, plus savings goals (N2).

**Analytics** (Kairav 2026-12-14)

- ★ Easy-to-read spending in the app (Spending: this week and month against usual), spends and obligations kept apart.
- ★ A card when a category jumps ("food is 1.8× usual this week"), with See what changed, It's expected, It's an obligation; kudos when a week or month comes in lower or a category is back to usual. Cards come to the member; nothing needs looking up.

**Investments and CA inputs** (tax calculations off behind `TAX_FEATURES`; the inputs keep flowing)

- Missed SIPs, dividends that never arrived, and IPO money still blocked after a non-allotment (N3).
- Advance-tax dates (T1), and mismatches between your ledger and AIS/26AS (N3).
- A filing pack at year end with gains, documents and the AIS reconciliation (T1, N3).

**Out of scope** (Kairav, 2026-12-07): tax-harvesting nudges, no-cost EMI cost and EMI schedules, forex markup after trips, price-drop tracking, and delegating a member's questions for a period.

**People**

- Money lent or borrowed outside Splitwise: "lent 2k cash to X" (N1).
- Shared subscriptions split automatically (C2).
- Gift and occasion budgets (N1).

**Actions it can take, with your approval**

- Drafted refund or dispute emails that open in your mail app, Splitwise reminders and expenses, prefilled UPI links, and phone calendar entries for due dates (N4, H1).
- A weekly 2-minute review: what changed, what's due, and what needs a decision (A2).

## Data model and privacy

The ledger, lots and rules tables from `schema.sql` stay. P0 adds them in one migration:

| Table | Holds |
| --- | --- |
| device | Registered phones, public key, FCM token, last sync |
| contact | Name, phone hash, linked Splitwise user, notes the agent learned |
| contact_vpa | UPI IDs per contact, where each was learned, confirmed flag |
| place | Location clusters with city and label ("home", "campus", "Goa") |
| context, context_member | Trips and events, their people, Splitwise group, budget, reimbursable flag |
| txn_context | Which context a ledger entry belongs to, and who set it (agent or you) |
| booking | Parsed bookings linked to their source email and context |
| obligation | Kind, expected amount and window, counterparty, matcher spec, status, escalation state |
| obligation_match | Which ledger entry or Splitwise item closed which obligation |
| nudge | What was asked, when, your answer, response time (to tune nagging) |
| dictation | Audio reference, transcript, parsed intent, outcome |
| rule_def.lookup | New column: `transaction_date` or `tax_year` |

Household tables, also in migration 001:

| Table | Holds |
| --- | --- |
| household, member | Members, roles (admin or member) |
| member_device | Replaces device: each phone bound to one member |
| account_registry | Each financial account: legal owner, managers, other users, purpose, spend default, visibility, sender IDs and last 4 digits |
| settlement_policy | For each (account, member who uses it): reimburse, allowance or family-covered |
| txn_attribution | For each ledger entry: paid from, spent by, spent for, how each was inferred, who was asked, when they answered |
| Ledger accounts | One family pool, and a balance account for each pair of members ("Due: Kairav to Dad") |

Access is enforced in the database with Postgres row-level security keyed on member and visibility, not only in app code.

**Privacy and security**

- **Redaction on the phone.** Account and card numbers (except the last 4 digits), OTPs and balances are stripped before text leaves the device. Raw text stays on the phone, encrypted.
- **Backend access.** The Cloud Run service accepts only requests signed with a device key, or coming from Cloud Scheduler (plus Google's sign-in redirect, which carries a single-use state). Neon encrypts data at rest. An encrypted nightly pg_dump goes to R2, and your home machine pulls a copy.
- **Contacts.** The app syncs only contacts you link, and stores a phone-number hash rather than the number itself.
- **Location.** Locations are stored as place clusters. Raw coordinates are kept 30 days and then dropped.
- **LLMs.** The LLM sees redacted text only. The one exception is a statement or contract note read for import: account and card numbers are still cut to the last 4, but its balances stay, because the opening-plus-transactions-equals-closing check needs them (Kairav, 2026-12-15). Gmail access is read-only. Mail is triaged on sender and subject; only money mail is fetched in full, and nothing of the rest is stored.
- **Logs.** Every agent action is logged and can be undone.

## Cost estimate

The original estimate was **about $0.25 a month** with Haiku answering agent and chat, or **about $5** with Sonnet. Claude now runs through Bedrock at the same prices, capped at $5 a month there; Vercel is capped at its $5 free credit; Workers AI stays on the free plan (System 1 stops for the day when the quota is used). Everything else stays inside free tiers: Cloud Run, Neon, Cloud Scheduler and R2. GCP Secret Manager stays free by bundling secrets into one secret.

**Assumptions:** 400 transactions a month, 300 parsed emails, 30 minutes of dictation, 100 questions, and one daily agent pass. Prices are list prices as of December 2026, at about ₹85–90 per dollar.

| Item | $/month | Basis |
| --- | --- | --- |
| Cloud Run: API, ingest, /tick | 0 | Request-billed free tier of [180,000 vCPU-seconds, 360,000 GiB-seconds and 2 million requests a month](https://cloud.google.com/run/pricing). Expected use is under a third of that |
| Neon Postgres | 0 | [Free: 1 GB storage and 100 CU-hours per project](https://neon.com/faqs/free-plan-limits-and-quotas). It sleeps after 5 idle minutes, so nothing may poll it |
| Cloud Scheduler | 0 | One /tick job. [3 jobs per billing account are free](https://cloud.google.com/scheduler/pricing) |
| Workers AI: routine model calls, Whisper | 0 | About 1,500 neurons a day against [10,000 free](https://developers.cloudflare.com/workers-ai/platform/pricing/) |
| Claude: agent pass, chat, hard cases | 0.25 to 4.60 | Haiku 5.5 at [$0.10 / $0.50 per million tokens](https://platform.claude.com/docs/en/about-claude/pricing). Sonnet 5.5 at $2 / $10 for better chat answers |
| Cloudflare R2: raw files, backups | 0 | Well inside the free storage tier |
| **Total** | **about 0.25 to 5** |  |

**One-time costs:** none. Google Cloud needs a card on the billing account, so set a budget alert of around ₹100 a month.

**What could raise it:**

- Anything that keeps Neon awake (polling, open connections), which burns its CU-hours. Add an alert on CU-hour use.
- Long chats that pull in a year of transactions.
- A free tier changing its terms. Standard formats and the home backup mean you can move in an afternoon.

## Roadmap, risks and open decisions

| Stage | Builds | Exit gate |
| --- | --- | --- |
| P0 Foundation | Backend, household members and account registry, statement import, Splitwise read sync | One month of ledger matches the bank statement and Splitwise balances |
| P1 Capture and nudge | Android SMS and notification capture, on-device templates, nudges with actions, sync | 2 weeks with at least 95% of debits captured and no duplicates |
| P2 Learning | Confidence gate, merchant memory, LLM fallback, Gmail intake, evening digest | At least 60% auto-posted with under 2% edited |
| P3 People and pay | Contacts and UPI IDs, attribution and routing, family and Splitwise settlements | UPI flow works in each app you use; every Splitwise item matched or explained |
| P4 Context | Dictation, trips and contexts, bookings, refunds, card bills, subscriptions | One real budgeted context (a trip, event, project or renovation) tagged at least 90% correctly, and no refund missed |
| P5 Investments and tax | Lots, multi-broker capital gains, advance tax, filing pack (tax calculations now off behind `TAX_FEATURES`; CA inputs stay on) | Last financial year matches broker P&L to the paisa |
| P6 Accounting export (last stage, or a separate project) | Quarterly Tally export: you approve the account mapping and each voucher batch before import | Tally trial balance matches the checked Beancount books for the quarter |

P0–P5 and the later packages (A1–A3, X1, C1–C4, H1, F1–F2, N1–N4, L1, System 1, spend analytics) are built; the exit gates still need real usage and are logged in docs/PROGRESS.md. Kairav lets Claude build ahead of the gates and merge its own PRs once CI is green. In progress (2026-12-14): family-wide custom categories, A3 tuning on real data, and the backfill run.

Capture and nudges come first because every later feature depends on complete data. Investments and tax come last because statements and your broker already cover them.

**P6 Accounting export** is the last stage, and can be split into a separate project. Every quarter, just before each advance-tax date, a local agent on the home machine converts that quarter's checked Beancount books into Tally XML vouchers.

- **Separate books:** one Tally company per legal owner.
- **Mapping:** you approve it. An LLM proposes how each account maps to a Tally ledger and group, you approve or edit each line, and the approved mapping is saved. A new account always waits for you, never a guess.
- **Booking:** you approve each batch. Plain code turns entries into vouchers using the approved mapping. You review the quarter's batch before anything is imported, and the import is yours to run.
- **Safety:** each voucher carries a stable ID, so re-importing the same quarter creates no duplicates. After import, Tally's trial balance must match the Beancount balances, or the quarter is marked failed.
- **Direction:** Tally is a read-only mirror. Corrections go into the app and flow out next quarter.

**Risks**

- **UPI apps blocking person-to-person payments opened from another app.** Test each app in P3 and keep the fallbacks ready.
- **Phone makers' battery savers killing the notification listener.** Stay passive (no foreground service; the system wakes the SMS receiver, listener and jobs), request the autostart permission, and send a heartbeat to the backend so silence gets noticed.
- **Banks changing SMS formats or moving alerts to app notifications only.** The notification listener and monthly statement reconciliation cover this.
- **Too many nudges.** Measure response time per kind and auto-silence any kind you consistently ignore.
- **Misreading tax law.** Use golden tests, an AIS cross-check, and a yearly CA review of the rule set before filing.

**Decisions taken**

- [x] Backend language: Go (2026-12-02).
- [x] Hosting: Cloud Run (asia-southeast1) + Neon + R2, home machine for backups only.
- [x] Email intake: Gmail API sign-in per mailbox, two-pass money triage (2026-12-05).
- [x] Tax calculations off behind `TAX_FEATURES`; CA inputs stay on (2026-12-14).
- [x] Beancount nightly books check: built.

**Open**

- [ ] Background location (only when an alert arrives; always-on only if trip detection needs it)
