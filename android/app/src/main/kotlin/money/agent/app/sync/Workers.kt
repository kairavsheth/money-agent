package money.agent.app.sync

import android.content.Context
import androidx.hilt.work.HiltWorker
import androidx.work.BackoffPolicy
import androidx.work.Constraints
import androidx.work.CoroutineWorker
import androidx.work.ExistingPeriodicWorkPolicy
import androidx.work.ExistingWorkPolicy
import androidx.work.NetworkType
import androidx.work.OneTimeWorkRequestBuilder
import androidx.work.PeriodicWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters
import dagger.assisted.Assisted
import dagger.assisted.AssistedInject
import money.agent.app.BuildConfig
import money.agent.app.capture.Health
import money.agent.core.api.ApiException
import money.agent.core.api.Heartbeat
import java.io.IOException
import java.util.concurrent.TimeUnit

@HiltWorker
class SyncWorker @AssistedInject constructor(
    @Assisted context: Context,
    @Assisted params: WorkerParameters,
    private val engine: SyncEngine,
    private val captures: money.agent.app.capture.CaptureProcessor,
) : CoroutineWorker(context, params) {
    override suspend fun doWork(): Result {
        // SMS sent unparsed earlier get a second reading with the rule engine first.
        runCatching { captures.rereadUnparsed() }
        return when (engine.sync()) {
            SyncEngine.Outcome.DONE, SyncEngine.Outcome.NOT_REGISTERED -> Result.success()
            SyncEngine.Outcome.RETRY -> Result.retry()
            SyncEngine.Outcome.AUTH_FAILED -> Result.failure()
        }
    }
}

@HiltWorker
class HeartbeatWorker @AssistedInject constructor(
    @Assisted context: Context,
    @Assisted params: WorkerParameters,
    private val engine: SyncEngine,
    private val settings: money.agent.app.data.Settings,
) : CoroutineWorker(context, params) {
    override suspend fun doWork(): Result {
        val api = engine.api() ?: return Result.success()
        return try {
            PhoneReport.send(applicationContext, api)
            // A heartbeat is also a chance to flush anything the immediate path missed.
            engine.sync()
            // ...and to pick up a backfill another phone of the household started.
            BackfillProgress.check(applicationContext, api, settings)
            Result.success()
        } catch (e: ApiException) {
            if (e.retryable) Result.retry() else Result.failure()
        } catch (e: IOException) {
            Result.retry()
        }
    }
}

/**
 * Tells the server this phone's app version and whether SMS and notification access are on, right
 * away. Queued on app open and resume, after an update and when notification access is switched on,
 * so the "What's being read" page doesn't wait for the 6-hourly heartbeat.
 */
@HiltWorker
class ReportWorker @AssistedInject constructor(
    @Assisted context: Context,
    @Assisted params: WorkerParameters,
    private val engine: SyncEngine,
) : CoroutineWorker(context, params) {
    override suspend fun doWork(): Result {
        val api = engine.api() ?: return Result.success()
        val force = inputData.getBoolean(KEY_FORCE, false)
        return try {
            if (force || PhoneReport.due(applicationContext)) PhoneReport.send(applicationContext, api)
            Result.success()
        } catch (e: ApiException) {
            if (e.retryable) Result.retry() else Result.failure()
        } catch (e: IOException) {
            Result.retry()
        }
    }

    companion object {
        const val KEY_FORCE = "force"
    }
}

/** What the heartbeat says about this phone, and when it was last said. */
object PhoneReport {
    private const val PREFS = "phone_report"
    private const val LAST = "last"
    private const val AT = "at"

    /** Resend at least this often while the app is in use, even with nothing changed. */
    private const val MAX_AGE_MS = 60 * 60 * 1000L

    fun now(c: Context) = Heartbeat(
        appVersion = BuildConfig.VERSION_NAME,
        smsPermission = Health.smsPermission(c),
        listenerEnabled = Health.listenerEnabled(c),
    )

    private fun key(h: Heartbeat) = "${h.appVersion}|${h.smsPermission}|${h.listenerEnabled}"

    /** True when the version or a permission changed since the last report, or it's an hour old. */
    fun due(c: Context, at: Long = System.currentTimeMillis()): Boolean {
        val p = c.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
        return p.getString(LAST, null) != key(now(c)) || at - p.getLong(AT, 0) > MAX_AGE_MS
    }

    fun send(c: Context, api: money.agent.core.api.ApiClient) {
        val h = now(c)
        api.heartbeat(h)
        c.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit()
            .putString(LAST, key(h)).putLong(AT, System.currentTimeMillis()).apply()
    }
}

@HiltWorker
class TemplatesWorker @AssistedInject constructor(
    @Assisted context: Context,
    @Assisted params: WorkerParameters,
    private val engine: SyncEngine,
) : CoroutineWorker(context, params) {
    override suspend fun doWork(): Result = when (engine.refreshTemplates()) {
        SyncEngine.Outcome.RETRY -> Result.retry()
        else -> Result.success()
    }
}

object SyncScheduler {
    private val network = Constraints.Builder().setRequiredNetworkType(NetworkType.CONNECTED).build()

    /**
     * Sends whatever is queued once there is a network. Plain (not expedited) work: expedited work
     * runs as a foreground service on older Android, which shows the app as running.
     */
    fun syncSoon(context: Context) {
        val req = OneTimeWorkRequestBuilder<SyncWorker>()
            .setConstraints(network)
            .setBackoffCriteria(BackoffPolicy.EXPONENTIAL, 30, TimeUnit.SECONDS)
            .build()
        WorkManager.getInstance(context).enqueueUniqueWork("sync", ExistingWorkPolicy.APPEND_OR_REPLACE, req)
    }

    /**
     * Reports this phone's version and permissions once there is a network. Without [force] it
     * only goes out when something changed or the last report is an hour old.
     */
    fun reportSoon(context: Context, force: Boolean = false) {
        val req = OneTimeWorkRequestBuilder<ReportWorker>()
            .setConstraints(network)
            .setInputData(androidx.work.workDataOf(ReportWorker.KEY_FORCE to force))
            .setBackoffCriteria(BackoffPolicy.EXPONENTIAL, 30, TimeUnit.SECONDS)
            .build()
        WorkManager.getInstance(context).enqueueUniqueWork("report", ExistingWorkPolicy.REPLACE, req)
    }

    /** The backstop sync every 15 minutes and the heartbeat every 6 hours (AGENTS.md). */
    fun schedulePeriodic(context: Context) {
        val wm = WorkManager.getInstance(context)
        wm.enqueueUniquePeriodicWork(
            "sync-periodic", ExistingPeriodicWorkPolicy.KEEP,
            PeriodicWorkRequestBuilder<SyncWorker>(15, TimeUnit.MINUTES).setConstraints(network).build(),
        )
        wm.enqueueUniquePeriodicWork(
            "heartbeat", ExistingPeriodicWorkPolicy.KEEP,
            PeriodicWorkRequestBuilder<HeartbeatWorker>(6, TimeUnit.HOURS).setConstraints(network).build(),
        )
        money.agent.app.location.LocationWorker.schedule(context)
        wm.enqueueUniquePeriodicWork(
            "templates", ExistingPeriodicWorkPolicy.KEEP,
            PeriodicWorkRequestBuilder<TemplatesWorker>(1, TimeUnit.DAYS).setConstraints(network).build(),
        )
    }
}
