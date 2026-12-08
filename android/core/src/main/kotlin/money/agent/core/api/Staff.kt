package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** GET /staff: who works for the household, this month's pay for each, and recent records. */
@Serializable
data class StaffList(
    val staff: List<StaffMember> = emptyList(),
    val events: List<StaffEvent> = emptyList(),
    val roles: List<String> = emptyList(),
)

@Serializable
data class StaffMember(
    val id: Long,
    val name: String,
    val role: String,
    @SerialName("employer_member_id") val employerMemberId: Long? = null,
    @SerialName("salary_paise") val salaryPaise: Long? = null,
    @SerialName("pay_day") val payDay: Int? = null,
    /** cash | upi | bank */
    @SerialName("pay_mode") val payMode: String = "cash",
    val vpa: String? = null,
    @SerialName("paid_leave_days") val paidLeaveDays: Double = 4.0,
    @SerialName("deduct_leave") val deductLeave: Boolean = false,
    /** active | left | suggested (found from payments) */
    val status: String = "active",
    @SerialName("advance_outstanding_paise") val advanceOutstandingPaise: Long = 0,
    val due: StaffDue? = null,
)

@Serializable
data class StaffDue(
    val period: String,
    @SerialName("salary_paise") val salaryPaise: Long = 0,
    @SerialName("leave_days") val leaveDays: Double = 0.0,
    @SerialName("leave_cut_paise") val leaveCutPaise: Long = 0,
    @SerialName("recover_paise") val recoverPaise: Long = 0,
    @SerialName("bonus_owed_paise") val bonusOwedPaise: Long = 0,
    @SerialName("net_paise") val netPaise: Long = 0,
    @SerialName("paid_paise") val paidPaise: Long = 0,
    val paid: Boolean = false,
    @SerialName("pay_on") val payOn: String? = null,
)

@Serializable
data class StaffEvent(
    val id: Long,
    @SerialName("staff_id") val staffId: Long,
    /** salary | advance | recovery | bonus | leave | other | unsorted */
    val kind: String,
    @SerialName("amount_paise") val amountPaise: Long? = null,
    val days: Double? = null,
    @SerialName("on_date") val onDate: String,
    /** paid | owed | awaiting | none */
    val status: String = "paid",
)

/** POST /staff and PATCH /staff/{id}: nulls are left as they are. */
@Serializable
data class StaffInput(
    val name: String? = null,
    val role: String? = null,
    @SerialName("salary_paise") val salaryPaise: Long? = null,
    @SerialName("pay_day") val payDay: Int? = null,
    @SerialName("pay_mode") val payMode: String? = null,
    val vpa: String? = null,
    @SerialName("deduct_leave") val deductLeave: Boolean? = null,
    val status: String? = null,
)

@Serializable
data class StaffConfirm(val role: String)
