package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** POST /ask. [conversationId] continues an earlier answer; [deep] is "think harder". */
@Serializable
data class AskRequest(
    val question: String,
    @SerialName("conversation_id") val conversationId: Long? = null,
    val deep: Boolean = false,
)

/** The agent's answer, with the entries it rests on and questions that might come next. */
@Serializable
data class AskAnswer(
    val answer: String,
    @SerialName("conversation_id") val conversationId: Long? = null,
    @SerialName("entry_ids") val entryIds: List<Long> = emptyList(),
    @SerialName("follow_ups") val followUps: List<String> = emptyList(),
    /** The cited entries as History rows, in the order cited; ones the member can't see are left out. */
    val entries: List<TimelineRow> = emptyList(),
    val model: String? = null,
    /** Drawn under the answer (a total, bars per category): every figure worked out by the server. */
    val blocks: List<Block> = emptyList(),
)

/** GET /review/week: the last 7 days against the 7 before, what falls due, the agent's summary. */
@Serializable
data class WeekReview(
    val from: String,
    val to: String,
    @SerialName("spent_paise") val spentPaise: Long = 0,
    @SerialName("prev_spent_paise") val prevSpentPaise: Long = 0,
    /** Bills, rent, insurance, EMIs, SIPs, staff pay this week: kept out of [spentPaise]. */
    @SerialName("obligation_paise") val obligationPaise: Long = 0,
    @SerialName("income_paise") val incomePaise: Long = 0,
    val payments: Int = 0,
    val categories: List<WeekCategory> = emptyList(),
    val biggest: List<TimelineRow> = emptyList(),
    val due: List<DueItem> = emptyList(),
    val summary: WeekSummary? = null,
)

@Serializable
data class WeekCategory(
    val name: String,
    val paise: Long,
    @SerialName("prev_paise") val prevPaise: Long = 0,
)

/** A bill, deadline or awaited money falling due in the next 14 days, or overdue. */
@Serializable
data class DueItem(
    val kind: String,
    val title: String,
    @SerialName("due_on") val dueOn: String,
    @SerialName("amount_paise") val amountPaise: Long? = null,
    /** The member responsible; empty when it's this phone's member or nobody. */
    val who: String = "",
    val overdue: Boolean = false,
    /** Money coming to the household (a refund), not money to pay. */
    val incoming: Boolean = false,
    /** Opens its detail: GET /due/{ref} ("obligation/12", "bill/3", "deadline/4", "purchase/9"). */
    val ref: String = "",
)

/** GET /due/{ref}: a Coming up item with its facts, the messages it was read from and its payments. */
@Serializable
data class DueDetail(
    val ref: String,
    val kind: String,
    val title: String,
    @SerialName("due_on") val dueOn: String = "",
    @SerialName("amount_paise") val amountPaise: Long? = null,
    val incoming: Boolean = false,
    /** open | overdue | settled | cancelled | done */
    val status: String = "open",
    val note: String = "",
    val facts: List<DueFact> = emptyList(),
    val messages: List<TxnSource> = emptyList(),
    val payments: List<DuePayments> = emptyList(),
    @SerialName("can_cancel") val canCancel: Boolean = false,
    @SerialName("obligation_id") val obligationId: Long? = null,
    /** Where it's kept in the app: "bills" (Coming up, Bills and dues), or empty. */
    val page: String = "",
)

@Serializable
data class DueFact(val label: String, val value: String)

@Serializable
data class DuePayments(val title: String, val rows: List<TimelineRow> = emptyList())

/** The agent's "Your week" card from its Sunday pass. */
@Serializable
data class WeekSummary(
    @SerialName("card_id") val cardId: Long,
    val title: String,
    val body: String,
    @SerialName("entry_ids") val entryIds: List<Long> = emptyList(),
    val entries: List<TimelineRow> = emptyList(),
    val at: String = "",
)
