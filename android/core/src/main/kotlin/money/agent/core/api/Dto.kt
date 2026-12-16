package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import money.agent.core.CaptureEvent

@Serializable
data class RegisterRequest(
    @SerialName("invite_code") val inviteCode: String,
    @SerialName("public_key") val publicKey: String,
    @SerialName("key_alg") val keyAlg: String = "p256",
    val label: String,
    @SerialName("fcm_token") val fcmToken: String? = null,
)

@Serializable
data class RegisterResponse(
    @SerialName("device_id") val deviceId: Long,
    @SerialName("member_id") val memberId: Long,
    @SerialName("household_id") val householdId: Long,
)

@Serializable
data class EventsRequest(val events: List<CaptureEvent>)

@Serializable
data class EventResult(
    @SerialName("client_id") val clientId: String,
    val status: String,
    @SerialName("proposal_id") val proposalId: Long? = null,
    @SerialName("nudge_id") val nudgeId: Long? = null,
    val suggested: String? = null,
    val message: String? = null,
    /** The confidence gate posted it to [suggested] without asking (P2): a silent notification with Change. */
    @SerialName("auto_posted") val autoPosted: Boolean = false,
    /** P3: details | auto_posted | who_made (this phone's member is asked who paid). */
    @SerialName("nudge_kind") val nudgeKind: String? = null,
) {
    companion object {
        const val NEW = "new"
        const val DUPLICATE = "duplicate"
        const val UNPARSED = "unparsed"
        const val REJECTED = "rejected"
    }
}

@Serializable
data class EventsResponse(val results: List<EventResult>)

@Serializable
data class Proposal(
    val id: Long,
    @SerialName("occurred_at") val occurredAt: String? = null,
    @SerialName("amount_paise") val amountPaise: Long,
    val direction: String,
    val counterparty: String? = null,
    val account: String? = null,
    val suggested: String? = null,
    @SerialName("nudge_id") val nudgeId: Long? = null,
    @SerialName("nudge_kind") val nudgeKind: String? = null,
    @SerialName("spent_by_member_id") val spentByMemberId: Long? = null,
    @SerialName("spent_for") val spentFor: String? = null,
)

@Serializable
data class ProposalsResponse(val proposals: List<Proposal>)

@Serializable
data class Categories(
    val expense: List<String> = emptyList(),
    val income: List<String> = emptyList(),
    /** Money put into investments (Assets:Investing:*): offered for money out and money back. */
    val invest: List<String> = emptyList(),
)

@Serializable
data class Answer(
    @SerialName("proposal_id") val proposalId: Long,
    val action: String,
    val category: String? = null,
    val note: String? = null,
    @SerialName("spent_for") val spentFor: String? = null,
    @SerialName("spent_for_member_id") val spentForMemberId: Long? = null,
    @SerialName("spent_by_member_id") val spentByMemberId: Long? = null,
    /** An active plan to put it in; 0 takes it out of any. */
    @SerialName("context_id") val contextId: Long? = null,
    /** Who a shared payment was split with, by name. */
    @SerialName("split_with") val splitWith: List<String>? = null,
    /** The member's Splitwise group it goes in; 0 clears it. */
    @SerialName("split_group_id") val splitGroupId: Long? = null,
    /** An uneven split: name → paise, the member's own share under "me"; adds up to the amount. */
    @SerialName("split_shares") val splitShares: Map<String, Long>? = null,
) {
    companion object {
        const val WHO = "who"
        const val CONFIRM = "confirm"
        const val CHANGE = "change"
        const val REJECT = "reject"
    }
}

@Serializable
data class AnswerResponse(
    @SerialName("proposal_id") val proposalId: Long,
    val status: String,
    @SerialName("entry_id") val entryId: Long? = null,
)

@Serializable
data class Heartbeat(
    @SerialName("app_version") val appVersion: String,
    @SerialName("sms_permission") val smsPermission: Boolean,
    @SerialName("listener_enabled") val listenerEnabled: Boolean,
)

// ---- P3: attribution, balances, contacts, inbox (docs/api.md) ----

object NudgeKind {
    const val DETAILS = "details"
    const val AUTO_POSTED = "auto_posted"
    const val WHO_MADE = "who_made"
}

object SpentFor {
    const val MEMBER = "member"
    const val FAMILY = "family"
    const val SHARED = "shared"
}

@Serializable
data class Member(val id: Long, @SerialName("display_name") val displayName: String, val role: String? = null)

@Serializable
data class Members(val members: List<Member> = emptyList(), val me: Long? = null)

@Serializable
data class Balance(
    @SerialName("debtor_member_id") val debtorMemberId: Long,
    @SerialName("creditor_member_id") val creditorMemberId: Long,
    @SerialName("amount_paise") val amountPaise: Long,
    /** What adds up to it, oldest first: positive adds to what the debtor owes, negative takes from it. */
    val lines: List<BalanceLine> = emptyList(),
)

