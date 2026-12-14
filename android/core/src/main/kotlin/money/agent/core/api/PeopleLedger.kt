package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** GET /people/ledger: money with people outside the household, from the member's side. */
@Serializable
data class PeopleLedger(val people: List<LedgerPerson> = emptyList())

@Serializable
data class LedgerPerson(
    val name: String,
    val key: String = "",
    /** Open loans: what they still owe the member, and what the member still owes them. */
    @SerialName("lent_paise") val lentPaise: Long = 0,
    @SerialName("owe_paise") val owePaise: Long = 0,
    @SerialName("lent_since") val lentSince: String? = null,
    @SerialName("owe_since") val oweSince: String? = null,
    /** Their Splitwise balance with the member (+: they owe), kept apart from loans. */
    @SerialName("splitwise_paise") val splitwisePaise: Long = 0,
    @SerialName("gave_them_paise") val gaveThemPaise: Long = 0,
    @SerialName("they_gave_paise") val theyGavePaise: Long = 0,
    val events: List<LedgerEvent> = emptyList(),
    /** A UPI ID of theirs, to pay them back. */
    val vpa: String? = null,
    val last: String = "",
)

@Serializable
data class LedgerEvent(
    val id: Long,
    @SerialName("member_id") val memberId: Long = 0,
    val person: String = "",
    /** lent | borrowed | repaid_to_me | repaid_by_me | forgiven | gift_given | gift_received */
    val kind: String,
    @SerialName("amount_paise") val amountPaise: Long? = null,
    val item: String? = null,
    val occasion: String? = null,
    val on: String,
    @SerialName("due_on") val dueOn: String? = null,
    /** bank | cash | earlier | other */
    val how: String = "bank",
    @SerialName("entry_id") val entryId: Long? = null,
    val shared: Boolean = false,
    val note: String? = null,
    @SerialName("proposal_id") val proposalId: Long? = null,
) {
    /** Added by hand: a note, or a cash gift (deleting gives the cash back). A filed payment is changed from its card. */
    val deletable: Boolean get() = proposalId == null && (entryId == null || (how == "cash" && kind.startsWith("gift")))

    val label: String get() = when (kind) {
        "lent" -> "Lent"
        "borrowed" -> "Borrowed"
        "repaid_to_me" -> "Paid you back"
        "repaid_by_me" -> "You paid back"
        "forgiven" -> "Let go"
        "gift_given" -> "Gift given"
        "gift_received" -> "Gift received"
        else -> kind
    }
}

/** POST /people/loans: a loan or repayment in cash, or one from before the app. */
@Serializable
data class NewLoan(
    val person: String,
    val kind: String,
    @SerialName("amount_paise") val amountPaise: Long,
    /** cash | earlier */
    val how: String,
    val on: String? = null,
    @SerialName("due_on") val dueOn: String? = null,
    val note: String? = null,
)

/**
 * POST /people/gifts: a gift and how it was paid. [how] cash books it from or into the member's cash
 * wallet (it shows in History); bank with [proposalId] files that payment as the gift; bank without one
 * is noted until the payment shows up; none is a thing, with no money here.
 */
@Serializable
data class NewGift(
    val person: String,
    /** given | received */
    val direction: String,
    @SerialName("amount_paise") val amountPaise: Long = 0,
    val item: String? = null,
    val occasion: String? = null,
    val on: String? = null,
    val household: Boolean = false,
    /** cash | bank | none */
    val how: String? = null,
    @SerialName("proposal_id") val proposalId: Long? = null,
)

/** GET /people/gifts/matches: payments that may be the gift being added. */
@Serializable
data class GiftMatches(val matches: List<GiftMatch> = emptyList())

@Serializable
data class GiftMatch(
    @SerialName("proposal_id") val proposalId: Long,
    @SerialName("amount_paise") val amountPaise: Long,
    val on: String,
    val counterparty: String? = null,
    val account: String? = null,
    val category: String? = null,
    @SerialName("same_person") val samePerson: Boolean = false,
)

@Serializable
data class ForgiveLoan(val person: String, @SerialName("amount_paise") val amountPaise: Long = 0)
