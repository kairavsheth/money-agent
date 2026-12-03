package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import money.agent.core.CaptureEvent

@Serializable
data class RegisterRequest(
    @SerialName("invite_code") val inviteCode: String,
    @SerialName("public_key") val publicKey: String,
    @SerialName("key_alg") val keyAlg: String = "p256",
    val label: String,
    @SerialName("fcm_token") val fcmToken: String? = null,
)

@Serializable
data class RegisterResponse(
    @SerialName("device_id") val deviceId: Long,
    @SerialName("member_id") val memberId: Long,
    @SerialName("household_id") val householdId: Long,
)

@Serializable
data class EventsRequest(val events: List<CaptureEvent>)

@Serializable
data class EventResult(
    @SerialName("client_id") val clientId: String,
    val status: String,
    @SerialName("proposal_id") val proposalId: Long? = null,
    @SerialName("nudge_id") val nudgeId: Long? = null,
    val suggested: String? = null,
    val message: String? = null,
    /** The confidence gate posted it to [suggested] without asking (P2): a silent notification with Change. */
    @SerialName("auto_posted") val autoPosted: Boolean = false,
) {
    companion object {
        const val NEW = "new"
        const val DUPLICATE = "duplicate"
        const val UNPARSED = "unparsed"
        const val REJECTED = "rejected"
    }
}

@Serializable
data class EventsResponse(val results: List<EventResult>)

@Serializable
data class Proposal(
    val id: Long,
    @SerialName("occurred_at") val occurredAt: String? = null,
    @SerialName("amount_paise") val amountPaise: Long,
    val direction: String,
    val counterparty: String? = null,
    val account: String? = null,
    val suggested: String? = null,
    @SerialName("nudge_id") val nudgeId: Long? = null,
)

@Serializable
data class ProposalsResponse(val proposals: List<Proposal>)

@Serializable
data class Categories(val expense: List<String> = emptyList(), val income: List<String> = emptyList())

@Serializable
data class Answer(
    @SerialName("proposal_id") val proposalId: Long,
    val action: String,
    val category: String? = null,
    val note: String? = null,
) {
    companion object {
        const val CONFIRM = "confirm"
        const val CHANGE = "change"
        const val REJECT = "reject"
    }
}

@Serializable
data class AnswerResponse(
    @SerialName("proposal_id") val proposalId: Long,
    val status: String,
    @SerialName("entry_id") val entryId: Long? = null,
)

@Serializable
data class Heartbeat(
    @SerialName("app_version") val appVersion: String,
    @SerialName("sms_permission") val smsPermission: Boolean,
    @SerialName("listener_enabled") val listenerEnabled: Boolean,
)
