package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonElement

/** GET /invest/overview: the member's own investments and tax for one financial year. */
@Serializable
data class InvestOverview(
    val fy: String,
    @SerialName("current_fy") val currentFy: String = "",
    val holdings: List<Holding> = emptyList(),
    @SerialName("cost_paise") val costPaise: Long = 0,
    @SerialName("value_paise") val valuePaise: Long = 0,
    @SerialName("gain_paise") val gainPaise: Long = 0,
    val unpriced: Int = 0,
    @SerialName("broker_cash") val brokerCash: List<BrokerCash> = emptyList(),
    val guessed: List<GuessedInstrument> = emptyList(),
    @SerialName("capital_gains") val gains: CapitalGains,
    @SerialName("advance_tax") val advanceTax: AdvanceTax = AdvanceTax(),
    val rules: RuleState = RuleState(),
    @SerialName("previous_fy") val previousFy: String = "",
    @SerialName("previous_fy_sales") val previousFySales: Int = 0,
    /** Tax calculations are on. Off (the default, and older servers), only the CA's inputs show. */
    @SerialName("tax_enabled") val taxEnabled: Boolean = false,
)

@Serializable
data class Holding(
    @SerialName("instrument_id") val instrumentId: Long,
    val name: String,
    val isin: String? = null,
    val pool: String = "",
    val units: String = "",
    @SerialName("cost_paise") val costPaise: Long = 0,
    @SerialName("price_paise") val pricePaise: Long? = null,
    @SerialName("price_on") val priceOn: String? = null,
    @SerialName("value_paise") val valuePaise: Long? = null,
    @SerialName("gain_paise") val gainPaise: Long? = null,
)

@Serializable
data class BrokerCash(val broker: String, val account: String = "", @SerialName("balance_paise") val balancePaise: Long = 0)

@Serializable
data class GuessedInstrument(
    val isin: String,
    val name: String,
    @SerialName("asset_class") val assetClass: String = "",
    val listed: Boolean = false,
    @SerialName("stt_paid") val sttPaid: Boolean = false,
)

@Serializable
data class CapitalGains(
    val fy: String = "",
    val sales: Int = 0,
    val complete: Boolean = false,
    val buckets: List<GainBucket> = emptyList(),
    val blocked: List<BlockedSale> = emptyList(),
    @SerialName("exemption_used_paise") val exemptionUsedPaise: Long = 0,
    @SerialName("exemption_limit_paise") val exemptionLimitPaise: Long = 0,
    @SerialName("total_tax_paise") val totalTaxPaise: Long? = null,
    val warnings: List<String> = emptyList(),
)

@Serializable
data class GainBucket(
    val term: String = "",
    val mode: String = "",
    val rate: String? = null,
    @SerialName("net_paise") val netPaise: Long = 0,
    @SerialName("taxable_paise") val taxablePaise: Long = 0,
    @SerialName("tax_paise") val taxPaise: Long? = null,
)

@Serializable
data class BlockedSale(val instrument: String = "", val reason: String = "")

@Serializable
data class AdvanceTax(
    val blocked: String? = null,
    val instalments: List<Instalment> = emptyList(),
    val next: Instalment? = null,
    @SerialName("tax_so_far_paise") val taxSoFarPaise: Long? = null,
)

@Serializable
data class Instalment(val due: String, @SerialName("cumulative_pct") val cumulativePct: Int)

@Serializable
data class RuleState(val approved: Int = 0, val drafts: Int = 0, @SerialName("can_approve") val canApprove: Boolean = false)

/** GET /tax/rules: draft tax rules waiting for the admin. */
@Serializable
data class TaxRules(val drafts: List<RuleDraft> = emptyList(), @SerialName("can_approve") val canApprove: Boolean = false)

@Serializable
data class RuleDraft(
    val id: Long,
    @SerialName("rule_key") val key: String,
    val description: String = "",
    val value: JsonElement? = null,
    val from: String = "",
    val until: String? = null,
    @SerialName("extracted_by") val extractedBy: String? = null,
    val source: RuleSource = RuleSource(),
    val cited: Boolean = false,
    val replaces: List<ReplacedRule> = emptyList(),
    val alternatives: List<Long> = emptyList(),
    val golden: GoldenTests = GoldenTests(),
    val impact: List<RuleImpact> = emptyList(),
)

@Serializable
data class RuleSource(
    val kind: String = "",
    val title: String = "",
    val url: String? = null,
    val ref: String? = null,
    val quote: String? = null,
)

@Serializable
data class ReplacedRule(val id: Long, val value: JsonElement? = null, val effective: String = "")

@Serializable
data class GoldenTests(val passed: Int = 0, val failed: List<String> = emptyList(), @SerialName("not_run") val notRun: Int = 0)

@Serializable
data class RuleImpact(
    val fy: String,
    val sales: Int = 0,
    @SerialName("now_paise") val nowPaise: Long? = null,
    @SerialName("now_complete") val nowComplete: Boolean = false,
    @SerialName("with_paise") val withPaise: Long? = null,
    @SerialName("with_complete") val withComplete: Boolean = false,
)

/** POST /tax/rules/{id}/approve: the official text the rule is read from, when the draft has none. */
@Serializable
data class RuleApproval(val citation: RuleCitation? = null)

@Serializable
data class RuleCitation(
    val kind: String = "act",
    val title: String,
    val url: String = "",
    val ref: String,
    val passage: String,
)

/** GET /funds/{registry_id}: a broker funds account line by line, and what the broker reported. */
@kotlinx.serialization.Serializable
data class FundsView(
    @kotlinx.serialization.SerialName("registry_id") val registryId: Long,
    val title: String = "",
    @kotlinx.serialization.SerialName("balance_paise") val balancePaise: Long = 0,
    val reports: List<FundsReport> = emptyList(),
    /** Newest first; [FundsLine.balancePaise] is the balance after that line. */
    val lines: List<FundsLine> = emptyList(),
)

@kotlinx.serialization.Serializable
data class FundsReport(
    val date: String,
    @kotlinx.serialization.SerialName("broker_paise") val brokerPaise: Long = 0,
    @kotlinx.serialization.SerialName("books_paise") val booksPaise: Long = 0,
    /** Broker minus books. */
    @kotlinx.serialization.SerialName("gap_paise") val gapPaise: Long = 0,
)

@kotlinx.serialization.Serializable
data class FundsLine(
    @kotlinx.serialization.SerialName("entry_id") val entryId: Long,
    val date: String,
    val text: String = "",
    @kotlinx.serialization.SerialName("amount_paise") val amountPaise: Long = 0,
    @kotlinx.serialization.SerialName("balance_paise") val balancePaise: Long = 0,
)
