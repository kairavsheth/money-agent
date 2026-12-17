package money.agent.core.api

import kotlinx.serialization.KSerializer
import kotlinx.serialization.json.Json
import money.agent.core.CaptureEvent
import java.io.IOException
import java.net.HttpURLConnection
import java.net.URL
import java.util.Base64

/** A non-2xx answer. [retryable] is true for server trouble and rate limits, false for a bad request. */
class ApiException(val status: Int, val body: String) : IOException("HTTP $status: ${body.take(200)}") {
    val retryable: Boolean get() = status >= 500 || status == 429 || status == 408
    val conflict: Boolean get() = status == 409
    val unauthorized: Boolean get() = status == 401
}

/** Sends one HTTP request. The default uses HttpURLConnection, which exists on Android and the JVM. */
fun interface Transport {
    fun send(method: String, url: String, headers: Map<String, String>, body: ByteArray?): Pair<Int, ByteArray>
}

class UrlConnectionTransport(
    private val timeoutMs: Int = 15_000,
    /** Reading waits longer: the agent's answers (POST /ask) take a model several tool steps. */
    private val readTimeoutMs: Int = 90_000,
) : Transport {
    override fun send(method: String, url: String, headers: Map<String, String>, body: ByteArray?): Pair<Int, ByteArray> {
        val c = URL(url).openConnection() as HttpURLConnection
        try {
            c.requestMethod = method
            c.connectTimeout = timeoutMs
            c.readTimeout = maxOf(timeoutMs, readTimeoutMs)
            c.instanceFollowRedirects = false
            headers.forEach { (k, v) -> c.setRequestProperty(k, v) }
            if (body != null) {
                c.doOutput = true
                c.setFixedLengthStreamingMode(body.size)
                c.outputStream.use { it.write(body) }
            }
            val code = c.responseCode
            val stream = if (code >= 400) c.errorStream else c.inputStream
            return code to (stream?.use { it.readBytes() } ?: ByteArray(0))
        } finally {
            c.disconnect()
        }
    }
}

val ApiJson = Json {
    ignoreUnknownKeys = true
    encodeDefaults = true
    explicitNulls = true
    // A null where a field has a default (Go sends an empty list as null) reads as the default,
    // instead of failing the whole response (app 0.21.1 crashed on a null chips list).
    coerceInputValues = true
}

/**
 * The phone's side of docs/api.md. Every call but [register] is signed with the device key.
 * Calls block; run them off the main thread.
 */
