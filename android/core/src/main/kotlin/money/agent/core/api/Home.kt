package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonElement

/** GET /home: the one screen. The server decides the cards and their buttons; the phone draws them. */
@Serializable
data class Home(
    val glance: List<Glance> = emptyList(),
    val cards: List<HomeCard> = emptyList(),
)

@Serializable
data class Glance(
    /** month | context | people */
    val key: String,
    val label: String,
    @SerialName("value_paise") val valuePaise: Long = 0,
    @SerialName("budget_paise") val budgetPaise: Long? = null,
    @SerialName("context_id") val contextId: Long? = null,
    val note: String? = null,
)

@Serializable
data class HomeCard(
    /** Stable across refreshes, so a card hidden on the phone stays hidden. */
    val id: String,
    val kind: String = "",
    val tag: String = "",
    val title: String,
    val body: String? = null,
    val at: String? = null,
    val actions: List<CardAction> = emptyList(),
    /** Set on a transaction card: the payment, and the choices that fit it. */
    val txn: CardTxn? = null,
    /** The card also takes an answer in words: {"text": "..."} goes to [CardReplyTarget.path]. */
    val reply: CardReplyTarget? = null,
) {
    /** The registry account an account card is about (from its edit action). */
    val accountId: Long? get() = actions.firstOrNull { it.type == CardAction.EDIT_ACCOUNT && (it.accountId ?: 0) > 0 }?.accountId
}

/** A choice on a card: [key] goes back to the server, [label] is what the member reads. */
@Serializable
data class CardOption(val key: String, val label: String)

/** A payment as a card shows it. Tapping an option answers it; anything else is said in words. */
@Serializable
data class CardTxn(
    @SerialName("proposal_id") val proposalId: Long,
    val status: String = "pending",
    @SerialName("amount_paise") val amountPaise: Long,
    val direction: String = "debit",
    val merchant: String = "",
    val account: String = "",
    val via: String = "",
    val at: String? = null,
    val category: String? = null,
    @SerialName("category_label") val categoryLabel: String? = null,
    val guessed: Boolean = false,
    val note: String? = null,
    /** me | family | shared | member:<id> */
    val `for`: String? = null,
    @SerialName("context_id") val contextId: Long? = null,
    @SerialName("split_with") val splitWith: List<String> = emptyList(),
    @SerialName("split_group_id") val splitGroupId: Long? = null,
    @SerialName("split_group") val splitGroup: String? = null,
    /** Answers to "Split with who?": "group:<id>" (the member's Splitwise groups) and "person:<name>". */
    @SerialName("split_options") val splitOptions: List<CardOption> = emptyList(),
    val question: String = "",
    @SerialName("category_options") val categoryOptions: List<CardOption> = emptyList(),
    @SerialName("for_options") val forOptions: List<CardOption> = emptyList(),
    val contexts: List<CardOption> = emptyList(),
    val editable: Boolean = true,
    /** Kinds of source behind it ([SourceKind]), drawn as small icons. */
    val sources: List<String> = emptyList(),
    val place: String? = null,
) {
    val isSpend: Boolean get() = direction == "debit"
    val filed: Boolean get() = status == "confirmed" || status == "edited" || status == "auto_posted"

    /** The answer that files it as [category] for [forKey] (me | family | shared | member:<id>). */
    fun answer(
        category: String?,
        forKey: String?,
        contextId: Long?,
        note: String? = null,
        splitWith: List<String>? = null,
        splitGroupId: Long? = null,
    ): Answer {
        val (spentFor, member) = when {
            forKey == null || !isSpend -> null to null
            forKey == "me" -> SpentFor.MEMBER to null
            forKey.startsWith("member:") -> SpentFor.MEMBER to forKey.removePrefix("member:").toLongOrNull()
            else -> forKey to null
        }
        val chosen = category ?: this.category
        val keep = chosen != null && chosen == this.category
        return Answer(
            proposalId = proposalId,
            // Keeping what's there confirms it (the guess, the auto-post or what was filed before).
            action = if (keep) Answer.CONFIRM else Answer.CHANGE,
            category = if (keep) null else chosen,
            note = note,
            spentFor = spentFor,
            spentForMemberId = member,
            contextId = contextId ?: if (this.contextId != null) 0L else null,
            splitWith = splitWith?.takeIf { it.isNotEmpty() },
            splitGroupId = splitGroupId,
        )
    }
}

@Serializable
data class CardReplyTarget(val method: String = "POST", val path: String, val placeholder: String? = null)

/** What the server made of a reply in words: done or answer is shown; question is asked on the card. */
@Serializable
data class CardReply(
    val filed: Boolean = false,
    val done: String? = null,
    val question: String? = null,
    val answer: String? = null,
) {
    /** The card has nothing more to ask. */
    val finished: Boolean get() = filed || done != null || (answer != null && question == null)
}

