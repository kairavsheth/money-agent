package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import money.agent.core.LocationFix

/** GET /txn/{entry_id}/sources and GET /proposals/{id}/sources: a transaction and everything behind it. */
@Serializable
data class TxnSources(
    @SerialName("entry_id") val entryId: Long? = null,
    @SerialName("proposal_id") val proposalId: Long? = null,
    val date: String = "",
    val title: String = "",
    /** Negative: spent. */
    @SerialName("amount_paise") val amountPaise: Long = 0,
    /** spend | income | transfer */
    val kind: String = "",
    /** posted | pending | auto_posted | confirmed | edited | rejected */
    val status: String = "",
    val place: TxnPlace? = null,
    val facts: List<TxnFact> = emptyList(),
    val sources: List<TxnSource> = emptyList(),
    /** What the agent matched it with: the refund or bill it closed, the other side of a transfer. */
    val links: List<TxnLink> = emptyList(),
    /** Where the money sits now: one entry of net lines (a payment re-filed many times shows two). */
    val entries: List<TxnEntry> = emptyList(),
    /** The full trail behind it, oldest first: every entry as written, with a plain label. */
    val changes: List<TxnChange> = emptyList(),
    /** Another member's payment, opened to look at: nothing on it can be changed. */
    @SerialName("read_only") val readOnly: Boolean = false,
)

@Serializable
data class TxnLink(
    /** obligation | transfer | broker_funds | fund | booking */
    val kind: String,
    val title: String,
    val detail: String = "",
    /** The other entry, to open. */
    @SerialName("entry_id") val entryId: Long? = null,
    /** auto | you */
    val by: String = "",
)

@Serializable
data class TxnPlace(val label: String, val from: String = "capture")

/** One thing known about the transaction; [from] is a [SourceKind] or you | auto | agent | pattern | account. */
@Serializable
data class TxnFact(val label: String, val value: String, val from: String = "")

@Serializable
data class TxnSource(
    @SerialName("raw_event_id") val rawEventId: Long? = null,
    val kind: String,
    /** created | confirmed | enriched */
    val role: String,
    val at: String = "",
    val title: String = "",
    val text: String = "",
    val member: String = "",
    /** amount, account, merchant, reference, time, date, description, split, place */
    val gave: List<String> = emptyList(),
)

@Serializable
data class TxnEntry(
    val id: Long,
    val date: String,
    val narration: String,
    @SerialName("created_by") val createdBy: String = "",
    val postings: List<TxnPosting> = emptyList(),
)

@Serializable
data class TxnChange(
    val id: Long,
    val date: String,
    val narration: String,
    @SerialName("created_by") val createdBy: String = "",
    val postings: List<TxnPosting> = emptyList(),
    /** Recorded | Undone | "Category Food · Groceries → Food · Dining" | the entry's narration */
    val label: String = "",
)

@Serializable
data class TxnPosting(val account: String, @SerialName("amount_paise") val amountPaise: Long)

/** The source kinds the backend names. */
object SourceKind {
    const val SMS = "sms"
    const val NOTIFICATION = "notification"
    const val EMAIL = "email"
    const val STATEMENT = "statement"
    const val SPLITWISE = "splitwise"
    const val DICTATION = "dictation"
    const val INVESTMENTS = "investments"
    const val MANUAL = "manual"
    const val LOCATION = "location"

    fun label(kind: String): String = when (kind) {
        SMS -> "SMS"
        NOTIFICATION -> "App notification"
        EMAIL -> "Email"
        STATEMENT -> "Statement"
        SPLITWISE -> "Splitwise"
        DICTATION -> "Voice"
        INVESTMENTS -> "Investments"
        LOCATION -> "Location"
        "you" -> "You"
        "auto" -> "Learned"
        "agent" -> "Agent"
        "pattern" -> "Past answers"
        "account" -> "Account setting"
        else -> "By hand"
    }

    fun role(role: String, gave: List<String>): String = when (role) {
        "created" -> "Recorded it"
        "confirmed" -> "Confirmed it"
        else -> when {
            "place" in gave -> "Added the place"
            "split" in gave -> "Added the split"
            "investment" in gave -> "Fund house confirmed"
            "refund" in gave -> "Refund notice"
            "booking" in gave -> "The booking"
            gave.any { it in setOf("card_bill", "subscription", "settlement", "reimbursement", "return_window") } -> "Opened the reminder this closed"
            else -> "Added details"
        }
    }
}

/** POST /locations. */
@Serializable
data class LocationBatch(val fixes: List<LocationFix>)

@Serializable
data class LocationsStored(val stored: Int = 0)
