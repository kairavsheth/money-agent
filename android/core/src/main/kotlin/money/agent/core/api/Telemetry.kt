package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** GET /telemetry: where the phone sends usage events and crashes (PostHog). Blank key = off. */
@Serializable
data class TelemetryConfig(
    val key: String = "",
    val host: String = "",
    @SerialName("distinct_id") val distinctId: String = "",
    @SerialName("household_id") val householdId: Long = 0,
)
