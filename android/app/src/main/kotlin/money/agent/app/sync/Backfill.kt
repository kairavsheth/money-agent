package money.agent.app.sync

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.provider.Telephony
import android.util.Log
import androidx.core.content.ContextCompat
import androidx.hilt.work.HiltWorker
import androidx.work.BackoffPolicy
import androidx.work.Constraints
import androidx.work.CoroutineWorker
import androidx.work.ExistingWorkPolicy
import androidx.work.NetworkType
import androidx.work.OneTimeWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters
import androidx.work.workDataOf
import dagger.assisted.Assisted
import dagger.assisted.AssistedInject
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import money.agent.app.capture.CaptureProcessor
import money.agent.app.data.CaptureDao
import money.agent.app.data.Settings
import money.agent.core.api.ApiClient
import money.agent.core.api.ApiException
import money.agent.core.api.BackfillReport
import money.agent.core.api.SmsBackfill
import java.io.IOException
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneId
import java.util.concurrent.TimeUnit

/** What this phone's SMS read-back is doing, for the backfill page. */
object BackfillProgress {
    data class State(val runId: Long, val scanned: Int, val captured: Int, val done: Boolean, val note: String? = null)

    private val _state = MutableStateFlow<State?>(null)
    val state: StateFlow<State?> = _state

    internal fun set(s: State) { _state.value = s }

    fun canReadSms(c: Context) =
        ContextCompat.checkSelfPermission(c, Manifest.permission.READ_SMS) == PackageManager.PERMISSION_GRANTED

    /** Reads the SMS inbox back to [since] for [runId] (once per run; a re-run skips what it sent). */
    fun start(context: Context, runId: Long, since: String) {
        val req = OneTimeWorkRequestBuilder<BackfillWorker>()
            .setInputData(workDataOf(BackfillWorker.RUN to runId, BackfillWorker.SINCE to since))
            .setConstraints(Constraints.Builder().setRequiredNetworkType(NetworkType.CONNECTED).build())
            .setBackoffCriteria(BackoffPolicy.EXPONENTIAL, 1, TimeUnit.MINUTES)
            .build()
        WorkManager.getInstance(context).enqueueUniqueWork("backfill-$runId", ExistingWorkPolicy.KEEP, req)
    }

    /**
     * Picks up a run another phone started (at most hourly, or always when [force]): a run this
     * phone hasn't finished is read now.
     */
    fun check(context: Context, api: ApiClient, settings: Settings, force: Boolean = false) {
        val now = System.currentTimeMillis()
        if (!force && now - settings.backfillCheckedMillis < 3600_000L) return
        val run = runCatching { api.backfill().run }.getOrNull() ?: return
        settings.backfillCheckedMillis = now
        if (run.id > settings.backfillDoneRun) start(context, run.id, run.since)
    }
}

/**
 * Reads the phone's SMS inbox back to the run's date. Every message goes through the same filter,
 * parser and redactor as a live one (only bank and payment senders are kept, and only redacted text
 * leaves the phone), is queued for POST /events without a nudge, and is skipped when it was already
 * captured live. Android keeps no history of notifications, so only SMS can be read back.
 */
@HiltWorker
class BackfillWorker @AssistedInject constructor(
    @Assisted context: Context,
    @Assisted params: WorkerParameters,
    private val processor: CaptureProcessor,
    private val captures: CaptureDao,
    private val engine: SyncEngine,
    private val settings: Settings,
) : CoroutineWorker(context, params) {

    override suspend fun doWork(): Result {
        val runId = inputData.getLong(RUN, 0)
        val since = inputData.getString(SINCE)?.let { runCatching { LocalDate.parse(it) }.getOrNull() }
        if (runId <= 0 || since == null) return Result.failure()
        val api = engine.api() ?: return Result.success()
        if (runId <= settings.backfillDoneRun) return Result.success()

        if (!BackfillProgress.canReadSms(applicationContext)) {
            val note = "SMS permission not given: allow it on the backfill page"
            BackfillProgress.set(BackfillProgress.State(runId, 0, 0, done = false, note = note))
            report(api, runId, BackfillReport(0, 0, note = note, done = false))
            return Result.success() // started again from the page once allowed
        }

        val fromMillis = since.atStartOfDay(ZoneId.systemDefault()).toInstant().toEpochMilli()
        var scanned = 0
        var captured = 0
        var oldest: Long? = null
        val cols = arrayOf(Telephony.Sms.ADDRESS, Telephony.Sms.BODY, Telephony.Sms.DATE, Telephony.Sms.DATE_SENT)
        applicationContext.contentResolver.query(
            Telephony.Sms.Inbox.CONTENT_URI, arrayOf(Telephony.Sms.DATE), null, null, "${Telephony.Sms.DATE} ASC",
        )?.use { c -> if (c.moveToFirst()) oldest = c.getLong(0) }
        applicationContext.contentResolver.query(
            Telephony.Sms.Inbox.CONTENT_URI, cols, "${Telephony.Sms.DATE} >= ?", arrayOf(fromMillis.toString()),
            "${Telephony.Sms.DATE} ASC",
        )?.use { c ->
            while (c.moveToNext()) {
                if (isStopped) return Result.retry()
                scanned++
                val sender = c.getString(0).orEmpty()
                val body = c.getString(1).orEmpty()
                if (sender.isEmpty() || body.isEmpty()) continue
                val at = SmsBackfill.timestamp(c.getLong(3), c.getLong(2))
                processor.backfill(sender, body, at)
                if (scanned % PROGRESS_EVERY == 0) {
                    captured = captures.countBackfill(fromMillis)
                    BackfillProgress.set(BackfillProgress.State(runId, scanned, captured, done = false))
                    report(api, runId, BackfillReport(scanned, captured, iso(oldest), done = false))
                }
            }
        }
        captured = captures.countBackfill(fromMillis)
        BackfillProgress.set(BackfillProgress.State(runId, scanned, captured, done = false))

        // Send the queue (POST /events in batches); what doesn't go now goes with the next sync.
        when (engine.sync()) {
            SyncEngine.Outcome.DONE -> {}
            SyncEngine.Outcome.AUTH_FAILED -> return Result.failure()
            else -> return Result.retry()
        }
        if (captures.pendingBackfill() > 0) return Result.retry()
        val note = oldest?.takeIf { it > fromMillis }?.let { "this phone's SMS only go back to ${Instant.ofEpochMilli(it).atZone(ZoneId.systemDefault()).toLocalDate()}" }
        report(api, runId, BackfillReport(scanned, captured, iso(oldest), note, done = true))
        settings.backfillDoneRun = runId
        BackfillProgress.set(BackfillProgress.State(runId, scanned, captured, done = true, note = note))
        Log.i(TAG, "backfill $runId: $scanned SMS read, $captured queued")
        return Result.success()
    }

    private fun iso(millis: Long?): String? = millis?.let { Instant.ofEpochMilli(it).toString() }

    private fun report(api: ApiClient, runId: Long, r: BackfillReport) {
        try {
            api.reportBackfill(runId, r)
        } catch (e: ApiException) {
            Log.w(TAG, "backfill report: ${e.message}")
        } catch (e: IOException) {
            Log.w(TAG, "backfill report: ${e.message}")
        }
    }

    companion object {
        const val RUN = "run"
        const val SINCE = "since"
        private const val TAG = "Backfill"
        private const val PROGRESS_EVERY = 250
    }
}
