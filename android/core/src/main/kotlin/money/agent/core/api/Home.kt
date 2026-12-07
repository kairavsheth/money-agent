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
)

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
)
