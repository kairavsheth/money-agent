package money.agent.app

import android.app.Application
import androidx.hilt.work.HiltWorkerFactory
import androidx.work.Configuration
import dagger.hilt.android.HiltAndroidApp
import money.agent.app.nudge.Channels
import javax.inject.Inject

@HiltAndroidApp
class MoneyApp : Application(), Configuration.Provider {
    @Inject lateinit var workerFactory: HiltWorkerFactory
    @Inject lateinit var locations: money.agent.app.location.LocationTracker

    override val workManagerConfiguration: Configuration
        get() = Configuration.Builder().setWorkerFactory(workerFactory).build()

    override fun onCreate() {
        super.onCreate()
        Channels.create(this)
        // Free fixes other apps already asked for, while the process lives (KeepAliveService).
        locations.startPassive()
    }
}