/** One payment behind a balance, or a transfer between members still to be answered. */
@Serializable
data class BalanceLine(
    /** spend, transfer, or moved (an entry straight between two accounts). */
    val kind: String,
    @SerialName("entry_id") val entryId: Long,
    val date: String,
    val narration: String = "",
    @SerialName("amount_paise") val amountPaise: Long,
    val from: String = "",
    val to: String = "",
    @SerialName("from_member_id") val fromMemberId: Long = 0,
    @SerialName("to_member_id") val toMemberId: Long = 0,
    @SerialName("transfer_id") val transferId: Long = 0,
    /** owed, support, family, none, or empty while unanswered. */
    val counts: String = "",
    /** What a member said it was: loan, paying_back, pocket_money, gift, support, family, own_money, other. */
    val purpose: String = "",
    /** The member's own words with the answer. */
    val note: String = "",
    @SerialName("spent_for") val spentFor: String = "",
)

@Serializable
data class Allowance(
    @SerialName("giver_member_id") val giverMemberId: Long,
    @SerialName("receiver_member_id") val receiverMemberId: Long,
    @SerialName("amount_paise") val amountPaise: Long,
)

@Serializable
data class Balances(
    val balances: List<Balance> = emptyList(),
    val allowances: List<Allowance> = emptyList(),
    val unattributed: Int = 0,
    /** Transfers between members nobody has said are owed or support yet; they count nowhere. */
    val unanswered: List<BalanceLine> = emptyList(),
)

@Serializable
data class InboxItem(
    val id: Long,
    val kind: String,
    val title: String,
    val payload: kotlinx.serialization.json.JsonElement? = null,
    val status: String? = null,
    @SerialName("created_at") val createdAt: String? = null,
)

@Serializable
data class Inbox(val items: List<InboxItem> = emptyList())

/** The member's own Splitwise link (GET/POST/DELETE /splitwise/link). */
@Serializable
data class SplitwiseLink(
    /** none, pending (never linked), active, expired (link again) or revoked (unlinked). */
    val status: String,
    val provider: String? = null,
    /** A link is waiting for the member to finish in the browser. */
    val linking: Boolean = false,
    /** The consent page to open (only right after starting a link). */
    val url: String? = null,
    @SerialName("splitwise_user_id") val splitwiseUserId: Long? = null,
    @SerialName("splitwise_user") val splitwiseUser: String? = null,
    val reason: String? = null,
    @SerialName("linked_at") val linkedAt: String? = null,
    @SerialName("last_synced_at") val lastSyncedAt: String? = null,
) {
    val active: Boolean get() = status == "active"
}

@Serializable
data class ContactIn(
    val name: String,
    @SerialName("phone_sha256") val phoneSha256: String,
    val vpas: List<String> = emptyList(),
    @SerialName("splitwise_user_id") val splitwiseUserId: Long? = null,
    /** The phone contact's nicknames, so the person is found by what they're called. */
    val nicknames: List<String> = emptyList(),
)

@Serializable
data class ContactsRequest(val contacts: List<ContactIn>)

@Serializable
data class ContactVpa(val vpa: String, @SerialName("learned_from") val learnedFrom: String? = null, val confirmed: Boolean = false)

@Serializable
data class Contact(
    val id: Long? = null,
    val name: String,
    @SerialName("phone_sha256") val phoneSha256: String? = null,
    @SerialName("splitwise_user_id") val splitwiseUserId: Long? = null,
    val vpas: List<ContactVpa> = emptyList(),
)

@Serializable
data class Contacts(val contacts: List<Contact> = emptyList())

/** An address a mailbox receives for one member (an alias of a family account). */
@Serializable
data class MailAlias(val address: String, @SerialName("member_id") val memberId: Long = 0, val skip: Boolean = false)

/** One of the household's linked mailboxes (GET /gmail/mailboxes). */
@Serializable
data class Mailbox(
    val id: Long,
    val address: String,
    val label: String = "",
    /** Whose mail it is by default; null when it is the household's. */
    @SerialName("member_id") val memberId: Long? = null,
    val shared: Boolean = false,
    @SerialName("linked_by") val linkedBy: Long? = null,
    /** active, expired (sign in again) or revoked (removed). */
    val status: String,
    val reason: String? = null,
    @SerialName("linked_at") val linkedAt: String? = null,
    @SerialName("last_synced_at") val lastSyncedAt: String? = null,
    val aliases: List<MailAlias> = emptyList(),
)

@Serializable
data class Mailboxes(val configured: Boolean = false, val mailboxes: List<Mailbox> = emptyList())

/** POST /gmail/link: a new mailbox (whose, or shared, and a label), or connectionId to sign one in again. */
@Serializable
data class GmailLinkRequest(
    @SerialName("connection_id") val connectionId: Long? = null,
    @SerialName("member_id") val memberId: Long? = null,
    val shared: Boolean = false,
    val label: String? = null,
)

@Serializable
data class LinkUrl(val url: String)

/** PUT /gmail/mailboxes/{id}: null fields stay as they are; aliases, when set, replaces the list. */
@Serializable
data class MailboxUpdate(
    val label: String? = null,
    @SerialName("member_id") val memberId: Long? = null,
    val shared: Boolean? = null,
    val aliases: List<MailAlias>? = null,
)

/** A sender the household always or never wants read: an address, or a domain and its subdomains. */
@Serializable
data class SenderRule(val id: Long, val pattern: String, val action: String)

@Serializable
data class SenderRuleIn(val pattern: String, val action: String)

@Serializable
data class SenderRules(val senders: List<SenderRule> = emptyList())
