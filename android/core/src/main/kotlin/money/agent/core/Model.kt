package money.agent.core

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

@Serializable
enum class Source { @SerialName("sms") SMS, @SerialName("notification") NOTIFICATION }

@Serializable
enum class Direction { @SerialName("debit") DEBIT, @SerialName("credit") CREDIT }

@Serializable
enum class AccountKind {
    @SerialName("bank") BANK, @SerialName("card") CARD, @SerialName("upi") UPI, @SerialName("wallet") WALLET,
    /** A debit card: its own number, money from a linked bank account (the server books it there). */
    @SerialName("debit_card") DEBIT_CARD,
}

/** What a sender template reads from the unredacted text. Field names follow docs/api.md. */
@Serializable
data class ParsedTxn(
    @SerialName("amount_paise") val amountPaise: Long,
    val direction: Direction,
    @SerialName("account_last4") val accountLast4: String? = null,
    @SerialName("account_kind") val accountKind: AccountKind? = null,
    val reference: String? = null,
    val counterparty: String? = null,
    val vpa: String? = null,
    @SerialName("occurred_at") val occurredAt: String? = null,
    val template: String,
)

/** One captured SMS or notification, as sent to POST /events. */
@Serializable
data class CaptureEvent(
    @SerialName("client_id") val clientId: String,
    val source: Source,
    val sender: String,
    @SerialName("text_redacted") val textRedacted: String,
    @SerialName("received_at") val receivedAt: String,
    @SerialName("place_id") val placeId: Long? = null,
    val parsed: ParsedTxn? = null,
    /** P4: the active context (trip) the member had switched on when this arrived. */
    @SerialName("context_id") val contextId: Long? = null,
    /** Where the phone was when the alert arrived, when location is allowed. */
    val location: LocationFix? = null,
)

/**
 * A coarse location fix (with the member's permission), sent with a capture or in POST /locations.
 * The backend clusters it into a place and drops the raw fix after 30 days.
 */
@Serializable
data class LocationFix(
    val lat: Double,
    val lon: Double,
    @SerialName("accuracy_m") val accuracyM: Int? = null,
    /** RFC 3339. */
    val at: String,
    val area: String? = null,
    val city: String? = null,
    val country: String? = null,
)
