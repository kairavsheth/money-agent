package money.agent.app.ui

import android.app.Application
import android.os.Build
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import money.agent.app.data.AnswerDao
import money.agent.app.data.CaptureDao
import money.agent.app.data.Settings
import money.agent.app.security.DeviceKey
import money.agent.app.sync.SyncEngine
import money.agent.app.sync.SyncScheduler
import money.agent.app.update.Updater
import money.agent.core.QuietHours
import money.agent.core.api.SpendingReports
import money.agent.core.api.Answer
import money.agent.core.api.Balances
import money.agent.core.api.Contact
import money.agent.core.api.ForgiveLoan
import money.agent.core.api.LedgerPerson
import money.agent.core.api.GiftMatch
import money.agent.core.api.NewGift
import money.agent.core.api.NewLoan
import money.agent.core.api.ContactIn
import money.agent.core.api.InboxItem
import money.agent.core.api.Members
import money.agent.core.api.GmailLinkRequest
import money.agent.core.api.Mailbox
import money.agent.core.api.MailboxUpdate
import money.agent.core.api.SenderRule
import money.agent.core.api.SplitwiseLink
import money.agent.core.people.Phones
import money.agent.core.people.Upi
import money.agent.core.api.ApiClient
import money.agent.core.api.ApiException
import money.agent.core.api.ApiJson
import money.agent.core.Money
import money.agent.core.api.AskAnswer
import money.agent.core.api.AskRequest
import money.agent.core.api.WeekReview
import money.agent.core.api.SubscriptionList
import money.agent.core.api.StaffInput
import money.agent.core.api.CardReply
import money.agent.core.api.CardReplyTarget
import money.agent.core.api.StaffList
import money.agent.core.api.Forecast
import money.agent.core.api.GoalInput
import money.agent.core.api.GoalList
import money.agent.core.api.SubscriptionUpdate
import money.agent.core.api.Proposal
import money.agent.core.api.RegisterRequest
import money.agent.core.api.Bill
import money.agent.core.api.Booking
import money.agent.core.api.PocketMoney
import money.agent.core.api.AllowancePatch
import money.agent.core.api.CashFloat
import money.agent.core.api.CloseFloat
import money.agent.core.api.Deadline
import money.agent.core.api.DictationCard
import money.agent.core.api.DictationConfirm
import money.agent.core.api.DictationText
import money.agent.core.api.MoneyContext
import money.agent.core.api.NewBill
import money.agent.core.api.NewContext
import money.agent.core.api.NewDeadline
import money.agent.core.api.MoneyRequest
import money.agent.core.api.NewAllowance
import money.agent.core.api.NewFloat
import money.agent.core.api.NewMoneyRequest
import money.agent.core.api.NewObligation
import money.agent.core.api.Obligation
import money.agent.core.api.CardAction
import money.agent.core.api.Home
import money.agent.core.api.HomeCard
import money.agent.core.api.BackfillStatus
import money.agent.core.api.DetailsUpdate
import money.agent.core.api.DetailsView
import money.agent.core.api.SourcesHealth
import money.agent.app.sync.BackfillProgress
import money.agent.core.api.TimelineRow
import money.agent.core.api.CardTxn
import money.agent.core.api.RegistryAccount
import money.agent.core.api.NewAccount
import money.agent.core.api.AccountPatch
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonPrimitive
import java.io.File
import java.io.IOException
import java.time.OffsetDateTime
import java.time.format.DateTimeFormatter
import java.time.temporal.ChronoUnit
import java.util.UUID
import java.util.Base64
import javax.inject.Inject

