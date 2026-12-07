package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** GET /subscriptions: what the member pays every month or year, and every autopay on their accounts. */
@Serializable
data class SubscriptionList(
    val subscriptions: List<Subscription> = emptyList(),
    val mandates: List<Mandate> = emptyList(),
    /** Active subscriptions per month (a yearly one as a twelfth). */
    @SerialName("monthly_paise") val monthlyPaise: Long = 0,
)

@Serializable
data class Subscription(
    val id: Long,
    val name: String,
    val recurrence: String = "monthly",
    @SerialName("amount_paise") val amountPaise: Long? = null,
    @SerialName("next_charge") val nextCharge: String? = null,
    @SerialName("year_charges") val yearCharges: Int = 0,
    @SerialName("year_paise") val yearPaise: Long = 0,
    @SerialName("trial_ends_on") val trialEndsOn: String? = null,
    @SerialName("new_price_paise") val newPricePaise: Long? = null,
    @SerialName("new_price_from") val newPriceFrom: String? = null,
    @SerialName("split_with") val splitWith: List<String> = emptyList(),
    @SerialName("split_group") val splitGroup: String? = null,
    /** "using" or "cancel" once the member said; null before. */
    val verdict: String? = null,
    /** The autopay kind behind it, when known. */
    val mandate: String? = null,
    val member: String = "",
)

@Serializable
data class Mandate(
    val id: Long,
    val payee: String,
    /** upi_autopay | emandate | standing_instruction | card | autopay */
    val kind: String,
    val account: String? = null,
    @SerialName("amount_paise") val amountPaise: Long? = null,
    val recurrence: String? = null,
    /** active | paused | revoked */
    val status: String,
    @SerialName("last_charged_on") val lastChargedOn: String? = null,
    val charges: Int = 0,
    @SerialName("subscription_id") val subscriptionId: Long? = null,
)

/** PUT /subscriptions/{id}: still using it, cancelling it, or who every charge is split with. */
@Serializable
data class SubscriptionUpdate(
    val verdict: String? = null,
    @SerialName("split_with") val splitWith: List<String>? = null,
)

@Serializable
data class SubscriptionUpdated(val id: Long, val updated: Boolean = true)
