package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** GET /spending: this week and this month, voluntary spends against usual, obligations apart. */
@Serializable
data class SpendingReports(
    val week: SpendingReport? = null,
    val month: SpendingReport? = null,
)

@Serializable
data class SpendingReport(
    val period: String = "week",
    val from: String = "",
    val to: String = "",
    /** Fewer than 3 earlier weeks or months of history: nothing is called usual yet. */
    val learning: Boolean = true,
    @SerialName("spend_paise") val spendPaise: Long = 0,
    @SerialName("usual_paise") val usualPaise: Long = 0,
    /** up | down | usual | learning */
    val verdict: String = "learning",
    val groups: List<SpendLine> = emptyList(),
    @SerialName("obligation_paise") val obligationPaise: Long = 0,
    @SerialName("usual_obligation_paise") val usualObligationPaise: Long = 0,
    val obligations: List<SpendLine> = emptyList(),
    @SerialName("budget_paise") val budgetPaise: Long = 0,
    val budgets: List<SpendLine> = emptyList(),
    /** Spends in each earlier period, oldest first, then this one. */
    val trend: List<Long> = emptyList(),
    val categories: List<SpendCategory> = emptyList(),
)

@Serializable
data class SpendLine(
    val group: String,
    val name: String,
    val paise: Long = 0,
    @SerialName("usual_paise") val usualPaise: Long = 0,
    val payments: Int = 0,
    /** up | down | new, or null when about usual. */
    val change: String? = null,
    val subs: List<SpendSub> = emptyList(),
    val biggest: List<SpendPay> = emptyList(),
)

@Serializable
data class SpendSub(val name: String, val paise: Long = 0)

@Serializable
data class SpendPay(
    val label: String = "",
    val paise: Long = 0,
    val date: String = "",
    @SerialName("entry_id") val entryId: Long = 0,
)

/** A category and whether it counts as a spend or an obligation ([chosen]: the household said so). */
@Serializable
data class SpendCategory(
    val category: String,
    val name: String,
    @SerialName("class") val cls: String = "spend",
    val chosen: Boolean = false,
)

@Serializable
data class SpendClassChange(val category: String, @SerialName("class") val cls: String)

@Serializable
data class SpendQuiet(val group: String, val days: Int = 30)

@Serializable
data class SpendAck(val category: String? = null, val group: String? = null)
