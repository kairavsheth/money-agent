package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** GET /invest/income: the member's SIPs, a year's dividends, recent IPO bids and the year's AIS check. */
@Serializable
data class InvestIncome(
    val fy: String = "",
    val sips: List<Sip> = emptyList(),
    @SerialName("sip_monthly_paise") val sipMonthlyPaise: Long = 0,
    val dividends: List<DividendRow> = emptyList(),
    @SerialName("dividend_gross_paise") val dividendGrossPaise: Long = 0,
    @SerialName("dividend_tds_paise") val dividendTdsPaise: Long = 0,
    val ipos: List<IpoRow> = emptyList(),
    val ais: AisSummary = AisSummary(),
)

@Serializable
data class Sip(
    val id: Long,
    val scheme: String,
    @SerialName("amount_paise") val amountPaise: Long? = null,
    @SerialName("day_of_month") val dayOfMonth: Int? = null,
    val status: String = "active",
    @SerialName("last_paid_on") val lastPaidOn: String? = null,
    @SerialName("next_due_on") val nextDueOn: String? = null,
    @SerialName("missed_last_year") val missed: Int = 0,
)

@Serializable
data class DividendRow(
    val id: Long,
    val company: String,
    val status: String,
    @SerialName("pay_date") val payDate: String? = null,
    @SerialName("gross_paise") val grossPaise: Long? = null,
    @SerialName("tds_paise") val tdsPaise: Long? = null,
    @SerialName("net_paise") val netPaise: Long? = null,
)

@Serializable
data class IpoRow(
    val id: Long,
    val company: String,
    val status: String,
    @SerialName("applied_on") val appliedOn: String = "",
    @SerialName("blocked_paise") val blockedPaise: Long? = null,
    @SerialName("shares_allotted") val shares: Int? = null,
    @SerialName("debited_paise") val debitedPaise: Long? = null,
    @SerialName("still_blocked") val stillBlocked: Boolean = false,
)

@Serializable
data class AisSummary(
    val fy: String = "",
    val imported: Boolean = false,
    @SerialName("imported_at") val importedAt: String? = null,
    val checks: List<AisCheck> = emptyList(),
    @SerialName("ais_tds_paise") val tdsPaise: Long = 0,
    @SerialName("open_mismatches") val open: Int = 0,
)

@Serializable
data class AisCheck(
    val id: Long,
    val what: String = "",
    val source: String? = null,
    @SerialName("ais_paise") val aisPaise: Long,
    @SerialName("ours_paise") val oursPaise: Long,
    val status: String,
)

@Serializable
data class AisAnswer(val right: String)
