package money.agent.app.service

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import money.agent.app.sync.SyncScheduler

class BootReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != Intent.ACTION_BOOT_COMPLETED && intent.action != Intent.ACTION_MY_PACKAGE_REPLACED) return
        KeepAliveService.start(context)
        SyncScheduler.schedulePeriodic(context)
        SyncScheduler.syncSoon(context)
    }
}
