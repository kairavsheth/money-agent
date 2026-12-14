package money.agent.app.service

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import money.agent.app.sync.SyncScheduler

class BootReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != Intent.ACTION_BOOT_COMPLETED && intent.action != Intent.ACTION_MY_PACKAGE_REPLACED) return
        SyncScheduler.schedulePeriodic(context)
        SyncScheduler.syncSoon(context)
        // After an update the server should see the new version now, not at the next heartbeat.
        SyncScheduler.reportSoon(context, force = intent.action == Intent.ACTION_MY_PACKAGE_REPLACED)
    }
}