@HiltViewModel
class MainViewModel @Inject constructor(
    private val app: Application,
    val settings: Settings,
    captures: CaptureDao,
    answers: AnswerDao,
    private val cardLog: money.agent.app.data.CardEventDao,
    private val screenCache: money.agent.app.data.ScreenCacheDao,
    private val engine: SyncEngine,
    val updater: Updater,
) : AndroidViewModel(app) {
    val recent = captures.recent(50).stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), emptyList())
    val pendingEvents = captures.pendingCount().stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), 0)
    val pendingAnswers = answers.pendingCount().stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), 0)
    val answerError = answers.lastError().stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), null)

    val busy = MutableStateFlow(false)
    val message = MutableStateFlow<String?>(null)
    private val _proposals = MutableStateFlow<List<Proposal>>(emptyList())
    val proposals: StateFlow<List<Proposal>> = _proposals

    fun register(serverUrl: String, inviteCode: String, label: String) = work {
        val url = serverUrl.trim().trimEnd('/')
        require(url.startsWith("https://")) { "The server address must start with https://" }
        val pub = DeviceKey.create()
        val res = ApiClient(url).register(
            RegisterRequest(
                inviteCode = inviteCode.trim().uppercase(),
                publicKey = Base64.getEncoder().encodeToString(DeviceKey.publicKeyBytes(pub)),
                keyAlg = "p256",
                label = label.ifBlank { Build.MODEL },
            ),
        )
        settings.saveRegistration(Settings.Registration(url, res.deviceId, res.memberId, res.householdId))
        SyncScheduler.schedulePeriodic(app)
        engine.refreshTemplates()
        "Registered as device ${res.deviceId}"
    }

    fun checkForUpdate() {
        val url = settings.registration.value?.serverUrl ?: return
        viewModelScope.launch { updater.check(url) }
    }

    fun installUpdate(release: Updater.Release) {
        val url = settings.registration.value?.serverUrl ?: return
        viewModelScope.launch { updater.downloadAndInstall(url, release) }
    }

    /** "This needs a newer app" → Update: checks for a release and installs it when it can (else the update bar asks). */
    fun updateNow() {
        val url = settings.registration.value?.serverUrl ?: return
        viewModelScope.launch {
            updater.check(url)
            val s = updater.state.value
            if (s is money.agent.app.update.Updater.State.Available && updater.canInstall()) updater.downloadAndInstall(url, s.release)
        }
    }

    fun syncNow() = work {
        when (engine.sync()) {
            SyncEngine.Outcome.DONE -> { engine.refreshTemplates(); refreshProposalsInner(); "Up to date" }
            SyncEngine.Outcome.RETRY -> "Couldn't reach the server: ${settings.lastSyncError}"
            SyncEngine.Outcome.AUTH_FAILED -> "The server no longer knows this phone. Register it again."
            SyncEngine.Outcome.NOT_REGISTERED -> "Register this phone first"
        }
    }

    fun refreshProposals() = work { refreshProposalsInner(); null }

    private fun refreshProposalsInner() {
        engine.api()?.let { _proposals.value = it.pendingProposals().proposals }
    }

    fun answer(p: Proposal, action: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        try {
            api.answer(Answer(p.id, action))
        } catch (e: ApiException) {
            if (!e.conflict) throw e
        }
        refreshProposalsInner()
        null
    }

    // ---- People: balances, settle-ups, contacts (P3) ----

    data class People(
        val members: Members? = null,
        val balances: Balances? = null,
        val inbox: List<InboxItem> = emptyList(),
        val contacts: List<Contact> = emptyList(),
        /** Null: unknown (not loaded, or the server has no Splitwise linking set up). */
        val splitwise: SplitwiseLink? = null,
        /** Loans and gifts with people outside the household. */
        val ledger: List<LedgerPerson> = emptyList(),
    ) {
        fun name(id: Long): String = when (id) {
            0L -> "Family pool"
            members?.me -> "You"
            else -> members?.members?.firstOrNull { it.id == id }?.displayName ?: "Member $id"
        }
    }

    private val _people = MutableStateFlow(People(members = settings.members))
    val people: StateFlow<People> = _people

    fun refreshPeople() = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val members = api.members().also { settings.members = it }
        // The status check also finishes a link the member just allowed in the browser.
        val sw = runCatching { api.splitwiseLink() }.getOrNull()
        val ledger = runCatching { api.peopleLedger().people }.getOrDefault(emptyList())
        _people.value = People(members, api.balances(), api.inbox().items.filter { it.kind in PEOPLE_KINDS }, api.contacts().contacts, sw, ledger)
        null
    }

    /** Answers what a transfer between members was, then reloads the balances. */
    fun answerTransfer(transferId: Long, counts: String, note: String = "") = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.answerTransfer(transferId, counts, note)
        _people.value = _people.value.copy(balances = api.balances())
        refreshHome()
        when (counts) {
            "owed", "loan", "paying_back" -> "Counted in who owes whom"
            "family" -> "Counted as family money"
            "not_transfer" -> "Undone: both payments will be asked about"
            else -> "Noted: nobody owes it"
        }
    }

    private fun reloadLedger(api: money.agent.core.api.ApiClient) {
        _people.value = _people.value.copy(ledger = api.peopleLedger().people)
    }

    /** A loan or repayment in cash, or one from before the app. */
    fun recordLoan(l: NewLoan) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.recordLoan(l)
        reloadLedger(api)
        "Recorded"
    }

    /** Lets what is left of a person's loans go (counted as a gift). */
    fun forgiveLoan(person: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.forgiveLoan(ForgiveLoan(person))
        reloadLedger(api)
        "Let go: counted as a gift to $person"
    }

    fun addGift(g: NewGift) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.addGift(g)
        reloadLedger(api)
        when {
            g.how == "cash" -> "Recorded from your cash: it shows in History"
            g.proposalId != null -> "Filed that payment as the gift"
            g.how == "bank" -> "Noted. The payment becomes this gift when it shows up"
            else -> "Gift noted"
        }
    }

    /** Payments that may be the gift being added, handed to [onReady] on the main thread. */
    fun giftMatches(direction: String, amountPaise: Long, person: String, onReady: (List<GiftMatch>) -> Unit) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val list = api.giftMatches(direction, amountPaise, person).matches
        withContext(Dispatchers.Main) { onReady(list) }
        null
    }

    fun deleteGift(id: Long) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.deleteGift(id)
        reloadLedger(api)
        "Deleted"
    }

    /** Starts linking the member's own Splitwise and opens Composio's consent page in the browser. */
    fun linkSplitwise(open: (String) -> Boolean) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val st = api.startSplitwiseLink()
        _people.value = _people.value.copy(splitwise = st)
        val url = st.url ?: return@work "No link came back; try again"
        val opened = withContext(Dispatchers.Main) { open(url) }
        if (opened) "Sign in to Splitwise and allow access, then come back here" else "No browser to open the link"
    }

    /** Stops syncing the member's Splitwise; what was synced stays. */
    fun unlinkSplitwise() = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _people.value = _people.value.copy(splitwise = api.unlinkSplitwise())
        "Splitwise unlinked"
    }

    // ---- Backfill: read every source back to a date ----

    private val _backfill = MutableStateFlow<BackfillStatus?>(null)
    val backfill: StateFlow<BackfillStatus?> = _backfill

    /** The household's latest run; this phone starts its own SMS read-back if it hasn't yet. */
    fun refreshBackfill() = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val st = api.backfill()
        _backfill.value = st
        st.run?.let { if (it.id > settings.backfillDoneRun) BackfillProgress.start(app, it.id, it.since) }
        null
    }

    fun startBackfill(since: java.time.LocalDate) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val st = api.startBackfill(since.toString())
        _backfill.value = st
        st.run?.let { BackfillProgress.start(app, it.id, it.since) }
        "Reading everything back to $since. Mail is read a batch every 15 minutes, so a long look back takes a while."
    }

    // ---- Sources health: which source is reading for each member ----

    private val _sourcesHealth = MutableStateFlow<SourcesHealth?>(null)
    val sourcesHealth: StateFlow<SourcesHealth?> = _sourcesHealth

    /** Opening the page and "Check again" first report this phone's version and permissions, then read. */
    fun refreshSourcesHealth() = work {
        val api = engine.api() ?: return@work "Register this phone first"
        runCatching { money.agent.app.sync.PhoneReport.send(app, api) }
        _sourcesHealth.value = api.sourcesHealth()
        null
    }

    /** On app open and resume: tell the server this phone's version and permissions if they changed. */
    fun reportPhone() {
        if (settings.registration.value != null) money.agent.app.sync.SyncScheduler.reportSoon(app)
    }

    // ---- My details: write-only, for statement passwords ----

    private val _details = MutableStateFlow<DetailsView?>(null)
    val details: StateFlow<DetailsView?> = _details

    fun refreshDetails() = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _details.value = api.details()
        null
    }

    /** Returns through [done] whether it saved, so the screen can wipe what was typed. */
    fun saveDetails(u: DetailsUpdate, done: (Boolean) -> Unit) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _details.value = api.saveDetails(u)
        withContext(Dispatchers.Main) { done(true) }
        "Saved. Locked statements are tried again within 15 minutes."
    }

    fun forgetPassword(id: Long) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _details.value = api.forgetPassword(id)
        "Forgotten"
    }

    /** Admin: add or change an account holder who doesn't use the app (an HUF). */
    fun saveHolder(id: Long?, u: money.agent.core.api.HolderUpdate, done: (Boolean) -> Unit) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _details.value = api.saveHolder(id, u)
        withContext(Dispatchers.Main) { done(true) }
        "Saved. Locked statements are tried again within 15 minutes."
    }

    fun deleteHolder(id: Long) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _details.value = api.deleteHolder(id)
        "Removed"
    }

    // ---- The family's categories (one list for every member; backend/categories) ----

    private val _managed = MutableStateFlow<money.agent.core.api.CategoriesManage?>(null)
    val managedCategories: StateFlow<money.agent.core.api.CategoriesManage?> = _managed

    fun refreshManagedCategories() = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _managed.value = api.manageCategories()
        null
    }

    /** Runs one change, then reloads the list and every picker's categories. */
    private fun categoryChange(change: (money.agent.core.api.ApiClient) -> money.agent.core.api.CategoryAck) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val ack = change(api)
        _managed.value = api.manageCategories()
        runCatching { api.categories() }.getOrNull()?.let { settings.categories = it }
        ack.done ?: "Saved"
    }

    fun addCategory(kind: String, parent: String, name: String, cls: String) =
        categoryChange { it.addCategory(money.agent.core.api.NewCategory(kind, parent, name, cls)) }

    fun renameCategory(id: Long, parent: String, name: String) =
        categoryChange { it.renameCategory(id, money.agent.core.api.CategoryRename(parent, name)) }

    fun hideCategory(id: Long, hide: Boolean) = categoryChange { it.hideCategory(id, hide) }

    fun mergeCategory(id: Long, into: Long) = categoryChange { it.mergeCategory(id, into) }

    fun renameGroup(group: String, parent: String, name: String) =
        categoryChange { it.renameGroup(money.agent.core.api.GroupChange(group, parent, name)) }

    fun hideGroup(group: String, hide: Boolean) = categoryChange { it.hideGroup(group, hide) }

    fun setCategoryClass(category: String, cls: String) = categoryChange {
        it.setSpendClass(category, cls)
        money.agent.core.api.CategoryAck(if (cls == "obligation") "${shortCategory(category)} now counts as an obligation" else "${shortCategory(category)} now counts as a spend")
    }

    // ---- Family info: medical claims and the emergency list (open to every member) ----

    private val _claims = MutableStateFlow<money.agent.core.api.ClaimList?>(null)
    val claims: StateFlow<money.agent.core.api.ClaimList?> = _claims
    private val _emergency = MutableStateFlow<money.agent.core.api.EmergencyList?>(null)
    val emergency: StateFlow<money.agent.core.api.EmergencyList?> = _emergency

    private val _family = MutableStateFlow<money.agent.core.api.FamilyView?>(null)
    val family: StateFlow<money.agent.core.api.FamilyView?> = _family

    fun refreshFamilyInfo() = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _family.value = api.family()
        _claims.value = api.claims()
        _emergency.value = api.emergency()
        null
    }

    fun addClaim(c: money.agent.core.api.ClaimInput) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.addClaim(c)
        _claims.value = api.claims()
        "Added. I'll follow it from the insurer's messages."
    }

    fun updateClaim(id: Long, c: money.agent.core.api.ClaimInput) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.updateClaim(id, c)
        _claims.value = api.claims()
        null
    }

    /** claim | cashless | no */
    fun answerClaim(id: Long, answer: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.answerClaim(id, answer)
        _claims.value = api.claims()
        null
    }

    /** Who [id] is to this member, what they call them, and the family's nicknames for them. */
    fun saveRelation(id: Long, relation: String, called: String, nicknames: List<String>?) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _family.value = api.setRelation(id, money.agent.core.api.RelationInput(relation = relation, called = called.trim().ifBlank { null }))
        if (nicknames != null) _family.value = api.setNicknames(id, nicknames)
        "Saved"
    }

    fun saveEmergency(id: Long?, i: money.agent.core.api.EmergencyInput) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        if (id == null) api.addEmergency(i) else api.updateEmergency(id, i)
        _emergency.value = api.emergency()
        "Saved for the family"
    }

    fun removeEmergency(id: Long) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.removeEmergency(id)
        _emergency.value = api.emergency()
        null
    }

    // ---- Subscriptions and autopay mandates ----

    private val _subs = MutableStateFlow<SubscriptionList?>(null)
    val subs: StateFlow<SubscriptionList?> = _subs

    fun refreshSubs() = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _subs.value = api.subscriptions()
        null
    }

    /** "using" or "cancel". */
    fun setSubVerdict(id: Long, verdict: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.updateSubscription(id, SubscriptionUpdate(verdict = verdict))
        _subs.value = api.subscriptions()
        if (verdict == "cancel") "Cancel it in its app or website (and revoke the autopay). I'll tell you if it charges again." else null
    }

    fun stopSubSplit(id: Long) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.updateSubscription(id, SubscriptionUpdate(splitWith = emptyList()))
        _subs.value = api.subscriptions()
        null
    }

    // ---- Money ahead: cash-flow forecast, sinking funds and goals ----

    private val _forecast = MutableStateFlow<Forecast?>(null)
    val forecast: StateFlow<Forecast?> = _forecast
    private val _goals = MutableStateFlow<GoalList?>(null)
    val goals: StateFlow<GoalList?> = _goals

    fun refreshAhead() = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _forecast.value = api.forecast()
        _goals.value = api.goals()
        null
    }

    /** "Can I afford it?": the forecast with this spend added on [on] (YYYY-MM-DD). */
    fun tryAfford(paise: Long, on: String?) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val f = api.forecast(spendPaise = paise, on = on)
        _forecast.value = f
        when {
            f.shortPaise > 0 -> "That would leave you ${rupees(f.shortPaise)} short around ${f.shortOn ?: f.lowestOn}."
            f.freePaise < 0 -> "You can, but it eats into what your goals still need this month."
            else -> "Yes: your lowest point would still be ${rupees(f.lowestPaise)}."
        }
    }

    fun skipForecastItem(key: String, always: Boolean) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _forecast.value = api.skipForecastItem(key, always)
        "Left out of the forecast"
    }

    fun addGoal(g: GoalInput) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val made = api.addGoal(g)
        _goals.value = api.goals()
        _forecast.value = api.forecast()
        if (made.monthlyPaise > 0) "${rupees(made.monthlyPaise)} a month gets you there" else null
    }

    fun contributeToGoal(id: Long, paise: Long) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val g = api.contributeToGoal(id, paise)
        _goals.value = api.goals()
        _forecast.value = api.forecast()
        "${rupees(g.savedPaise)} of ${rupees(g.targetPaise)} saved"
    }

    /** accept | dismiss | close */
    fun setGoalStatus(id: Long, action: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.setGoalStatus(id, action)
        _goals.value = api.goals()
        null
    }

    // ---- Investments and tax, and the admin's tax-rule approvals ----

    private val _invest = MutableStateFlow<money.agent.core.api.InvestOverview?>(null)
    val invest: StateFlow<money.agent.core.api.InvestOverview?> = _invest
    private val _taxRules = MutableStateFlow<money.agent.core.api.TaxRules?>(null)
    val taxRules: StateFlow<money.agent.core.api.TaxRules?> = _taxRules

    private val _income = MutableStateFlow<money.agent.core.api.InvestIncome?>(null)
    val income: StateFlow<money.agent.core.api.InvestIncome?> = _income

    fun refreshInvest(fy: String? = null) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val o = api.investOverview(fy)
        _invest.value = o
        _income.value = runCatching { api.investIncome(o.fy) }.getOrNull()
        if (o.rules.canApprove && o.rules.drafts > 0) _taxRules.value = api.taxRules() else _taxRules.value = null
        null
    }

    /** "AIS is right" / "My books are right" on an AIS difference. */
    fun answerAis(id: Long, right: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val done = api.answerAis(id, right)
        _income.value = api.investIncome(_invest.value?.fy)
        done
    }

    /** "SIP stopped". */
    fun stopSip(id: Long) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val done = api.stopSip(id)
        _income.value = api.investIncome(_invest.value?.fy)
        done
    }

    fun confirmInstrument(isin: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.confirmInstrument(isin)
        _invest.value = api.investOverview(_invest.value?.fy)
        "Noted. Its sales can be worked out now."
    }

    /** The admin's own tap: approve one draft rule (with the law it comes from when it has none). */
    fun approveRule(id: Long, citation: money.agent.core.api.RuleCitation?) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.approveRule(id, citation)
        _invest.value = api.investOverview(_invest.value?.fy)
        _taxRules.value = api.taxRules()
        "Approved"
    }

    fun rejectRule(id: Long) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.rejectRule(id)
        _invest.value = api.investOverview(_invest.value?.fy)
        _taxRules.value = api.taxRules()
        "Set aside"
    }

    /** The capital-gains schedule for [fy] as CSV text, handed to [onReady] on the main thread. */
    fun filingPack(fy: String, onReady: (String) -> Unit) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val csv = api.filingPackCsv(fy)
        withContext(Dispatchers.Main) { onReady(csv) }
        null
    }

    // ---- Domestic staff: pay, advances, leave, bonuses ----

    private val _staff = MutableStateFlow<StaffList?>(null)
    val staff: StateFlow<StaffList?> = _staff

    fun refreshStaff() = work {
        val api = engine.api() ?: return@work "Register this phone first"
        _staff.value = api.staff()
        null
    }

    fun addStaff(input: StaffInput) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val s = api.addStaff(input)
        _staff.value = api.staff()
        "Added ${s.name}"
    }

    fun updateStaff(id: Long, input: StaffInput) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.updateStaff(id, input)
        _staff.value = api.staff()
        null
    }

    /** A person found from payments: what they do ("cook"), or null for "not staff". */
    fun answerFoundStaff(id: Long, role: String?) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        if (role == null) api.dismissStaff(id) else api.confirmStaff(id, role)
        _staff.value = api.staff()
        null
    }

    /** Words about one person: "paid 7,500", "advance 2000", "2 days leave", "bonus 5000". */
    fun sayStaff(id: Long, text: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val r = api.replyTo(CardReplyTarget(path = "/staff/$id/reply"), text)
        _staff.value = api.staff()
        r.question ?: r.done ?: r.answer
    }

    // ---- Email: the household's Gmail mailboxes and sender rules ----

    data class Email(
        val configured: Boolean = true,
        val mailboxes: List<Mailbox> = emptyList(),
        val senders: List<SenderRule> = emptyList(),
        val members: Members? = null,
    ) {
        fun name(id: Long?): String = when (id) {
            null -> "Household"
            members?.me -> "You"
            else -> members?.members?.firstOrNull { it.id == id }?.displayName ?: "Member $id"
        }
    }

    private val _email = MutableStateFlow(Email(members = settings.members))
    val email: StateFlow<Email> = _email

    fun refreshEmail() = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val members = api.members().also { settings.members = it }
        val mbs = api.mailboxes()
        _email.value = Email(mbs.configured, mbs.mailboxes, api.senderRules().senders, members)
        null
    }

    /** Opens Google's sign-in for a new mailbox, or for [req].connectionId again. */
    fun linkGmail(req: GmailLinkRequest, open: (String) -> Boolean) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val url = api.startGmailLink(req).url
        val opened = withContext(Dispatchers.Main) { open(url) }
        if (opened) "Sign in with Google and allow read access, then come back here" else "No browser to open the link"
    }

    fun updateMailbox(id: Long, u: MailboxUpdate) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val m = api.updateMailbox(id, u)
        _email.value = _email.value.copy(mailboxes = _email.value.mailboxes.map { if (it.id == id) m else it })
        "Saved"
    }

    fun removeMailbox(id: Long) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val m = api.removeMailbox(id)
        _email.value = _email.value.copy(mailboxes = _email.value.mailboxes.map { if (it.id == id) m else it })
        "${m.address} removed; its mail is no longer read"
    }

    fun putSenderRule(pattern: String, action: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.putSenderRule(pattern, action)
        _email.value = _email.value.copy(senders = api.senderRules().senders)
        null
    }

    fun deleteSenderRule(id: Long) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.deleteSenderRule(id)
        _email.value = _email.value.copy(senders = _email.value.senders.filter { it.id != id })
        null
    }

    /** Links a contact the member picked: only the hash of the number leaves the phone. */
    fun addContact(name: String, number: String, vpa: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val hash = Phones.sha256(number) ?: return@work "That doesn't look like a phone number"
        val v = Upi.normalizeVpa(vpa)
        if (v.isNotEmpty() && !Upi.validVpa(v)) return@work "That isn't a UPI ID (like name@okhdfc)"
        api.postContacts(listOf(ContactIn(name.trim(), hash, listOfNotNull(v.takeIf { it.isNotEmpty() }))))
        _people.value = _people.value.copy(contacts = api.contacts().contacts)
        "Saved ${name.trim()}"
    }

    /**
     * Imports every phone contact (names, nicknames, number hashes) so people can be picked and named
     * on splits; at most once a day unless [force].
     */
    fun importContacts(force: Boolean = false) {
        val now = System.currentTimeMillis()
        if (!force && now - settings.contactsImportedAt < 24 * 3600_000L) return
        if (!money.agent.app.people.ContactBook.permitted(app)) return
        settings.contactsImportedAt = now
        viewModelScope.launch(Dispatchers.IO) {
            val api = engine.api() ?: return@launch
            runCatching { money.agent.app.people.ContactBook.import(app, api) }
                .onSuccess { n -> if (force && n > 0) toast.value = "Imported $n contacts for splits" }
                .onFailure { settings.contactsImportedAt = 0 }
        }
    }

    /** Accepts a UPI ID the server learned from a payment, so it can be paid to. */
    fun confirmVpa(c: Contact, vpa: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val hash = c.phoneSha256 ?: return@work "This contact has no phone; add it again from your contacts"
        api.postContacts(listOf(ContactIn(c.name, hash, listOf(vpa), c.splitwiseUserId)))
        _people.value = _people.value.copy(contacts = api.contacts().contacts)
        null
    }

    // ---- Plans: budgets (trips, events, projects, ...), reminders, obligations, bills, deadlines, cash floats (P4) ----

    data class Plans(
        val contexts: List<MoneyContext> = emptyList(),
        val bookings: List<Booking> = emptyList(),
        val obligations: List<Obligation> = emptyList(),
        val bills: List<Bill> = emptyList(),
        val deadlines: List<Deadline> = emptyList(),
        val floats: List<CashFloat> = emptyList(),
        val allowances: List<PocketMoney> = emptyList(),
        val requests: List<MoneyRequest> = emptyList(),
        val inbox: List<InboxItem> = emptyList(),
        /** "contextId:entryId" answered on this screen, hidden until the server resolves the question. */
        val answered: Set<String> = emptySet(),
        val loaded: Boolean = false,
        val errors: List<String> = emptyList(),
    )

    private val _plans = MutableStateFlow(Plans())
    val plans: StateFlow<Plans> = _plans

    fun refreshPlans() = work { refreshPlansInner(); null }

    private fun refreshPlansInner() {
        val api = engine.api() ?: return
        val errors = mutableListOf<String>()
        fun <T> part(name: String, fallback: T, f: () -> T): T = try {
            f()
        } catch (e: ApiException) {
            if (e.unauthorized) throw e
            errors += "$name: ${friendly(e)}"; fallback
        }
        val old = _plans.value
        if (settings.members == null) runCatching { settings.members = api.members() }
        val contexts = part("budgets", old.contexts) { api.contexts().contexts.filter { it.status == MoneyContext.ACTIVE || it.status == MoneyContext.PROPOSED } }
        val inbox = part("reminders", old.inbox) { api.inbox().items.filter { it.kind in PLANS_KINDS } }
        _plans.value = Plans(
            contexts = contexts,
            bookings = part("bookings", old.bookings) { api.bookings().bookings },
            obligations = part("expected money", old.obligations) { api.obligations().obligations },
            bills = part("bills", old.bills) { api.bills().bills.filter { it.active } },
            deadlines = part("deadlines", old.deadlines) { api.deadlines().deadlines.filter { it.status == "active" } },
            floats = part("cash", old.floats) { api.floats().floats.filter { it.status == "open" } },
            allowances = part("pocket money", old.allowances) { api.allowances().allowances.filter { it.status != "ended" } },
            requests = part("money requests", old.requests) { api.moneyRequests().requests.take(20) },
            inbox = inbox,
            answered = old.answered.filter { key -> inbox.any { it.kind == "context_question" && key.startsWith("${ctxOf(it)}:") } }.toSet(),
            loaded = true,
            errors = errors,
        )
        // The budget this phone tags captures with ended or was closed elsewhere: stop using it.
        val active = settings.activeContext.value
        if (active != null && errors.none { it.startsWith("budgets") } && contexts.none { it.id == active.id && it.status == MoneyContext.ACTIVE }) {
            settings.setActiveContext(null)
        }
    }

    private fun ctxOf(item: InboxItem): Long? =
        (item.payload as? JsonObject)?.get("context_id")?.jsonPrimitive?.content?.toLongOrNull()

    /** Captures from now on carry this budget until it ends; null stops tagging. */
    fun useForCaptures(c: MoneyContext?) {
        settings.setActiveContext(c?.let { Settings.ActiveContext(it.id, it.name, it.endsOn) })
        message.value = c?.let { "New payments are tagged to ${it.name}" } ?: "New payments aren't tagged to a budget"
    }

    fun contextAction(id: Long, name: String, action: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val res = try { api.contextAction(id, action) } catch (e: ApiException) {
            if (!e.conflict) throw e
            null
        }
        if (action == "close" && settings.activeContext.value?.id == id) settings.setActiveContext(null)
        refreshPlansInner()
        when {
            res == null -> "$name had already changed"
            action == "confirm" -> "$name is on. Use it for captures to tag payments as you go."
            action == "close" && res.reimbursementObligationId != null -> "$name closed; the reimbursement is now expected"
            action == "close" -> "$name closed"
            else -> null
        }
    }

    /** A budget of any kind: trip, event, wedding, project, renovation, club or other. */
    fun createBudget(kind: String, name: String, startsOn: String?, endsOn: String?, budgetRupees: String, useNow: Boolean) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val budget = budgetRupees.takeIf { it.isNotBlank() }?.let { Money.parseRupees(it) ?: return@work "The budget isn't an amount" }
        val c = api.createContext(NewContext(name.trim(), kind = kind, startsOn = startsOn, endsOn = endsOn, budgetPaise = budget))
        if (useNow) settings.setActiveContext(Settings.ActiveContext(c.id, c.name, c.endsOn))
        refreshPlansInner()
        "${c.name} added"
    }

    fun tagEntry(contextId: Long, entryId: Long, belongs: Boolean) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.tagContext(contextId, listOf(entryId), belongs)
        _plans.value = _plans.value.copy(answered = _plans.value.answered + "$contextId:$entryId")
        null
    }

    fun cancelObligation(o: Obligation) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        try { api.cancelObligation(o.id) } catch (e: ApiException) { if (!e.conflict) throw e }
        refreshPlansInner()
        null
    }

    fun expectMoney(kind: String, counterparty: String, amountRupees: String, dueBy: String?, reference: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val amount = amountRupees.takeIf { it.isNotBlank() }?.let { Money.parseRupees(it) ?: return@work "That isn't an amount" }
        api.openObligation(
            NewObligation(
                kind = kind,
                counterparty = counterparty.trim(),
                expectedPaise = amount,
                dueFrom = java.time.LocalDate.now().toString(),
                dueBy = dueBy,
                reference = reference.trim().ifBlank { null },
                contextId = settings.activeContext.value?.id,
                clientRef = "o-" + UUID.randomUUID(),
            ),
        )
        refreshPlansInner()
        "We'll watch for it"
    }

    fun addBill(kind: String, name: String, amountRupees: String, dueDay: Int, matchWords: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val amount = amountRupees.takeIf { it.isNotBlank() }?.let { Money.parseRupees(it) ?: return@work "That isn't an amount" }
        val words = matchWords.split(',', ' ').map { it.trim().lowercase() }.filter { it.length >= 3 }
        api.createBill(NewBill(kind, name.trim(), amount, dueDay = dueDay, matchWords = words))
        refreshPlansInner()
        "${name.trim()} added"
    }

    fun addDeadline(kind: String, title: String, dueOn: String, recurrence: String, amountRupees: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val amount = amountRupees.takeIf { it.isNotBlank() }?.let { Money.parseRupees(it) ?: return@work "That isn't an amount" }
        api.createDeadline(NewDeadline(kind, title.trim(), dueOn, recurrence, amount))
        refreshPlansInner()
        "${title.trim()} added"
    }

    fun giveFloat(holderMemberId: Long, amountRupees: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val amount = Money.parseRupees(amountRupees) ?: return@work "That isn't an amount"
        api.giveFloat(NewFloat(holderMemberId, amount))
        refreshPlansInner()
        "Cash recorded"
    }

    fun closeFloat(f: CashFloat, action: String, note: String?) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.closeFloat(f.id, CloseFloat(action, note?.ifBlank { null }))
        refreshPlansInner()
        if (action == "return") "Returned" else "Written off"
    }

    /** Pocket money the phone's member pays [memberId] every week or month, with an optional budget. */
    fun addAllowance(memberId: Long, amountRupees: String, period: String, day: Int, budgetRupees: String, note: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val amount = Money.parseRupees(amountRupees) ?: return@work "That isn't an amount"
        val budget = budgetRupees.takeIf { it.isNotBlank() }?.let { Money.parseRupees(it) ?: return@work "The budget isn't an amount" }
        val a = api.createAllowance(NewAllowance(memberId, amount, period, day, budget, note.trim().ifBlank { null }))
        refreshPlansInner()
        "Pocket money for ${a.member} set up"
    }

    fun setAllowanceStatus(a: PocketMoney, status: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        api.patchAllowance(a.id, AllowancePatch(status))
        refreshPlansInner()
        when (status) { "paused" -> "Paused"; "ended" -> "Stopped"; else -> "Back on" }
    }

    /** "₹2,000 for books": the approver gets a card to approve and pay through their UPI app. */
    fun askForMoney(amountRupees: String, purpose: String, approverId: Long?) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val amount = Money.parseRupees(amountRupees) ?: return@work "That isn't an amount"
        val r = api.requestMoney(NewMoneyRequest(amount, purpose.trim(), approverId))
        refreshPlansInner()
        "Asked ${r.approver}"
    }

    fun withdrawRequest(r: MoneyRequest) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        try { api.withdrawRequest(r.id) } catch (e: ApiException) { if (!e.conflict) throw e }
        refreshPlansInner()
        "Withdrawn"
    }

    fun memberName(id: Long): String {
        val m = settings.members
        return if (id == m?.me) "You" else m?.members?.firstOrNull { it.id == id }?.displayName ?: "Member $id"
    }

    // ---- Dictation (P4) ----

    /** One dictation on its way: kept until the server answers, so a failed upload can be retried. */
    data class PendingDictation(val clientId: String, val recordedAt: String, val audioPath: String?, val transcript: String?)

    data class DictationUi(
        val sending: Boolean = false,
        val card: DictationCard? = null,
        val error: String? = null,
        val retry: PendingDictation? = null,
    )

    private val _dictation = MutableStateFlow(DictationUi())
    val dictation: StateFlow<DictationUi> = _dictation

    fun dictateAudio(file: File, transcript: String?) = sendDictation(PendingDictation(newClientId(), now(), file.absolutePath, transcript))

    fun dictateText(text: String) {
        if (text.isBlank()) return
        sendDictation(PendingDictation(newClientId(), now(), null, text.trim()))
    }

    fun retryDictation() { _dictation.value.retry?.let(::sendDictation) }

    fun clearDictation() {
        _dictation.value.retry?.audioPath?.let { File(it).delete() }
        _dictation.value = DictationUi()
    }

    private fun sendDictation(p: PendingDictation) {
        money.agent.app.telemetry.Telemetry.event("dictation_sent", mapOf("audio" to (p.audioPath != null)))
        _dictation.value = DictationUi(sending = true)
        viewModelScope.launch {
            val next = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext DictationUi(error = "Register this phone first")
                try {
                    val card = if (p.audioPath != null) {
                        api.dictateAudio(p.clientId, p.recordedAt, File(p.audioPath).readBytes(), money.agent.app.dictation.Recorder.MIME, p.transcript)
                    } else {
                        api.dictate(DictationText(p.clientId, p.transcript.orEmpty(), p.recordedAt))
                    }
                    p.audioPath?.let { File(it).delete() }
                    DictationUi(card = card)
                } catch (e: ApiException) {
                    if (e.retryable) DictationUi(error = friendly(e), retry = p)
                    else { p.audioPath?.let { File(it).delete() }; DictationUi(error = friendly(e)) }
                } catch (e: IOException) {
                    DictationUi(error = "Couldn't reach the server. It's kept; try again when you're online.", retry = p)
                }
            }
            _dictation.value = next
            next.card?.let { afterCard(it) }
        }
    }

    /** Acts on a card the server wasn't sure about: [edits] is the whole reading with the member's changes. */
    fun confirmDictation(card: DictationCard, edits: JsonObject?) = decideDictation(card, DictationConfirm(edits = edits))

    fun rejectDictation(card: DictationCard) = decideDictation(card, DictationConfirm(reject = true))

    private fun decideDictation(card: DictationCard, c: DictationConfirm) {
        _dictation.value = _dictation.value.copy(sending = true, error = null)
        viewModelScope.launch {
            val next = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext DictationUi(error = "Register this phone first")
                try {
                    DictationUi(card = api.confirmDictation(card.id, c))
                } catch (e: ApiException) {
                    if (e.conflict) DictationUi(card = runCatching { api.dictation(card.id) }.getOrDefault(card), error = "Already decided")
                    else DictationUi(card = card, error = friendly(e))
                } catch (e: IOException) {
                    DictationUi(card = card, error = "Couldn't reach the server; try again")
                }
            }
            _dictation.value = next
            next.card?.let { afterCard(it) }
        }
    }

    /** Drops a card that couldn't be read and sends the member's new words as a fresh dictation. */
    fun retype(card: DictationCard, text: String) {
        viewModelScope.launch(Dispatchers.IO) { runCatching { engine.api()?.confirmDictation(card.id, DictationConfirm(reject = true)) } }
        dictateText(text)
    }

    private suspend fun afterCard(card: DictationCard) {
        if (card.status != DictationCard.DONE) return
        withContext(Dispatchers.IO) {
            runCatching {
                when (card.outcome) {
                    "proposal", "linked_capture" -> refreshProposalsInner()
                    "float", "obligation", "reminder", "context_proposed" -> refreshPlansInner()
                }
            }
        }
    }

    private fun newClientId() = "d-" + UUID.randomUUID()

    private fun now() = OffsetDateTime.now().truncatedTo(ChronoUnit.SECONDS).format(DateTimeFormatter.ISO_OFFSET_DATE_TIME)

    // ---- Home: the one screen (glance, cards, history, search, pending) ----

    data class HomeUi(
        val home: Home? = null,
        val loading: Boolean = false,
        val error: String? = null,
        /** Cards acted on here (hidden until the server stops sending them) or snoozed. */
        val hidden: Set<String> = emptySet(),
        /** "cardId/label" of the action running now. */
        val running: String? = null,
        /** Set while the screen shows the copy kept on the phone: when the server sent it. */
        val asOf: Long? = null,
    ) {
        val cards: List<HomeCard> get() = home?.cards.orEmpty().filter { it.id !in hidden }
    }

    private val _home = MutableStateFlow(HomeUi(hidden = settings.snoozedCards()))
    val home: StateFlow<HomeUi> = _home

    private fun keep(key: String, json: String) {
        viewModelScope.launch(Dispatchers.IO) {
            runCatching { screenCache.put(money.agent.app.data.ScreenCacheRow(key, json, System.currentTimeMillis())) }
        }
    }

    /** One line for the snackbar: what just happened. */
    val toast = MutableStateFlow<String?>(null)

    fun refreshHome() {
        importContacts()
        if (_home.value.loading) return
        _home.value = _home.value.copy(loading = true)
        viewModelScope.launch {
            val next = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext _home.value.copy(loading = false, error = "Register this phone first")
                try {
                    // Send what's queued first, so a payment that just landed is on the screen.
                    runCatching { engine.sync() }
                    val h = api.home()
                    val ids = h.cards.map { it.id }.toSet()
                    // Hidden cards the server no longer sends can be forgotten; snoozes are re-read.
                    val hidden = _home.value.hidden.filter { it in ids }.toSet() + settings.snoozedCards()
                    runCatching { refreshPlansInner() }
                    h.cards.filter { it.id !in hidden }.forEach { logCard(it, "shown") }
                    keep(CACHE_HOME, ApiJson.encodeToString(Home.serializer(), h))
                    HomeUi(home = h, hidden = hidden)
                } catch (e: ApiException) {
                    _home.value.copy(loading = false, error = friendly(e))
                } catch (e: IOException) {
                    _home.value.copy(loading = false, error = "Couldn't reach the server. Pull down to try again.")
                } catch (e: kotlinx.coroutines.CancellationException) {
                    throw e
                } catch (e: Exception) {
                    // A reply this app can't read (a newer or odd server answer) shows an error, never a crash.
                    android.util.Log.e("MainViewModel", "home", e)
                    _home.value.copy(loading = false, error = "Couldn't read the cards. Update the app or pull down to try again.")
                }
            }
            _home.value = next
        }
    }

    /** "Not useful" from a card's menu: it goes, and the server shows fewer like it (never a safety card). */
    fun notUseful(card: HomeCard) {
        logCard(card, "not_useful")
        _home.value = _home.value.copy(hidden = _home.value.hidden + card.id)
        toast.value = "Got it. You'll see fewer cards like this"
    }

    /** Snoozes a card to a day (safety and deadline cards can only be snoozed, never muted). */
    fun snoozeCard(card: HomeCard, days: Int) {
        val until = java.time.LocalDate.now().plusDays(days.toLong()).atTime(8, 0).atZone(java.time.ZoneId.systemDefault()).toInstant().toEpochMilli()
        logCard(card, "snooze", "menu:$days", until)
        settings.snoozeCard(card.id, until)
        _home.value = _home.value.copy(hidden = _home.value.hidden + card.id)
        toast.value = if (days == 1) "I'll show it again tomorrow" else "I'll show it again in $days days"
    }

    /** Runs a card button that needs the server or the phone's own storage. Pay, Change, Copy and Link are handled by the screen. */
    fun runAction(card: HomeCard, a: CardAction) {
        when (a.type) {
            CardAction.SNOOZE -> {
                val until = System.currentTimeMillis() + (a.hours ?: 24) * 3_600_000L
                logCard(card, "snooze", a.label, until)
                settings.snoozeCard(card.id, until)
                _home.value = _home.value.copy(hidden = _home.value.hidden + card.id)
                toast.value = a.done
            }
            CardAction.CALL -> {
                val method = a.method ?: return
                val path = a.path ?: return
                logCard(card, if (path.endsWith("/dismiss")) "dismiss" else "tap", a.label)
                _home.value = _home.value.copy(running = "${card.id}/${a.label}")
                viewModelScope.launch {
                    val msg = withContext(Dispatchers.IO) {
                        val api = engine.api() ?: return@withContext "Register this phone first"
                        try {
                            api.send(method, path, a.body)
                            null
                        } catch (e: ApiException) {
                            // Someone answered it already (another phone, or the notification): it's done either way.
                            if (e.conflict) null else friendly(e)
                        } catch (e: IOException) {
                            "Couldn't reach the server; try again"
                        }
                    }
                    val cur = _home.value
                    _home.value = cur.copy(running = null, hidden = if (msg == null && a.clears) cur.hidden + card.id else cur.hidden)
                    val removed = ACCOUNT_PATH.matchEntire(path)?.groupValues?.get(1)?.toLongOrNull()
                    if (msg == null && method == "DELETE" && removed != null) {
                        // "Not ours" stops tracking an account: offer Undo instead of a plain toast.
                        undo.value = Undo(card.id, a.done ?: "Stopped tracking it", restoreAccountId = removed)
                    } else {
                        toast.value = msg ?: a.done
                    }
                    if (msg == null) refreshHome()
                }
            }
        }
    }

    /** A filed card the member can still take back: the snackbar offers Undo. */
    data class Undo(val cardId: String, val message: String, val restoreAccountId: Long? = null)

    val undo = MutableStateFlow<Undo?>(null)
    private val pendingFiles = mutableMapOf<String, Pair<Job, Answer>>()

    /** Questions a card asks again after a reply that didn't say enough, by card id. */
    val cardQuestions = MutableStateFlow<Map<String, String>>(emptyMap())

    private fun hide(id: String) { _home.value = _home.value.copy(hidden = _home.value.hidden + id) }
    private fun unhide(id: String) { _home.value = _home.value.copy(hidden = _home.value.hidden - id) }

    /**
     * Files a card the way its option said. The card goes at once; the answer is sent after a few
     * seconds, so Undo can take it back.
     */
    fun fileCard(card: HomeCard, a: Answer, done: String) {
        logCard(card, "chip", done)
        hide(card.id)
        pendingFiles.remove(card.id)?.first?.cancel()
        val job = viewModelScope.launch {
            undo.value = Undo(card.id, done)
            delay(UNDO_MS)
            pendingFiles.remove(card.id)
            val msg = withContext(Dispatchers.IO) { sendAnswer(a) }
            if (msg != null) { unhide(card.id); toast.value = msg } else refreshHome()
        }
        pendingFiles[card.id] = job to a
    }

    /** Undo for "Not ours": the account is tracked again and its unanswered payments come back. */
    fun restoreAccount(id: Long) {
        viewModelScope.launch {
            val err = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext "Register this phone first"
                try { api.restoreAccount(id); null } catch (e: ApiException) { friendly(e) } catch (e: IOException) { "Couldn't reach the server" }
            }
            toast.value = err ?: "Tracking it again"
            refreshAccounts(); refreshHome()
        }
    }

    fun undoFile(cardId: String) {
        pendingFiles.remove(cardId)?.first?.cancel()
        unhide(cardId)
    }

    private fun sendAnswer(a: Answer): String? {
        val api = engine.api() ?: return "Register this phone first"
        return try {
            api.answer(a); null
        } catch (e: ApiException) {
            if (e.conflict) null else friendly(e)
        } catch (e: IOException) {
            "Couldn't reach the server; try again"
        }
    }

    override fun onCleared() {
        // The screen went away before Undo ran out: send what was tapped anyway.
        val left = pendingFiles.values.map { it.second }
        pendingFiles.values.forEach { it.first.cancel() }
        pendingFiles.clear()
        if (left.isNotEmpty()) Thread { left.forEach { sendAnswer(it) } }.start()
        super.onCleared()
    }

    /**
     * The member answered a card in their own words (typed or spoken). With [fills] (what they
     * tapped so far) the server answers with the card's next question, passed to [onNext].
     */
    fun replyToCard(card: HomeCard, proposalId: Long, text: String, fills: Map<String, String>? = null, onNext: ((CardReply) -> Unit)? = null) {
        // A tapped step sends fills (a chip); words are a reply. The words themselves stay off the log.
        logCard(card, if (fills != null && text.isBlank()) "chip" else "reply", fills?.entries?.joinToString(",") { it.key + "=" + it.value })
        _home.value = _home.value.copy(running = "${card.id}/reply")
        viewModelScope.launch {
            val res = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext Result.failure(IOException("Register this phone first"))
                runCatching { if (fills != null) api.replyToCard(proposalId, text, fills) else api.replyToCard(proposalId, text) }
            }
            _home.value = _home.value.copy(running = null)
            res.fold(
                onSuccess = { r ->
                    if (r.filed) {
                        hide(card.id)
                        cardQuestions.value = cardQuestions.value - card.id
                        toast.value = r.done ?: "Done"
                        refreshHome()
                    } else if (onNext != null && (r.next != null || r.fills != null)) {
                        onNext(r)
                    } else {
                        cardQuestions.value = cardQuestions.value + (card.id to (r.question ?: "Say a bit more about it"))
                    }
                },
                onFailure = { e -> toast.value = (e as? ApiException)?.let(::friendly) ?: "Couldn't reach the server; try again" },
            )
        }
    }

    /** The member answered a card that takes words ([HomeCard.reply]): an account, an agent question. */
    fun replyTo(card: HomeCard, text: String, remember: Boolean = false) {
        val target = card.reply ?: return
        logCard(card, "reply")
        _home.value = _home.value.copy(running = "${card.id}/reply")
        viewModelScope.launch {
            val res = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext Result.failure(IOException("Register this phone first"))
                runCatching { api.replyTo(target, text, remember) }
            }
            _home.value = _home.value.copy(running = null)
            res.fold(
                onSuccess = { r ->
                    if (r.finished) {
                        hide(card.id)
                        cardQuestions.value = cardQuestions.value - card.id
                        toast.value = r.done ?: r.answer ?: "Done"
                        refreshHome()
                        if (card.kind == "registry_prompt") refreshAccounts()
                    } else {
                        cardQuestions.value = cardQuestions.value + (card.id to (r.question ?: r.answer ?: "Say a bit more"))
                    }
                },
                onFailure = { e -> toast.value = (e as? ApiException)?.let(::friendly) ?: "Couldn't reach the server; try again" },
            )
        }
    }

    // ---- One filed payment, from History ----

    data class TxnEdit(val proposalId: Long, val txn: CardTxn? = null, val error: String? = null, val busy: Boolean = false, val question: String? = null)

    val txnEdit = MutableStateFlow<TxnEdit?>(null)

    fun openTxn(proposalId: Long) {
        txnEdit.value = TxnEdit(proposalId, busy = true)
        viewModelScope.launch {
            val next = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext TxnEdit(proposalId, error = "Register this phone first")
                try {
                    TxnEdit(proposalId, api.proposalCard(proposalId))
                } catch (e: ApiException) {
                    TxnEdit(proposalId, error = friendly(e))
                } catch (e: IOException) {
                    TxnEdit(proposalId, error = "Couldn't reach the server")
                }
            }
            if (txnEdit.value?.proposalId == proposalId) txnEdit.value = next
        }
    }

    fun closeTxn() { txnEdit.value = null }

    /** Bumped each time a payment is saved from its page, so the page reloads its blocks. */
    val txnSaves = MutableStateFlow(0)

    /** A payment was saved from its page: reload it there, and refresh Home and History behind it. */
    private fun txnSaved() {
        txnEdit.value?.let { openTxn(it.proposalId) }
        txnSaves.value += 1
        refreshHome()
        val h = _history.value
        if (h.rows.isNotEmpty() || h.loading) search(h.query, h.contextId, h.kind, h.family)
    }

    /** Saves a change to a filed payment straight away (there's no card to hide). */
    fun refileTxn(a: Answer, done: String) {
        val cur = txnEdit.value ?: return
        txnEdit.value = cur.copy(busy = true)
        viewModelScope.launch {
            val msg = withContext(Dispatchers.IO) { sendAnswer(a) }
            if (msg == null) {
                toast.value = done
                txnSaved()
            } else {
                txnEdit.value = cur.copy(busy = false, error = msg)
            }
        }
    }

    fun replyToTxn(text: String, fills: Map<String, String>? = null, onNext: ((CardReply) -> Unit)? = null) {
        val cur = txnEdit.value ?: return
        txnEdit.value = cur.copy(busy = true)
        viewModelScope.launch {
            val res = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext Result.failure(IOException("Register this phone first"))
                runCatching { if (fills != null) api.replyToCard(cur.proposalId, text, fills) else api.replyToCard(cur.proposalId, text) }
            }
            res.fold(
                onSuccess = { r ->
                    if (r.filed) {
                        toast.value = r.done ?: "Saved"
                        txnSaved()
                    } else if (onNext != null && (r.next != null || r.fills != null)) {
                        txnEdit.value = cur.copy(busy = false)
                        onNext(r)
                    } else txnEdit.value = cur.copy(busy = false, question = r.question)
                },
                onFailure = { e -> txnEdit.value = cur.copy(busy = false, error = (e as? ApiException)?.let(::friendly) ?: "Couldn't reach the server") },
            )
        }
    }

    /** Every category the household has, for the search under a card's options. */
    val allCategories: List<String>
        get() = settings.categories?.let { it.expense + it.invest + it.income }.orEmpty()

    fun loadCategories() {
        viewModelScope.launch(Dispatchers.IO) {
            runCatching { engine.api()?.categories() }.getOrNull()?.let { settings.categories = it }
        }
    }

    // ---- Accounts ----

    data class AccountsUi(val list: List<RegistryAccount> = emptyList(), val loaded: Boolean = false, val error: String? = null, val saving: Boolean = false)

    private val _accounts = MutableStateFlow(AccountsUi())
    val accounts: StateFlow<AccountsUi> = _accounts

    fun refreshAccounts() {
        viewModelScope.launch {
            val next = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext AccountsUi(loaded = true, error = "Register this phone first")
                try {
                    runCatching { settings.members = api.members() }
                    AccountsUi(api.accounts().accounts, loaded = true)
                } catch (e: ApiException) {
                    _accounts.value.copy(loaded = true, error = friendly(e))
                } catch (e: IOException) {
                    _accounts.value.copy(loaded = true, error = "Couldn't reach the server")
                }
            }
            _accounts.value = next
        }
    }

    /** Adds (id null) or changes an account, then runs [done] with an error line or null. */
    fun saveAccount(id: Long?, create: NewAccount?, patch: AccountPatch?, done: (String?) -> Unit) {
        _accounts.value = _accounts.value.copy(saving = true)
        viewModelScope.launch {
            val err = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext "Register this phone first"
                try {
                    var acctId = id
                    if (acctId == null && create != null) acctId = api.createAccount(create).id
                    if (acctId != null && patch != null) api.updateAccount(acctId, patch)
                    null
                } catch (e: ApiException) {
                    friendly(e)
                } catch (e: IOException) {
                    "Couldn't reach the server"
                }
            }
            _accounts.value = _accounts.value.copy(saving = false)
            done(err)
            if (err == null) { refreshAccounts(); refreshHome() }
        }
    }

    fun removeAccount(id: Long, done: (String?) -> Unit) {
        viewModelScope.launch {
            val err = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext "Register this phone first"
                try { api.removeAccount(id); null } catch (e: ApiException) { friendly(e) } catch (e: IOException) { "Couldn't reach the server" }
            }
            done(err)
            if (err == null) {
                refreshAccounts(); refreshHome()
                undo.value = Undo("account/$id", "Stopped tracking it. New payments on it are ignored", restoreAccountId = id)
            }
        }
    }

    data class HistoryUi(
        val query: String = "",
        val contextId: Long? = null,
        /** spend | income | split, or null for all: filtered on the server. */
        val kind: String? = null,
        val rows: List<TimelineRow> = emptyList(),
        /** What the member spent each day (their share), over the whole day. */
        val days: Map<String, Long> = emptyMap(),
        val nextCursor: String? = null,
        val loading: Boolean = false,
        val error: String? = null,
        /** Set while showing the copy kept on the phone: when the server sent it. */
        val asOf: Long? = null,
        /** Everyone's payments, not only the member's (the Family chip). */
        val family: Boolean = false,
    )

    private val _history = MutableStateFlow(HistoryUi())
    val history: StateFlow<HistoryUi> = _history

    init {
        // Open with the last Home and History kept on the phone, marked "as of", until the server answers.
        viewModelScope.launch(Dispatchers.IO) {
            runCatching {
                screenCache.get(CACHE_HOME)?.let { c ->
                    val h = ApiJson.decodeFromString(Home.serializer(), c.json)
                    if (_home.value.home == null) _home.value = _home.value.copy(home = h, asOf = c.atMillis)
                }
                screenCache.get(CACHE_HISTORY)?.let { c ->
                    val tl = ApiJson.decodeFromString(money.agent.core.api.Timeline.serializer(), c.json)
                    val cur = _history.value
                    if (cur.rows.isEmpty() && cur.query.isEmpty() && cur.contextId == null && cur.kind == null) {
                        _history.value = cur.copy(rows = tl.items, days = tl.days, nextCursor = tl.nextCursor, asOf = c.atMillis)
                    }
                }
            }
        }
    }


    /** Loads History from the start for [query], [contextId], [kind] and [family]. */
    fun search(query: String, contextId: Long?, kind: String? = _history.value.kind, family: Boolean = _history.value.family) {
        val q = query.trim()
        _history.value = HistoryUi(query = q, contextId = contextId, kind = kind, loading = true, family = family)
        viewModelScope.launch {
            val next = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext HistoryUi(error = "Register this phone first")
                try {
                    val tl = api.timeline(q, contextId, kind = kind, family = family)
                    if (q.isEmpty() && contextId == null && kind == null && !family) keep(CACHE_HISTORY, ApiJson.encodeToString(money.agent.core.api.Timeline.serializer(), tl))
                    HistoryUi(q, contextId, kind, tl.items, tl.days, tl.nextCursor)
                } catch (e: ApiException) {
                    HistoryUi(q, contextId, kind, error = friendly(e))
                } catch (e: IOException) {
                    // Offline: the last History kept on the phone, when this is the plain list.
                    val kept = if (q.isEmpty() && contextId == null && kind == null && !family) runCatching {
                        screenCache.get(CACHE_HISTORY)?.let { it.atMillis to ApiJson.decodeFromString(money.agent.core.api.Timeline.serializer(), it.json) }
                    }.getOrNull() else null
                    if (kept != null) HistoryUi(q, contextId, kind, kept.second.items, kept.second.days, null, asOf = kept.first)
                    else HistoryUi(q, contextId, kind, error = "Couldn't reach the server")
                } catch (e: kotlinx.coroutines.CancellationException) {
                    throw e
                } catch (e: Exception) {
                    android.util.Log.e("MainViewModel", "history", e)
                    HistoryUi(q, contextId, kind, error = "Couldn't read History. Update the app or try again.")
                }
            }
            val cur = _history.value
            if (cur.query == q && cur.contextId == contextId && cur.kind == kind && cur.family == family) _history.value = next.copy(family = family)
        }
    }

    /** The next page, from where the last one ended. Called as the list nears its end. */
    fun loadOlder() {
        val cur = _history.value
        val cursor = cur.nextCursor ?: return
        if (cur.loading) return
        _history.value = cur.copy(loading = true)
        viewModelScope.launch {
            val next = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext cur
                try {
                    val tl = api.timeline(cur.query, cur.contextId, kind = cur.kind, cursor = cursor, family = cur.family)
                    // A row already shown (a page boundary on a busy day) is kept once.
                    val seen = cur.rows.mapTo(HashSet()) { it.key }
                    cur.copy(rows = cur.rows + tl.items.filter { it.key !in seen }, days = cur.days + tl.days, nextCursor = tl.nextCursor, loading = false)
                } catch (e: Exception) {
                    cur.copy(loading = false, error = (e as? ApiException)?.let(::friendly) ?: "Couldn't reach the server")
                }
            }
            val now = _history.value
            if (now.query == cur.query && now.contextId == cur.contextId && now.kind == cur.kind && now.family == cur.family) _history.value = next
        }
    }

    // ---- Card events: what the member did with each card, for learning ----

    /** When each card was first shown on this phone (this run), for time-to-act. */
    private val firstShown = mutableMapOf<String, Long>()

    /** Queues one card event; it goes up with the next sync. Never fails what the member did. */
    fun logCard(cardId: String, kind: String, event: String, detail: String? = null, untilMillis: Long? = null) {
        val now = System.currentTimeMillis()
        val shown = firstShown[cardId]
        if (event == "shown") {
            if (shown != null) return
            firstShown[cardId] = now
        }
        val row = money.agent.app.data.CardEventRow(
            clientId = "ce-" + UUID.randomUUID(), cardId = cardId, cardKind = kind, event = event,
            detail = detail?.take(200), untilMillis = untilMillis, msToAct = if (event == "shown") null else shown?.let { now - it }, atMillis = now,
        )
        viewModelScope.launch(Dispatchers.IO) { runCatching { cardLog.insert(row) } }
        // Kind, event and time to act only: the detail (chip labels, words) stays on the phone.
        money.agent.app.telemetry.Telemetry.event("card_$event", buildMap {
            put("card_kind", kind)
            row.msToAct?.let { put("ms_to_act", it) }
        })
    }

    private fun logCard(card: HomeCard, event: String, detail: String? = null, untilMillis: Long? = null) =
        logCard(card.id, card.kind, event, detail, untilMillis)

    // ---- Ask ----

    /** One question and what the agent said; [deep] is a "think harder" answer. */
    data class AskTurn(
        val question: String,
        val answer: AskAnswer? = null,
        val loading: Boolean = true,
        val error: String? = null,
        val deep: Boolean = false,
    )

    data class AskUi(val conversationId: Long? = null, val turns: List<AskTurn> = emptyList()) {
        val busy: Boolean get() = turns.lastOrNull()?.loading == true
    }

    private val _ask = MutableStateFlow(AskUi())
    val ask: StateFlow<AskUi> = _ask

    /** Asks the agent; a question after an answer continues the same conversation. */
    fun ask(question: String) {
        val q = question.trim()
        if (q.isEmpty() || _ask.value.busy) return
        _ask.value = _ask.value.copy(turns = _ask.value.turns + AskTurn(q))
        runAsk(q, deep = false)
    }

    /** Asks the last question again with the stronger model, replacing its answer. */
    fun thinkHarder() {
        val cur = _ask.value
        val last = cur.turns.lastOrNull() ?: return
        if (last.loading) return
        _ask.value = cur.copy(turns = cur.turns.dropLast(1) + AskTurn(last.question, deep = true))
        runAsk(last.question, deep = true)
    }

    /** Tries the last question again after an error. */
    fun retryAsk() {
        val cur = _ask.value
        val last = cur.turns.lastOrNull() ?: return
        if (last.loading || last.error == null) return
        _ask.value = cur.copy(turns = cur.turns.dropLast(1) + last.copy(loading = true, error = null))
        runAsk(last.question, last.deep)
    }

    fun newConversation() {
        if (!_ask.value.busy) _ask.value = AskUi()
    }

    private fun runAsk(q: String, deep: Boolean) {
        money.agent.app.telemetry.Telemetry.event("ask_sent", mapOf("deep" to deep, "follow_up" to (_ask.value.conversationId != null)))
        val conv = _ask.value.conversationId
        viewModelScope.launch {
            val (ans, err) = withContext<Pair<AskAnswer?, String?>>(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext null to "Register this phone first"
                try {
                    api.ask(AskRequest(q, conv, deep)) to null
                } catch (e: ApiException) {
                    null to friendly(e)
                } catch (e: IOException) {
                    null to "Couldn't reach the server"
                }
            }
            val cur = _ask.value
            val last = cur.turns.lastOrNull() ?: return@launch
            if (last.question != q || !last.loading) return@launch
            _ask.value = cur.copy(
                conversationId = ans?.conversationId ?: cur.conversationId,
                turns = cur.turns.dropLast(1) + last.copy(answer = ans, loading = false, error = err),
            )
        }
    }

    // ---- Spending analytics ----

    data class SpendingUi(val reports: SpendingReports? = null, val loading: Boolean = false, val error: String? = null)

    private val _spending = MutableStateFlow(SpendingUi())
    val spending: StateFlow<SpendingUi> = _spending

    fun refreshSpending() {
        if (_spending.value.loading) return
        _spending.value = _spending.value.copy(loading = true, error = null)
        viewModelScope.launch {
            _spending.value = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext SpendingUi(error = "Register this phone first")
                try {
                    SpendingUi(reports = api.spending())
                } catch (e: ApiException) {
                    _spending.value.copy(loading = false, error = friendly(e))
                } catch (e: IOException) {
                    _spending.value.copy(loading = false, error = "Couldn't reach the server")
                }
            }
        }
    }

    /** Count [category] as a spend or an obligation ("" back to the default), then reload. */
    fun setSpendClass(category: String, name: String, cls: String) {
        viewModelScope.launch {
            val msg = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext "Register this phone first"
                try {
                    api.setSpendClass(category, cls)
                    when (cls) {
                        "obligation" -> "$name now counts as an obligation"
                        "spend" -> "$name now counts as a spend"
                        else -> "$name is back to its default"
                    }
                } catch (e: ApiException) {
                    friendly(e)
                } catch (e: IOException) {
                    "Couldn't reach the server"
                }
            }
            toast.value = msg
            refreshSpending()
            refreshReview()
        }
    }

    // ---- Weekly review ----

    data class ReviewUi(val review: WeekReview? = null, val loading: Boolean = false, val error: String? = null)

    private val _review = MutableStateFlow(ReviewUi())
    val review: StateFlow<ReviewUi> = _review

    /** A broker funds account line by line, with the broker's reported balances. */
    suspend fun fundsView(registryId: Long): Result<money.agent.core.api.FundsView> = withContext(Dispatchers.IO) {
        val api = engine.api() ?: return@withContext Result.failure(IllegalStateException("Register this phone first"))
        try {
            Result.success(api.fundsView(registryId))
        } catch (e: ApiException) {
            Result.failure(IllegalStateException(if (e.status == 404) "This funds account isn't there any more" else friendly(e)))
        } catch (e: IOException) {
            Result.failure(IllegalStateException("Couldn't reach the server"))
        }
    }

    /** A Coming up row's detail (null with a message when it can't be read). */
    suspend fun dueDetail(ref: String): Result<money.agent.core.api.DueDetail> = withContext(Dispatchers.IO) {
        val api = engine.api() ?: return@withContext Result.failure(IllegalStateException("Register this phone first"))
        try {
            Result.success(api.dueDetail(ref))
        } catch (e: ApiException) {
            Result.failure(IllegalStateException(if (e.status == 404) "This isn't due any more" else friendly(e)))
        } catch (e: IOException) {
            Result.failure(IllegalStateException("Couldn't reach the server"))
        }
    }

    /** "Not expecting it any more" on a refund or reimbursement opened from Coming up. */
    fun cancelDue(obligationId: Long) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        try { api.cancelObligation(obligationId) } catch (e: ApiException) { if (!e.conflict) throw e }
        withContext(Dispatchers.Main) { refreshReview() }
        refreshPlansInner()
        null
    }

    fun refreshReview() {
        if (_review.value.loading) return
        _review.value = _review.value.copy(loading = true, error = null)
        viewModelScope.launch {
            _review.value = withContext(Dispatchers.IO) {
                val api = engine.api() ?: return@withContext ReviewUi(error = "Register this phone first")
                try {
                    ReviewUi(review = api.weekReview())
                } catch (e: ApiException) {
                    _review.value.copy(loading = false, error = friendly(e))
                } catch (e: IOException) {
                    _review.value.copy(loading = false, error = "Couldn't reach the server")
                }
            }
        }
    }

    /** Money still open with someone or something: what the Pending button lists. */

    fun saveQuietHours(q: QuietHours) = settings.saveQuietHours(q)

    private fun work(block: suspend () -> String?) {
        viewModelScope.launch {
            busy.value = true
            message.value = try {
                withContext(Dispatchers.IO) { block() }
            } catch (e: ApiException) {
                friendly(e)
            } catch (e: Exception) {
                money.agent.app.telemetry.Telemetry.error(e, "work")
                e.message ?: e.javaClass.simpleName
            } finally {
                busy.value = false
            }
        }
    }
}

