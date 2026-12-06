package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

// ---- Backfill: read every source back to a date (GET/POST /backfill, POST /backfill/{id}/device) ----

@Serializable
data class BackfillRun(
    val id: Long,
    /** YYYY-MM-DD */
    val since: String,
    @SerialName("requested_by") val requestedBy: Long = 0,
    @SerialName("created_at") val createdAt: String? = null,
)

@Serializable
data class BackfillMailbox(
    val id: Long,
    val address: String,
    /** reading | done | waiting | expired */
    val state: String,
    val listed: Int = 0,
    val queued: Int = 0,
    @SerialName("covered_from") val coveredFrom: String? = null,
    val note: String? = null,
)

@Serializable
data class BackfillSplitwise(
    @SerialName("member_id") val memberId: Long,
    val member: String,
    /** waiting | done | expired | pending */
    val state: String,
    val note: String? = null,
)

@Serializable
data class BackfillPhone(
    @SerialName("device_id") val deviceId: Long,
    val label: String = "",
    val member: String = "",
    /** waiting | reading | done */
    val state: String,
    val scanned: Int = 0,
    val captured: Int = 0,
    val oldest: String? = null,
    val note: String? = null,
)

@Serializable
data class BackfillStatus(
    val run: BackfillRun? = null,
    val mailboxes: List<BackfillMailbox> = emptyList(),
    val splitwise: List<BackfillSplitwise> = emptyList(),
    val phones: List<BackfillPhone> = emptyList(),
    /** Every mailbox and Splitwise link has finished (phones report on their own). */
    val done: Boolean = false,
)

@Serializable
data class StartBackfill(val since: String)

@Serializable
data class BackfillReport(
    val scanned: Int,
    val captured: Int,
    val oldest: String? = null,
    val note: String? = null,
    val done: Boolean,
)

/** How the phone reads its SMS inbox back to a date (pure, so it is tested on the JVM). */
object SmsBackfill {
    /**
     * The time a live SMS is captured with is the PDU's service-centre time, which the SMS provider
     * keeps as date_sent; the provider's date is when the phone stored it. Using the same time keeps
     * the capture's client_id identical, so a message captured live is never sent twice.
     */
    fun timestamp(dateSent: Long, date: Long): Long = if (dateSent > 0) dateSent else date

    /** A capture within [WINDOW_MS] of the same sender and text is the same message. */
    const val WINDOW_MS = 2 * 60_000L
}