@Serializable
data class ReplyText(val text: String)

@Serializable
data class CardAction(
    val label: String,
    val primary: Boolean = false,
    val type: String,
    val method: String? = null,
    val path: String? = null,
    val body: JsonElement? = null,
    @SerialName("proposal_id") val proposalId: Long? = null,
    val vpa: String? = null,
    val payee: String? = null,
    @SerialName("amount_paise") val amountPaise: Long? = null,
    val note: String? = null,
    val text: String? = null,
    val hours: Int? = null,
    @SerialName("account_id") val accountId: Long? = null,
    /** [CALENDAR]: the all-day event's date, YYYY-MM-DD. */
    val date: String? = null,
    /** For [OPEN]: which screen ("invest"). */
    val page: String? = null,
    /** What to show once it worked. */
    val done: String? = null,
    /** The card goes away once it worked. */
    val clears: Boolean = false,
) {
    companion object {
        const val CALL = "call"
        const val CHANGE = "change"
        const val PAY = "pay"
        const val COPY = "copy"
        const val LINK_SPLITWISE = "link_splitwise"
        /** POST /gmail/link with [body] (connection_id), then open the returned url. */
        const val LINK_GMAIL = "link_gmail"
        const val SNOOZE = "snooze"
        /** Opens the account editor for [accountId] (none: a new account). */
        const val EDIT_ACCOUNT = "edit_account"
        /** Opens the phone's calendar app on an all-day event: [text] on [date], [note] as its description. */
        const val CALENDAR = "calendar"
        /** Opens one of the phone's screens: [page]. */
        const val OPEN = "open"
    }
}

/** GET /timeline: History and search. */
@Serializable
data class Timeline(
    val items: List<TimelineRow> = emptyList(),
    @SerialName("next_before") val nextBefore: String? = null,
)

@Serializable
data class TimelineRow(
    val key: String,
    @SerialName("entry_id") val entryId: Long,
    val date: String,
    val narration: String,
    val category: String = "",
    val account: String = "",
    /** Negative: spent. Positive: came in, or moved between accounts. */
    @SerialName("amount_paise") val amountPaise: Long,
    /** spend | income | transfer */
    val kind: String,
    val contexts: List<String> = emptyList(),
    /** Kinds of source behind it ([SourceKind]), drawn as small icons. */
    val sources: List<String> = emptyList(),
    /** Where it happened, e.g. "Koregaon Park, Pune". */
    val place: String? = null,
    /** The member's own captured payment behind it, which they can change. */
    @SerialName("proposal_id") val proposalId: Long? = null,
    /** How many comments the household left on it. */
    val comments: Int = 0,
)

/** A comment on a transaction; [note] marks the note said or typed when it was filed. */
@Serializable
data class TxnComment(
    val id: Long = 0,
    @SerialName("member_id") val memberId: Long = 0,
    val author: String = "",
    val body: String,
    val at: String = "",
    val mine: Boolean = false,
    val note: Boolean = false,
)

@Serializable
data class TxnComments(val comments: List<TxnComment> = emptyList())

@Serializable
data class CommentText(val text: String)

/** One household member on a payment's "Ask" row: whether they were asked, and why they see it. */
@Serializable
data class AskMember(
    @SerialName("member_id") val memberId: Long,
    val name: String = "",
    /** "" not asked, pending, answered, shared (sees it, nothing asked). */
    val status: String = "",
    /** asked, order (the order email reached them), repeat (the alert reached them too). */
    val why: String = "",
)

@Serializable
data class AskMembers(val members: List<AskMember> = emptyList())

@Serializable
data class AskMemberRequest(@SerialName("member_id") val memberId: Long, val text: String = "")

/** A posted transaction's detail: what can be changed on it outside a card (a Splitwise share). */
@Serializable
data class TxnView(
    @SerialName("entry_id") val entryId: Long,
    @SerialName("proposal_id") val proposalId: Long? = null,
    val date: String = "",
    val narration: String = "",
    @SerialName("amount_paise") val amountPaise: Long = 0,
    val category: String? = null,
    @SerialName("category_label") val categoryLabel: String? = null,
    val splitwise: Boolean = false,
    @SerialName("splitwise_note") val splitwiseNote: String? = null,
    @SerialName("can_categorise") val canCategorise: Boolean = false,
    @SerialName("category_options") val categoryOptions: List<CardOption> = emptyList(),
    val budgets: List<CardOption> = emptyList(),
    @SerialName("context_ids") val contextIds: List<Long> = emptyList(),
    val comments: Int = 0,
)

@Serializable
data class CategoryChoice(val category: String)

@Serializable
data class CategorySet(val category: String = "", @SerialName("category_label") val categoryLabel: String = "", val done: String = "")
