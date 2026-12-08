package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject

// ---- P4: obligations, contexts and bookings, dictation, floats, bills, deadlines (docs/api.md) ----

@Serializable
data class Obligation(
    val id: Long,
    @SerialName("member_id") val memberId: Long? = null,
    val kind: String,
    val title: String = "",
    @SerialName("expected_paise") val expectedPaise: Long? = null,
    @SerialName("due_from") val dueFrom: String? = null,
    @SerialName("due_by") val dueBy: String? = null,
    val counterparty: String? = null,
    val status: String = "open",
    @SerialName("opened_by") val openedBy: String? = null,
    @SerialName("created_at") val createdAt: String? = null,
    @SerialName("closed_at") val closedAt: String? = null,
)

@Serializable
data class Obligations(val obligations: List<Obligation> = emptyList())

@Serializable
data class NewObligation(
    val kind: String,
    val counterparty: String,
    @SerialName("expected_paise") val expectedPaise: Long? = null,
    @SerialName("due_from") val dueFrom: String? = null,
    @SerialName("due_by") val dueBy: String? = null,
    val reference: String? = null,
    @SerialName("context_id") val contextId: Long? = null,
    @SerialName("client_ref") val clientRef: String,
)

@Serializable
data class Created(val id: Long, val new: Boolean = true)

@Serializable
data class ContextEntry(
    @SerialName("entry_id") val entryId: Long,
    val date: String,
    val narration: String = "",
    @SerialName("amount_paise") val amountPaise: Long,
    @SerialName("set_by") val setBy: String? = null,
)

@Serializable
data class MoneyContext(
    val id: Long,
    val kind: String = "trip",
    val name: String,
    @SerialName("starts_on") val startsOn: String? = null,
    @SerialName("ends_on") val endsOn: String? = null,
    val status: String,
    @SerialName("budget_paise") val budgetPaise: Long? = null,
    val reimbursable: Boolean = false,
    @SerialName("proposed_from") val proposedFrom: String? = null,
    @SerialName("member_ids") val memberIds: List<Long> = emptyList(),
    val places: List<String> = emptyList(),
    @SerialName("spent_paise") val spentPaise: Long = 0,
    @SerialName("pct_spent") val pctSpent: Long? = null,
    @SerialName("days_left") val daysLeft: Int? = null,
    val summary: String = "",
    val entries: List<ContextEntry> = emptyList(),
) {
    companion object {
        const val PROPOSED = "proposed"
        const val ACTIVE = "active"
    }
}

@Serializable
data class Contexts(val contexts: List<MoneyContext> = emptyList())

@Serializable
data class NewContext(
    val name: String,
    val kind: String = "trip",
    @SerialName("starts_on") val startsOn: String? = null,
    @SerialName("ends_on") val endsOn: String? = null,
    @SerialName("budget_paise") val budgetPaise: Long? = null,
    val places: List<String> = emptyList(),
)

@Serializable
data class ContextAction(val context: MoneyContext, @SerialName("reimbursement_obligation_id") val reimbursementObligationId: Long? = null)

@Serializable
data class EntryIds(@SerialName("entry_ids") val entryIds: List<Long>)

@Serializable
data class Booking(
    val id: Long,
    val kind: String,
    val provider: String? = null,
    val pnr: String? = null,
    @SerialName("starts_on") val startsOn: String? = null,
    @SerialName("ends_on") val endsOn: String? = null,
    val origin: String? = null,
    val destination: String? = null,
    @SerialName("amount_paise") val amountPaise: Long? = null,
    @SerialName("cancellation_terms") val cancellationTerms: String? = null,
    val status: String? = null,
    @SerialName("refund_paise") val refundPaise: Long? = null,
    @SerialName("context_id") val contextId: Long? = null,
)

@Serializable
data class Bookings(val bookings: List<Booking> = emptyList())

@Serializable
data class DictationText(
    @SerialName("client_id") val clientId: String,
    val transcript: String,
    @SerialName("recorded_at") val recordedAt: String,
)

/** The confirm card. [parsed] stays raw JSON so edits can be merged over it and sent back as is. */
@Serializable
data class DictationCard(
    val id: Long,
    val status: String,
    val transcript: String = "",
    @SerialName("parsed_by") val parsedBy: String? = null,
    val parsed: JsonObject? = null,
    val outcome: String? = null,
    val result: JsonElement? = null,
) {
    companion object {
        const val DONE = "done"
        const val NEEDS_CONFIRM = "needs_confirm"
        const val NOT_UNDERSTOOD = "not_understood"
    }
}

@Serializable
data class DictationConfirm(val reject: Boolean = false, val edits: JsonObject? = null)

@Serializable
data class CashFloat(
    val id: Long,
    @SerialName("giver_member_id") val giverMemberId: Long,
    @SerialName("holder_member_id") val holderMemberId: Long,
    @SerialName("amount_paise") val amountPaise: Long,
    @SerialName("left_paise") val leftPaise: Long,
    @SerialName("pending_paise") val pendingPaise: Long = 0,
    val low: Boolean = false,
    @SerialName("opened_on") val openedOn: String? = null,
    val status: String,
)

@Serializable
data class Floats(val floats: List<CashFloat> = emptyList())

@Serializable
data class NewFloat(@SerialName("holder_member_id") val holderMemberId: Long, @SerialName("amount_paise") val amountPaise: Long)

@Serializable
data class CloseFloat(val action: String, val note: String? = null)

@Serializable
data class Bill(
    val id: Long,
    val kind: String,
    val name: String,
    @SerialName("payer_member_id") val payerMemberId: Long,
    @SerialName("expected_paise") val expectedPaise: Long? = null,
    val cadence: String = "monthly",
    @SerialName("due_day") val dueDay: Int = 0,
    @SerialName("next_due_on") val nextDueOn: String? = null,
    @SerialName("last_paid_paise") val lastPaidPaise: Long? = null,
    @SerialName("last_paid_on") val lastPaidOn: String? = null,
    val active: Boolean = true,
    /** manual | found (read from the biller's email or SMS, or from payments). */
    val source: String = "manual",
    /** The latest bill the biller sent. */
    @SerialName("billed_paise") val billedPaise: Long? = null,
    @SerialName("billed_due_on") val billedDueOn: String? = null,
)

@Serializable
data class Bills(val bills: List<Bill> = emptyList())

@Serializable
data class NewBill(
    val kind: String,
    val name: String,
    @SerialName("expected_paise") val expectedPaise: Long? = null,
    val cadence: String = "monthly",
    @SerialName("due_day") val dueDay: Int,
    @SerialName("match_words") val matchWords: List<String> = emptyList(),
)

@Serializable
data class Deadline(
    val id: Long,
    val kind: String,
    val title: String,
    @SerialName("responsible_member_id") val responsibleMemberId: Long,
    @SerialName("due_on") val dueOn: String,
    val recurrence: String = "none",
    @SerialName("amount_paise") val amountPaise: Long? = null,
    val notes: String = "",
    val status: String = "active",
    /** manual | found (read from an email or SMS). */
    val source: String = "manual",
)

@Serializable
data class Deadlines(val deadlines: List<Deadline> = emptyList())

@Serializable
data class NewDeadline(
    val kind: String,
    val title: String,
    @SerialName("due_on") val dueOn: String,
    val recurrence: String = "none",
    @SerialName("amount_paise") val amountPaise: Long? = null,
)
