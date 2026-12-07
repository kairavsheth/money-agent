package money.agent.app.capture

import android.content.Context
import android.util.Log
import dagger.hilt.android.qualifiers.ApplicationContext
import kotlinx.coroutines.withTimeoutOrNull
import money.agent.app.data.CaptureDao
import money.agent.app.data.CaptureRow
import money.agent.app.data.Settings
import money.agent.app.nudge.Nudger
import money.agent.app.sync.SyncEngine
import money.agent.app.sync.SyncScheduler
import money.agent.core.CapturePolicy
import money.agent.core.Dedupe
import money.agent.core.ParsedTxn
import money.agent.core.Source
import money.agent.core.api.ApiJson
import money.agent.core.api.SmsBackfill
import java.time.Instant
import java.time.OffsetDateTime
import java.time.ZoneId
import javax.inject.Inject
import javax.inject.Singleton

/**
 * One path for every alert, from the SMS receiver and the notification listener:
 * filter, parse and redact, store encrypted, then nudge within 5 seconds.
 *
 * The nudge comes from the backend's answer when the network gives one in [SYNC_BUDGET_MS] (it
 * carries the proposal and a suggested category); otherwise from the phone's own parse, and the
 * backend's suggestion replaces it in place once the queue drains.
 */
@Singleton
class CaptureProcessor @Inject constructor(
    @ApplicationContext private val context: Context,
    private val policy: CapturePolicy,
    private val captures: CaptureDao,
    private val engine: SyncEngine,
    private val nudger: Nudger,
    private val settings: Settings,
) {
    suspend fun process(source: Source, sender: String, text: String, receivedAtMillis: Long) {
        store(source, sender, text, receivedAtMillis, backfill = false)?.let { finish(it) }
    }

    /**
     * An SMS read back from the inbox: stored and queued like a live one (same client id, so one
     * captured live is skipped), never nudged. True when it was queued.
     */
    suspend fun backfill(sender: String, text: String, receivedAtMillis: Long): Boolean {
        val clientId = CapturePolicy.clientId(Source.SMS, sender, text, receivedAtMillis)
        val hash = clientId.substringAfterLast('-')
        val w = SmsBackfill.WINDOW_MS
        if (captures.countNear("sms", hash, receivedAtMillis - w, receivedAtMillis + w) > 0) return false
        return store(Source.SMS, sender, text, receivedAtMillis, backfill = true) != null
    }

    /** Filters, parses, redacts and stores one alert; the new row's id, or null (not money, or seen). */
    private suspend fun store(source: Source, sender: String, text: String, receivedAtMillis: Long, backfill: Boolean): Long? {
        val receivedAt = OffsetDateTime.ofInstant(Instant.ofEpochMilli(receivedAtMillis), ZoneId.systemDefault())
        val clientId = CapturePolicy.clientId(source, sender, text, receivedAtMillis)
        // A trip switched on now says nothing about an old message.
        val trip = if (backfill) null else settings.contextFor(receivedAt.toLocalDate())
        val captured = policy.capture(source, sender, text, receivedAt, clientId, trip) ?: return null
        val e = captured.event
        val rowId = captures.insert(
            CaptureRow(
                clientId = clientId,
                source = if (source == Source.SMS) "sms" else "notification",
                sender = e.sender,
                rawText = captured.rawText,
                textRedacted = e.textRedacted,
                receivedAt = e.receivedAt,
                receivedAtMillis = receivedAtMillis,
                parsedJson = e.parsed?.let { ApiJson.encodeToString(ParsedTxn.serializer(), it) },
                contextId = e.contextId,
                backfill = backfill,
                nudgeShown = backfill || captured.notice,
            ),
        )
        if (rowId <= 0) return null // the same alert again (a listener re-post); already handled

        e.parsed?.let { parsed ->
            val since = receivedAtMillis - Dedupe.WINDOW.toMillis()
            val recent = captures.parsedSince(since, rowId).mapNotNull { r ->
                val p = r.parsedJson?.let { runCatching { ApiJson.decodeFromString(ParsedTxn.serializer(), it) }.getOrNull() }
                    ?: return@mapNotNull null
                Dedupe.Seen(
                    r.clientId, if (r.source == "sms") Source.SMS else Source.NOTIFICATION, p,
                    OffsetDateTime.ofInstant(Instant.ofEpochMilli(r.receivedAtMillis), ZoneId.systemDefault()),
                )
            }
            Dedupe.findDuplicate(parsed, source, receivedAt, recent)?.let { captures.markDuplicate(rowId, it.clientId) }
        }
        return rowId
    }

    /**
     * Reads again the SMS the backend received unparsed (before the rule engine, or before a rule
     * fitted) and queues the ones that now parse; the backend proposes them from the event it
     * already has. Old ones are never nudged. Returns how many now parse.
     */
    suspend fun rereadUnparsed(limit: Int = 500): Int {
        var n = 0
        for (row in captures.unparsedSms(limit)) {
            val at = OffsetDateTime.ofInstant(Instant.ofEpochMilli(row.receivedAtMillis), ZoneId.systemDefault())
            val parsed = runCatching { policy.reread(row.sender, row.rawText, at) }.getOrNull()
            if (parsed == null) {
                captures.stillUnparsed(row.id)
                continue
            }
            captures.reparsed(row.id, ApiJson.encodeToString(ParsedTxn.serializer(), parsed))
            n++
        }
        return n
    }

    private suspend fun finish(rowId: Long) {
        val synced = withTimeoutOrNull(SYNC_BUDGET_MS) { engine.sync() } == SyncEngine.Outcome.DONE
        val row = captures.byId(rowId) ?: return
        if (!synced || row.state == CaptureRow.STATE_PENDING) {
            if (!row.nudgeShown) nudger.showLocal(row)
            SyncScheduler.syncSoon(context)
        }
        Log.d(TAG, "captured ${row.clientId} parsed=${row.parsedJson != null} synced=$synced")
    }

    companion object {
        private const val TAG = "Capture"
        /** Leaves time to post the nudge inside the 5-second promise. */
        const val SYNC_BUDGET_MS = 3_500L
    }
}
