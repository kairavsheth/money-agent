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
import money.agent.app.service.KeepAliveService
import money.agent.app.sync.SyncEngine
import money.agent.app.sync.SyncScheduler
import money.agent.core.QuietHours
import money.agent.core.api.Answer
import money.agent.core.api.Balances
import money.agent.core.api.Contact
import money.agent.core.api.ContactIn
import money.agent.core.api.InboxItem
import money.agent.core.api.Members
import money.agent.core.people.Phones
import money.agent.core.people.Upi
import money.agent.core.api.ApiClient
import money.agent.core.api.ApiException
import money.agent.core.api.Proposal
import money.agent.core.api.RegisterRequest
import java.util.Base64
import javax.inject.Inject

@HiltViewModel
class MainViewModel @Inject constructor(
    private val app: Application,
    val settings: Settings,
    captures: CaptureDao,
    answers: AnswerDao,
    private val engine: SyncEngine,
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
        KeepAliveService.start(app)
        engine.refreshTemplates()
        "Registered as device ${res.deviceId}"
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
        _people.value = People(members, api.balances(), api.inbox().items, api.contacts().contacts)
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

    /** Accepts a UPI ID the server learned from a payment, so it can be paid to. */
    fun confirmVpa(c: Contact, vpa: String) = work {
        val api = engine.api() ?: return@work "Register this phone first"
        val hash = c.phoneSha256 ?: return@work "This contact has no phone; add it again from your contacts"
        api.postContacts(listOf(ContactIn(c.name, hash, listOf(vpa), c.splitwiseUserId)))
        _people.value = _people.value.copy(contacts = api.contacts().contacts)
        null
    }

    fun saveQuietHours(q: QuietHours) = settings.saveQuietHours(q)

    private fun work(block: suspend () -> String?) {
        viewModelScope.launch {
            busy.value = true
            message.value = try {
                withContext(Dispatchers.IO) { block() }
            } catch (e: Exception) {
                e.message ?: e.javaClass.simpleName
            } finally {
                busy.value = false
            }
        }
    }
}
