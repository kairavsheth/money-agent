package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** GET /forecast: the member's own accounts over the next days, from bills, card dues, subscriptions, salary... */
@Serializable
data class Forecast(
    val from: String = "",
    val to: String = "",
    val days: Int = 30,
    val accounts: List<ForecastAccount> = emptyList(),
    @SerialName("start_paise") val startPaise: Long = 0,
    @SerialName("in_paise") val inPaise: Long = 0,
    @SerialName("out_paise") val outPaise: Long = 0,
    @SerialName("end_paise") val endPaise: Long = 0,
    @SerialName("lowest_paise") val lowestPaise: Long = 0,
    @SerialName("lowest_on") val lowestOn: String = "",
    @SerialName("short_paise") val shortPaise: Long = 0,
    @SerialName("short_on") val shortOn: String? = null,
    val items: List<ForecastItem> = emptyList(),
    val points: List<ForecastPoint> = emptyList(),
    @SerialName("set_aside_paise") val setAsidePaise: Long = 0,
    @SerialName("free_paise") val freePaise: Long = 0,
    val notes: List<String> = emptyList(),
    @SerialName("what_if_included") val whatIfIncluded: Boolean = false,
)

@Serializable
data class ForecastAccount(
    @SerialName("account_id") val accountId: Long,
    val name: String,
    val kind: String = "bank",
    @SerialName("balance_paise") val balancePaise: Long = 0,
    @SerialName("as_of") val asOf: String? = null,
)

@Serializable
data class ForecastItem(
    val key: String,
    val on: String,
    /** Signed: money in is positive. */
    @SerialName("amount_paise") val amountPaise: Long,
    val label: String,
    val source: String = "",
    val sure: Boolean = false,
    val overdue: Boolean = false,
)

@Serializable
data class ForecastPoint(val on: String, @SerialName("balance_paise") val balancePaise: Long)

@Serializable
data class ForecastSkip(val key: String, val always: Boolean = false)

/** GET /goals */
@Serializable
data class GoalList(val goals: List<Goal> = emptyList())

@Serializable
data class Goal(
    val id: Long,
    /** savings | sinking */
    val kind: String = "savings",
    val name: String,
    @SerialName("target_paise") val targetPaise: Long,
    @SerialName("due_on") val dueOn: String? = null,
    @SerialName("owner_member_id") val ownerMemberId: Long = 0,
    val owner: String = "",
    val shared: Boolean = false,
    val account: String? = null,
    val recurrence: String = "none",
    val source: String = "member",
    /** suggested | active | reached | dismissed | closed */
    val status: String = "active",
    @SerialName("saved_paise") val savedPaise: Long = 0,
    @SerialName("left_paise") val leftPaise: Long = 0,
    @SerialName("months_left") val monthsLeft: Int = 0,
    @SerialName("monthly_paise") val monthlyPaise: Long = 0,
    @SerialName("this_month_paise") val thisMonthPaise: Long = 0,
    @SerialName("due_this_month_paise") val dueThisMonthPaise: Long = 0,
    @SerialName("on_track") val onTrack: Boolean = true,
    @SerialName("by_member") val byMember: List<GoalShare> = emptyList(),
)

@Serializable
data class GoalShare(@SerialName("member_id") val memberId: Long, val name: String, val paise: Long)

@Serializable
data class GoalInput(
    val name: String,
    @SerialName("target_paise") val targetPaise: Long,
    @SerialName("due_on") val dueOn: String? = null,
    val shared: Boolean = false,
    val kind: String = "savings",
)

@Serializable
data class GoalContribution(@SerialName("amount_paise") val amountPaise: Long)
