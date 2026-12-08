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
            api.heartbeat(
                Heartbeat(
                    appVersion = BuildConfig.VERSION_NAME,
                    smsPermission = Health.smsPermission(applicationContext),
                    listenerEnabled = Health.listenerEnabled(applicationContext),
                ),
            )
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