private val ACCOUNT_PATH = Regex("/accounts/(\\d+)")

/** How long a tapped card can still be taken back. */
const val UNDO_MS = 4_000L

/** Obligation states that still wait on money. */
val OPEN_OBLIGATION = setOf("open", "escalated")

/** Inbox kinds shown on the Plans tab; the People tab shows the rest. */
/**
 * The cards People's "To answer" list shows: settling up and Splitwise, the ones it has buttons for.
 * Every other card (statements, broker checks, bills) is on Home with its actions; People used to
 * show the whole inbox but Plans, which put bare statement titles there (Kairav 2026-12-15).
 */
val PEOPLE_KINDS = setOf("settle_up", "splitwise_relink")

val PLANS_KINDS = setOf(
    "context_proposed", "context_question", "context_budget",
    "refund_overdue", "reimbursement_followup", "card_bill_due", "subscription_alert",
    "bill_due", "bill_missed", "bill_jump", "deadline_due", "float_low", "dictation_reminder", "bill_found", "deadline_found",
)

/** The server's {"error": "..."} text, else the status. */
fun friendly(e: ApiException): String {
    val msg = runCatching {
        ApiJson.parseToJsonElement(e.body).let { (it as? JsonObject)?.get("error")?.jsonPrimitive?.content }
    }.getOrNull()
    return when {
        e.status == 403 -> "Only the people on it (or the admin) can change that"
        e.status == 404 -> msg?.takeIf { it != "not found" } ?: "Not found; it may have been removed"
        msg != null -> msg.replaceFirstChar { it.uppercase() }
        else -> "Server error ${e.status}"
    }
}

/** Keys of the screens kept on the phone (screen_cache). */
private const val CACHE_HOME = "home"
private const val CACHE_HISTORY = "history"
