package money.agent.app.location

import android.content.Context
import androidx.hilt.work.HiltWorker
import androidx.work.CoroutineWorker
import androidx.work.ExistingPeriodicWorkPolicy
import androidx.work.PeriodicWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters
import dagger.assisted.Assisted
import dagger.assisted.AssistedInject
import money.agent.app.sync.SyncEngine
import java.util.concurrent.TimeUnit

/**
 * About every 30 minutes: one low-power fix (skipped when a recent one is kept) and an upload, so
 * payments the phone never saw an alert for (emailed alerts, statements) can still be placed.
 */
@HiltWorker
class LocationWorker @AssistedInject constructor(
    @Assisted context: Context,
    @Assisted params: WorkerParameters,
    private val tracker: LocationTracker,
    private val engine: SyncEngine,
) : CoroutineWorker(context, params) {
    override suspend fun doWork(): Result {
        if (!tracker.permitted()) return Result.success()
        tracker.startPassive()
        tracker.refresh()
        val api = engine.api() ?: return Result.success()
        return runCatching { tracker.upload(api) }.fold({ Result.success() }, { Result.retry() })
    }

    companion object {
        fun schedule(context: Context) {
            WorkManager.getInstance(context).enqueueUniquePeriodicWork(
                "location", ExistingPeriodicWorkPolicy.KEEP,
                PeriodicWorkRequestBuilder<LocationWorker>(30, TimeUnit.MINUTES).build(),
            )
        }
    }
}