class ApiClient(
    baseUrl: String,
    private val transport: Transport = UrlConnectionTransport(),
    private val nowSeconds: () -> Long = { System.currentTimeMillis() / 1000 },
) {
    private val base = baseUrl.trimEnd('/')

    /** Set after registration. */
    var credentials: Credentials? = null

    data class Credentials(val deviceId: Long, val signer: Signer)

    fun register(req: RegisterRequest): RegisterResponse =
        call("POST", "/devices/register", req, RegisterRequest.serializer(), RegisterResponse.serializer(), signed = false)

    fun postEvents(events: List<CaptureEvent>): EventsResponse {
        require(events.size in 1..MAX_BATCH) { "batch of ${events.size}" }
        return call("POST", "/events", EventsRequest(events), EventsRequest.serializer(), EventsResponse.serializer())
    }

    fun pendingProposals(): ProposalsResponse =
        call("GET", "/proposals?status=pending", null, null, ProposalsResponse.serializer())

    fun templates(): money.agent.core.templates.ServedTemplates =
        call("GET", "/templates", null, null, money.agent.core.templates.ServedTemplates.serializer())

    fun members(): Members = call("GET", "/members", null, null, Members.serializer())

    fun balances(): Balances = call("GET", "/settle/balances", null, null, Balances.serializer())

    /** What money moved between two members was: owed (loan or paying back), support, or not_transfer. */
    fun answerTransfer(transferId: Long, counts: String, note: String = "") {
        send("POST", "/settle/transfers/$transferId", kotlinx.serialization.json.buildJsonObject {
            put("counts", kotlinx.serialization.json.JsonPrimitive(counts))
            if (note.isNotBlank()) put("note", kotlinx.serialization.json.JsonPrimitive(note))
        })
    }

    fun inbox(): Inbox = call("GET", "/inbox", null, null, Inbox.serializer())

    fun contacts(): Contacts = call("GET", "/contacts", null, null, Contacts.serializer())

    fun postContacts(c: List<ContactIn>): Contacts {
        require(c.size in 1..500) { "${c.size} contacts" }
        return call("POST", "/contacts", ContactsRequest(c), ContactsRequest.serializer(), Contacts.serializer())
    }

    // ---- Splitwise linking (Composio-managed OAuth) ----

    /** The member's link, checked with Composio by the server. */
    fun splitwiseLink(): SplitwiseLink = call("GET", "/splitwise/link", null, null, SplitwiseLink.serializer())

    /** Starts a link; open [SplitwiseLink.url] in the browser. */
    fun startSplitwiseLink(): SplitwiseLink = call("POST", "/splitwise/link", null, null, SplitwiseLink.serializer())

    fun unlinkSplitwise(): SplitwiseLink = call("DELETE", "/splitwise/link", null, null, SplitwiseLink.serializer())

    // ---- Gmail: the household's mailboxes and sender rules ----

    fun mailboxes(): Mailboxes = call("GET", "/gmail/mailboxes", null, null, Mailboxes.serializer())

    /** Starts a Google sign-in; open [LinkUrl.url] in the browser. */
    fun startGmailLink(req: GmailLinkRequest): LinkUrl =
        call("POST", "/gmail/link", req, GmailLinkRequest.serializer(), LinkUrl.serializer())

    fun updateMailbox(id: Long, u: MailboxUpdate): Mailbox =
        call("PUT", "/gmail/mailboxes/$id", u, MailboxUpdate.serializer(), Mailbox.serializer())

    fun removeMailbox(id: Long): Mailbox = call("DELETE", "/gmail/mailboxes/$id", null, null, Mailbox.serializer())

    fun senderRules(): SenderRules = call("GET", "/email/senders", null, null, SenderRules.serializer())

    fun putSenderRule(pattern: String, action: String): SenderRule =
        call("PUT", "/email/senders", SenderRuleIn(pattern, action), SenderRuleIn.serializer(), SenderRule.serializer())

    fun deleteSenderRule(id: Long) {
        call<Unit, Unit>("DELETE", "/email/senders/$id", null, null, null)
    }

    // ---- P4 ----

    fun obligations(status: String? = null): Obligations =
        call("GET", "/obligations" + (status?.let { "?status=$it" } ?: ""), null, null, Obligations.serializer())

    fun openObligation(o: NewObligation): Created = call("POST", "/obligations", o, NewObligation.serializer(), Created.serializer())

    fun cancelObligation(id: Long) {
        call<Unit, Unit>("POST", "/obligations/$id/cancel", null, null, null)
    }

    fun contexts(status: String? = null): Contexts =
        call("GET", "/contexts" + (status?.let { "?status=$it" } ?: ""), null, null, Contexts.serializer())

    fun context(id: Long): MoneyContext = call("GET", "/contexts/$id", null, null, MoneyContext.serializer())

    fun createContext(c: NewContext): MoneyContext = call("POST", "/contexts", c, NewContext.serializer(), MoneyContext.serializer())

    /** [action]: confirm | reject | close. */
    fun contextAction(id: Long, action: String): ContextAction {
        require(action in setOf("confirm", "reject", "close"))
        return call("POST", "/contexts/$id/$action", null, null, ContextAction.serializer())
    }

    /** Tags (or, with [belongs] false, untags) entries to a context: the member's own answer. */
    fun tagContext(id: Long, entryIds: List<Long>, belongs: Boolean) {
        call<EntryIds, Unit>(if (belongs) "POST" else "DELETE", "/contexts/$id/tag", EntryIds(entryIds), EntryIds.serializer(), null)
    }

    fun bookings(): Bookings = call("GET", "/bookings", null, null, Bookings.serializer())

    fun dictate(t: DictationText): DictationCard = call("POST", "/dictation", t, DictationText.serializer(), DictationCard.serializer())

    /** Asks the agent; it answers from the household's records with its tools. */
    fun ask(req: AskRequest): AskAnswer = call("POST", "/ask", req, AskRequest.serializer(), AskAnswer.serializer())

    /** The member's investments and tax for [fy] (null: this year). */
    fun investOverview(fy: String? = null): InvestOverview =
        call("GET", "/invest/overview" + (fy?.let { "?fy=$it" } ?: ""), null, null, InvestOverview.serializer())

    /** SIPs, dividends, IPO bids and the AIS check for a financial year. */
    fun investIncome(fy: String? = null): InvestIncome =
        call("GET", "/invest/income" + (fy?.let { "?fy=$it" } ?: ""), null, null, InvestIncome.serializer())

    /** Which side of an AIS difference is right: "ais" or "ours". */
    fun answerAis(id: Long, right: String): String =
        send("POST", "/tax/ais/checks/$id", ApiJson.encodeToJsonElement(AisAnswer.serializer(), AisAnswer(right)))

    /** "SIP stopped": no more instalments are expected. */
    fun stopSip(id: Long): String = send("POST", "/invest/sips/$id/stop", null)

    /** "These facts are right" on an instrument whose tax facts were guessed. */
    fun confirmInstrument(isin: String): String = send("POST", "/invest/instruments/$isin/confirm", null)

    /** Draft tax rules waiting for the admin. */
    fun taxRules(): TaxRules = call("GET", "/tax/rules", null, null, TaxRules.serializer())

    /** The admin approves one draft rule, citing the law it comes from when it has no citation yet. */
    fun approveRule(id: Long, citation: RuleCitation?): String =
        send("POST", "/tax/rules/$id/approve", ApiJson.encodeToJsonElement(RuleApproval.serializer(), RuleApproval(citation)))

    fun rejectRule(id: Long): String = send("POST", "/tax/rules/$id/reject", null)

    /** The capital-gains schedule for [fy] as CSV, for filing. */
    fun filingPackCsv(fy: String): String = send("POST", "/tax/filing-pack?fy=$fy&format=csv", null)

    /** Subscriptions and autopay mandates. */
    fun subscriptions(): SubscriptionList = call("GET", "/subscriptions", null, null, SubscriptionList.serializer())

    fun updateSubscription(id: Long, u: SubscriptionUpdate): SubscriptionUpdated =
        call("PUT", "/subscriptions/$id", u, SubscriptionUpdate.serializer(), SubscriptionUpdated.serializer())

    /** Spending analytics: this week and this month against usual, obligations apart. */
    fun spending(): SpendingReports = call("GET", "/spending", null, null, SpendingReports.serializer())

    /** Count a category (or a whole group like "Expenses:Food") as a spend or an obligation; "" goes back to the default. */
    fun setSpendClass(category: String, cls: String): SpendAck =
        call("POST", "/spending/classes", SpendClassChange(category, cls), SpendClassChange.serializer(), SpendAck.serializer())

    /** "It's expected": no spending-up cards about [group] ("" for all spends) for [days]. */
    fun quietSpending(group: String, days: Int = 30): SpendAck =
        call("POST", "/spending/quiet", SpendQuiet(group, days), SpendQuiet.serializer(), SpendAck.serializer())

    /** Cash-flow forecast for the member's own accounts; [spendPaise] tests "can I afford it?". */
    fun forecast(days: Int = 30, spendPaise: Long? = null, on: String? = null): Forecast {
        val q = buildList {
            add("days=$days")
            if (spendPaise != null && spendPaise > 0) add("spend_paise=$spendPaise")
            if (spendPaise != null && on != null) add("on=$on")
        }.joinToString("&")
        return call("GET", "/forecast?$q", null, null, Forecast.serializer())
    }

    /** Leave one forecast item out (already paid, not due); [always] for one that is never coming. */
    fun skipForecastItem(key: String, always: Boolean = false): Forecast =
        call("POST", "/forecast/skip", ForecastSkip(key, always), ForecastSkip.serializer(), Forecast.serializer())

    /** Savings goals and sinking funds (own and shared). */
    fun goals(): GoalList = call("GET", "/goals", null, null, GoalList.serializer())

    fun addGoal(g: GoalInput): Goal = call("POST", "/goals", g, GoalInput.serializer(), Goal.serializer())

    fun contributeToGoal(id: Long, paise: Long): Goal =
        call("POST", "/goals/$id/contribute", GoalContribution(paise), GoalContribution.serializer(), Goal.serializer())

    /** accept | dismiss | close */
    fun setGoalStatus(id: Long, action: String): Goal = call("POST", "/goals/$id/$action", null, null, Goal.serializer())

    /** Medical bills and health-insurance claims (L1). */
    fun claims(): ClaimList = call("GET", "/medical/claims", null, null, ClaimList.serializer())

    fun addClaim(c: ClaimInput): MedicalClaim = call("POST", "/medical/claims", c, ClaimInput.serializer(), MedicalClaim.serializer())

    fun updateClaim(id: Long, c: ClaimInput): MedicalClaim =
        call("PATCH", "/medical/claims/$id", c, ClaimInput.serializer(), MedicalClaim.serializer())

    /** A hospital payment asked about: claim | cashless | no. */
    fun answerClaim(id: Long, answer: String): MedicalClaim =
        call("POST", "/medical/claims/$id/answer", ClaimAnswer(answer), ClaimAnswer.serializer(), MedicalClaim.serializer())

    /** Who household members are to this member, with nicknames. */
    fun family(): FamilyView = call("GET", "/family", null, null, FamilyView.serializer())

    /** Member id is this member's <relation> ("" removes it); forMemberId (admin) sets someone else's side. */
    fun setRelation(id: Long, r: RelationInput): FamilyView =
        call("PUT", "/family/members/$id/relation", r, RelationInput.serializer(), FamilyView.serializer())

    fun setNicknames(id: Long, names: List<String>): FamilyView =
        call("PUT", "/family/members/$id/nicknames", NicknamesInput(names), NicknamesInput.serializer(), FamilyView.serializer())

    /** The household's emergency list. */
    fun emergency(): EmergencyList = call("GET", "/emergency", null, null, EmergencyList.serializer())

    fun addEmergency(i: EmergencyInput): EmergencyItem =
        call("POST", "/emergency/items", i, EmergencyInput.serializer(), EmergencyItem.serializer())

    fun updateEmergency(id: Long, i: EmergencyInput): EmergencyItem =
        call("PATCH", "/emergency/items/$id", i, EmergencyInput.serializer(), EmergencyItem.serializer())

    fun removeEmergency(id: Long) {
        call<Unit, Unit>("DELETE", "/emergency/items/$id", null, null, null)
    }

    /** Domestic staff: who works for the household, pay, advances, leave. */
    fun staff(): StaffList = call("GET", "/staff?all=1", null, null, StaffList.serializer())

    fun addStaff(s: StaffInput): StaffMember = call("POST", "/staff", s, StaffInput.serializer(), StaffMember.serializer())

    fun updateStaff(id: Long, s: StaffInput): StaffMember = call("PATCH", "/staff/$id", s, StaffInput.serializer(), StaffMember.serializer())

    fun confirmStaff(id: Long, role: String): StaffMember =
        call("POST", "/staff/$id/confirm", StaffConfirm(role), StaffConfirm.serializer(), StaffMember.serializer())

    fun dismissStaff(id: Long): StaffMember = call("POST", "/staff/$id/dismiss", null, null, StaffMember.serializer())

    /** Loans and gifts with people outside the household. */
    fun peopleLedger(): PeopleLedger = call("GET", "/people/ledger", null, null, PeopleLedger.serializer())

    fun recordLoan(l: NewLoan): LedgerEvent = call("POST", "/people/loans", l, NewLoan.serializer(), LedgerEvent.serializer())

    fun forgiveLoan(f: ForgiveLoan): LedgerEvent = call("POST", "/people/forgive", f, ForgiveLoan.serializer(), LedgerEvent.serializer())

    fun addGift(g: NewGift): LedgerEvent = call("POST", "/people/gifts", g, NewGift.serializer(), LedgerEvent.serializer())

    /** Payments that may be a gift: the right way, the amount when given, near the date, the person's first. */
    fun giftMatches(direction: String, amountPaise: Long, person: String): GiftMatches {
        val q = buildList {
            add("direction=$direction")
            if (amountPaise > 0) add("amount_paise=$amountPaise")
            if (person.isNotBlank()) add("person=" + java.net.URLEncoder.encode(person.trim(), "UTF-8").replace("+", "%20"))
        }.joinToString("&")
        return call("GET", "/people/gifts/matches?$q", null, null, GiftMatches.serializer())
    }

    fun deleteGift(id: Long) {
        call<Unit, Unit>("DELETE", "/people/gifts/$id", null, null, null)
    }

    /** The weekly two-minute review. */
    fun weekReview(): WeekReview = call("GET", "/review/week", null, null, WeekReview.serializer())

    /** A Coming up row's detail, by its [DueItem.ref]. */
    fun dueDetail(ref: String): DueDetail = call("GET", "/due/$ref", null, null, DueDetail.serializer())

    /** A broker funds account line by line (a funds card's "See the lines"). */
    fun fundsView(registryId: Long): FundsView = call("GET", "/funds/$registryId", null, null, FundsView.serializer())

    /** Audio dictation (the server transcribes it); [transcript] is the phone's own reading, if any. */
    fun dictateAudio(clientId: String, recordedAt: String, audio: ByteArray, mime: String, transcript: String? = null): DictationCard {
        val m = Multipart().field("client_id", clientId).field("recorded_at", recordedAt)
        transcript?.takeIf { it.isNotBlank() }?.let { m.field("transcript", it) }
        m.file("audio", "dictation.m4a", mime, audio)
        val body = m.build()
        val headers = mapOf("Accept" to "application/json", "Content-Type" to m.contentType) + signedHeaders("POST", "/dictation", body)
        val (code, res) = transport.send("POST", "$base/dictation", headers, body)
        if (code !in 200..299) throw ApiException(code, res.toString(Charsets.UTF_8))
        return ApiJson.decodeFromString(DictationCard.serializer(), res.toString(Charsets.UTF_8))
    }

    fun dictation(id: Long): DictationCard = call("GET", "/dictation/$id", null, null, DictationCard.serializer())

    fun confirmDictation(id: Long, c: DictationConfirm): DictationCard =
        call("POST", "/dictation/$id/confirm", c, DictationConfirm.serializer(), DictationCard.serializer())

    fun floats(): Floats = call("GET", "/floats", null, null, Floats.serializer())

    fun giveFloat(f: NewFloat): CashFloat = call("POST", "/floats", f, NewFloat.serializer(), CashFloat.serializer())

    fun closeFloat(id: Long, c: CloseFloat): CashFloat = call("POST", "/floats/$id/close", c, CloseFloat.serializer(), CashFloat.serializer())

    fun allowances(): PocketMoneys = call("GET", "/allowances", null, null, PocketMoneys.serializer())

    fun createAllowance(a: NewAllowance): PocketMoney = call("POST", "/allowances", a, NewAllowance.serializer(), PocketMoney.serializer())

    fun patchAllowance(id: Long, p: AllowancePatch): PocketMoney =
        call("PATCH", "/allowances/$id", p, AllowancePatch.serializer(), PocketMoney.serializer())

    fun moneyRequests(): MoneyRequests = call("GET", "/money-requests", null, null, MoneyRequests.serializer())

    fun requestMoney(r: NewMoneyRequest): MoneyRequest = call("POST", "/money-requests", r, NewMoneyRequest.serializer(), MoneyRequest.serializer())

    fun withdrawRequest(id: Long): MoneyRequest = call("POST", "/money-requests/$id/cancel", null, null, MoneyRequest.serializer())

    fun bills(): Bills = call("GET", "/bills", null, null, Bills.serializer())

    fun createBill(b: NewBill): Bill = call("POST", "/bills", b, NewBill.serializer(), Bill.serializer())

    fun deadlines(): Deadlines = call("GET", "/deadlines", null, null, Deadlines.serializer())

    fun createDeadline(d: NewDeadline): Deadline = call("POST", "/deadlines", d, NewDeadline.serializer(), Deadline.serializer())

    fun categories(): Categories = call("GET", "/categories", null, null, Categories.serializer())

    fun manageCategories(): CategoriesManage = call("GET", "/categories/manage", null, null, CategoriesManage.serializer())

    fun addCategory(c: NewCategory): CategoryAck = call("POST", "/categories", c, NewCategory.serializer(), CategoryAck.serializer())

    fun renameCategory(id: Long, r: CategoryRename): CategoryAck =
        call("POST", "/categories/$id/rename", r, CategoryRename.serializer(), CategoryAck.serializer())

    fun hideCategory(id: Long, hide: Boolean): CategoryAck =
        call<Unit, CategoryAck>("POST", "/categories/$id/" + if (hide) "hide" else "show", null, null, CategoryAck.serializer())

    fun mergeCategory(id: Long, into: Long): CategoryAck =
        call("POST", "/categories/$id/merge", CategoryMerge(into), CategoryMerge.serializer(), CategoryAck.serializer())

    fun renameGroup(g: GroupChange): CategoryAck = call("POST", "/categories/groups/rename", g, GroupChange.serializer(), CategoryAck.serializer())

    fun hideGroup(group: String, hide: Boolean): CategoryAck =
        call("POST", "/categories/groups/" + if (hide) "hide" else "show", GroupChange(group), GroupChange.serializer(), CategoryAck.serializer())

    fun answer(a: Answer): AnswerResponse =
        call("POST", "/answers", a, Answer.serializer(), AnswerResponse.serializer())

    fun heartbeat(h: Heartbeat) {
        call<Heartbeat, Unit>("POST", "/heartbeat", h, Heartbeat.serializer(), null)
    }

    fun home(): Home = call("GET", "/home", null, null, Home.serializer())

    /** One payment as an editable card (to change it after it was filed). */
    fun proposalCard(id: Long): CardTxn = call("GET", "/proposals/$id/card", null, null, CardTxn.serializer())

    /** A reply in words to a payment's card: the server reads it and files it when it can. */
    fun replyToCard(id: Long, text: String): CardReply =
        call("POST", "/proposals/$id/reply", ReplyText(text), ReplyText.serializer(), CardReply.serializer())

    /** A reply in words on top of what was tapped: comes back filed, or with the next question. */
    fun replyToCard(id: Long, text: String, fills: Map<String, String>): CardReply =
        call("POST", "/proposals/$id/reply", ReplyWithFills(text, fills), ReplyWithFills.serializer(), CardReply.serializer())

    /** A reply in words to an account's card: whose it is, a name for it, or "not ours". */
    fun replyToAccount(id: Long, text: String): CardReply =
        call("POST", "/accounts/$id/reply", ReplyText(text), ReplyText.serializer(), CardReply.serializer())

    /** A reply in words to any card that takes one ([HomeCard.reply]). */
    fun replyTo(target: CardReplyTarget, text: String, remember: Boolean = false): CardReply {
        // Only a reply that offers the box sends "remember": other targets refuse unknown fields.
        val body = if (target.remember != null) ApiJson.encodeToJsonElement(ReplyRemember.serializer(), ReplyRemember(text, remember))
        else ApiJson.encodeToJsonElement(ReplyText.serializer(), ReplyText(text))
        return ApiJson.decodeFromString(CardReply.serializer(), send(target.method, target.path, body))
    }

    fun accounts(): RegistryAccounts = call("GET", "/accounts", null, null, RegistryAccounts.serializer())

    fun createAccount(a: NewAccount): RegistryAccount = call("POST", "/accounts", a, NewAccount.serializer(), RegistryAccount.serializer())

    fun updateAccount(id: Long, p: AccountPatch): RegistryAccount =
        call("PATCH", "/accounts/$id", p, AccountPatch.serializer(), RegistryAccount.serializer())

    /** "Not ours": its new payments are ignored; its history stays. */
    fun removeAccount(id: Long) {
        call<Unit, Unit>("DELETE", "/accounts/$id", null, null, null)
    }

    /** Undo for removeAccount. */
    fun restoreAccount(id: Long): RegistryAccount =
        call<Unit, RegistryAccount>("POST", "/accounts/$id/restore", null, null, RegistryAccount.serializer())

    /** My details: only which are set, never the values. */
    fun details(): DetailsView = call("GET", "/me/details", null, null, DetailsView.serializer())

    fun saveDetails(u: DetailsUpdate): DetailsView =
        call("PUT", "/me/details", u, DetailsUpdate.serializer(), DetailsView.serializer())

    /** Forget one remembered statement password. */
    fun forgetPassword(id: Long): DetailsView = call("DELETE", "/me/passwords/$id", null, null, DetailsView.serializer())

    /** Admin: add (id null) or change an account holder who doesn't use the app. */
    fun saveHolder(id: Long?, u: HolderUpdate): DetailsView =
        call(if (id == null) "POST" else "PUT", if (id == null) "/household/holders" else "/household/holders/$id", u, HolderUpdate.serializer(), DetailsView.serializer())

    fun deleteHolder(id: Long): DetailsView = call("DELETE", "/household/holders/$id", null, null, DetailsView.serializer())

    fun telemetry(): TelemetryConfig = call("GET", "/telemetry", null, null, TelemetryConfig.serializer())

    fun sourcesHealth(): SourcesHealth = call("GET", "/sources/health", null, null, SourcesHealth.serializer())

    fun backfill(): BackfillStatus = call("GET", "/backfill", null, null, BackfillStatus.serializer())

    fun startBackfill(since: String): BackfillStatus =
        call("POST", "/backfill", StartBackfill(since), StartBackfill.serializer(), BackfillStatus.serializer())

    fun reportBackfill(runId: Long, r: BackfillReport) {
        call<BackfillReport, Unit>("POST", "/backfill/$runId/device", r, BackfillReport.serializer(), null)
    }

    /**
     * One page of History; [kind]: spend | income | transfer | split; [cursor]: the last page's next_cursor;
     * [family]: everyone's payments, not only the member's.
     */
    fun timeline(query: String? = null, contextId: Long? = null, kind: String? = null, cursor: String? = null, limit: Int? = null, family: Boolean = false): Timeline {
        val params = buildList {
            query?.trim()?.takeIf { it.isNotEmpty() }?.let { add("q=" + java.net.URLEncoder.encode(it, "UTF-8").replace("+", "%20")) }
            contextId?.let { add("context_id=$it") }
            kind?.let { add("kind=$it") }
            cursor?.let { add("cursor=" + java.net.URLEncoder.encode(it, "UTF-8")) }
            limit?.let { add("limit=$it") }
            if (family) add("family=1")
        }
        val path = "/timeline" + if (params.isEmpty()) "" else "?" + params.joinToString("&")
        return call("GET", path, null, null, Timeline.serializer())
    }

    /** What the member did with their cards, queued on the phone (POST /cards/events). */
    fun cardEvents(events: List<CardEvent>): CardEventsResult =
        call("POST", "/cards/events", CardEvents(events), CardEvents.serializer(), CardEventsResult.serializer())

    /** Everything a posted transaction was read from (History rows carry the entry id). */
    fun txnSources(entryId: Long): TxnSources = call("GET", "/txn/$entryId/sources", null, null, TxnSources.serializer())

    /** The same for a proposal (a card), pending or posted. */
    fun proposalSources(proposalId: Long): TxnSources =
        call("GET", "/proposals/$proposalId/sources", null, null, TxnSources.serializer())

    /** A transaction as one page of blocks, in the order the server picked: by entry, or by proposal. */
    fun txnPage(entryId: Long?, proposalId: Long?): TxnPage =
        if (entryId != null) call("GET", "/txn/$entryId/page", null, null, TxnPage.serializer())
        else call("GET", "/proposals/${proposalId ?: error("nothing to open")}/page", null, null, TxnPage.serializer())

    /** Comments on a posted transaction (any entry of its History row), oldest first. */
    fun txnComments(entryId: Long): TxnComments = call("GET", "/txn/$entryId/comments", null, null, TxnComments.serializer())

    /** Comments on a card's payment, filed or not. */
    fun proposalComments(proposalId: Long): TxnComments =
        call("GET", "/proposals/$proposalId/comments", null, null, TxnComments.serializer())

    /** Adds a comment: on the entry when [entryId] is given, else on the proposal. */
    fun addComment(entryId: Long?, proposalId: Long?, text: String): TxnComment {
        val path = if (entryId != null) "/txn/$entryId/comments" else "/proposals/${proposalId ?: error("nothing to comment on")}/comments"
        return call("POST", path, CommentText(text), CommentText.serializer(), TxnComment.serializer())
    }

    /** Who can be asked about a payment, and who was. */
    fun asks(proposalId: Long): AskMembers = call("GET", "/proposals/$proposalId/asks", null, null, AskMembers.serializer())

    /** "Ask Dad": the member gets this payment as a card to file or explain. */
    fun askMember(proposalId: Long, memberId: Long, text: String = ""): AskMembers =
        call("POST", "/proposals/$proposalId/ask", AskMemberRequest(memberId, text), AskMemberRequest.serializer(), AskMembers.serializer())

    fun deleteComment(id: Long) {
        call<Unit, Unit>("DELETE", "/comments/$id", null, null, null)
    }

    /** A posted transaction's detail, with what can be changed on it outside a card. */
    fun txnView(entryId: Long): TxnView = call("GET", "/txn/$entryId", null, null, TxnView.serializer())

    /** Files a Splitwise share someone else paid under an expense category. */
    fun setTxnCategory(entryId: Long, category: String): CategorySet =
        call("POST", "/txn/$entryId/category", CategoryChoice(category), CategoryChoice.serializer(), CategorySet.serializer())

    /** Whether a Splitwise expense matches this payment, the draft to add, and Splitwise items near it. */
    fun splitState(entryId: Long): SplitState = call("GET", "/txn/$entryId/splitwise", null, null, SplitState.serializer())

    /** Adds the payment's split to Splitwise as the draft shows it (the member's tap is the confirmation). */
    fun splitAdd(entryId: Long) {
        send("POST", "/txn/$entryId/splitwise/add", null)
    }

    /** Matches the payment to a Splitwise item near it. */
    fun splitMatch(entryId: Long, linkId: Long) {
        send("POST", "/txn/$entryId/splitwise/match", ApiJson.encodeToJsonElement(SplitMatch.serializer(), SplitMatch(linkId)))
    }

    /** The payment isn't split after all. */
    fun splitNotSplit(entryId: Long) {
        send("POST", "/txn/$entryId/splitwise/not-split", null)
    }

    /** The phone's location fixes; the backend keeps places, and raw fixes only 30 days. */
    fun postLocations(fixes: List<money.agent.core.LocationFix>): LocationsStored =
        call("POST", "/locations", LocationBatch(fixes), LocationBatch.serializer(), LocationsStored.serializer())

    /**
     * Runs a card's "call" action: [method] [path] with [body], signed like any other request. Only
     * paths on this server are allowed. Returns the response body.
     */
    fun send(method: String, path: String, body: kotlinx.serialization.json.JsonElement?): String {
        require(path.startsWith("/") && !path.startsWith("//")) { "not a path on this server: $path" }
        require(method in setOf("GET", "POST", "PUT", "PATCH", "DELETE")) { "unsupported method $method" }
        val bytes = body?.let { ApiJson.encodeToString(kotlinx.serialization.json.JsonElement.serializer(), it).toByteArray(Charsets.UTF_8) }
        val headers = buildMap {
            put("Accept", "application/json")
            if (bytes != null) put("Content-Type", "application/json")
            putAll(signedHeaders(method, path, bytes ?: ByteArray(0)))
        }
        val (code, res) = transport.send(method, base + path, headers, bytes)
        if (code !in 200..299) throw ApiException(code, res.toString(Charsets.UTF_8))
        return res.toString(Charsets.UTF_8)
    }

    /** A signed POST of raw JSON, for endpoints the phone has no typed call for yet. Returns the body. */
    fun postJson(path: String, json: String): String {
        val body = json.toByteArray(Charsets.UTF_8)
        val headers = mapOf("Accept" to "application/json", "Content-Type" to "application/json") + signedHeaders("POST", path, body)
        val (code, res) = transport.send("POST", base + path, headers, body)
        if (code !in 200..299) throw ApiException(code, res.toString(Charsets.UTF_8))
        return res.toString(Charsets.UTF_8)
    }

    /** Headers for a signed request; public so tests and other callers can check the exact bytes. */
    fun signedHeaders(method: String, pathAndQuery: String, body: ByteArray): Map<String, String> {
        val c = credentials ?: throw IllegalStateException("device not registered")
        val ts = nowSeconds()
        val sig = c.signer.sign(Signing.signingString(method, pathAndQuery, ts, body).toByteArray(Charsets.UTF_8))
        return mapOf(
            "X-Device-Id" to c.deviceId.toString(),
            "X-Timestamp" to ts.toString(),
            "X-Signature" to Base64.getEncoder().encodeToString(sig),
        )
    }

    private fun <Req, Res> call(
        method: String,
        pathAndQuery: String,
        req: Req?,
        reqSer: KSerializer<Req>?,
        resSer: KSerializer<Res>?,
        signed: Boolean = true,
    ): Res {
        val body = if (req != null && reqSer != null) ApiJson.encodeToString(reqSer, req).toByteArray(Charsets.UTF_8) else null
        val headers = buildMap {
            put("Accept", "application/json")
            if (body != null) put("Content-Type", "application/json")
            if (signed) putAll(signedHeaders(method, pathAndQuery, body ?: ByteArray(0)))
        }
        val (code, resBody) = transport.send(method, base + pathAndQuery, headers, body)
        if (code !in 200..299) throw ApiException(code, resBody.toString(Charsets.UTF_8))
        @Suppress("UNCHECKED_CAST")
        if (resSer == null) return Unit as Res
        return ApiJson.decodeFromString(resSer, resBody.toString(Charsets.UTF_8))
    }

    companion object {
        const val MAX_BATCH = 200
    }
}
