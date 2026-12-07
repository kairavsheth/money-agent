package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

// ---- F1: pocket money (allowances) and money requests (backend/allow) ----

@Serializable
data class PocketMoney(
    val id: Long,
    @SerialName("member_id") val memberId: Long,
    val member: String = "",
    @SerialName("payer_member_id") val payerMemberId: Long,
    val payer: String = "",
    @SerialName("amount_paise") val amountPaise: Long,
    val period: String,
    val day: Int,
    @SerialName("budget_paise") val budgetPaise: Long? = null,
    val note: String? = null,
    val status: String = "active",
    @SerialName("period_start") val periodStart: String = "",
    @SerialName("period_end") val periodEnd: String = "",
    /** not_due, approved (to pay), paid, cancelled (skipped). */
    val instalment: String = "not_due",
    @SerialName("spent_paise") val spentPaise: Long = 0,
)

@Serializable
data class PocketMoneys(val allowances: List<PocketMoney> = emptyList())

@Serializable
data class NewAllowance(
    @SerialName("member_id") val memberId: Long,
    @SerialName("amount_paise") val amountPaise: Long,
    val period: String,
    val day: Int? = null,
    @SerialName("budget_paise") val budgetPaise: Long? = null,
    val note: String? = null,
)

@Serializable
data class AllowancePatch(val status: String? = null)

@Serializable
data class MoneyRequest(
    val id: Long,
    val kind: String = "request",
    @SerialName("requester_member_id") val requesterMemberId: Long,
    val requester: String = "",
    @SerialName("approver_member_id") val approverMemberId: Long? = null,
    val approver: String = "",
    @SerialName("amount_paise") val amountPaise: Long,
    val purpose: String = "",
    val status: String = "pending",
    @SerialName("decided_by") val decidedBy: String? = null,
    @SerialName("answer_note") val answerNote: String? = null,
    @SerialName("paid_how") val paidHow: String? = null,
    @SerialName("created_at") val createdAt: String = "",
)

@Serializable
data class MoneyRequests(val requests: List<MoneyRequest> = emptyList())

@Serializable
data class NewMoneyRequest(
    @SerialName("amount_paise") val amountPaise: Long,
    val purpose: String,
    @SerialName("approver_member_id") val approverMemberId: Long? = null,
)
