package money.agent.app.capture

import android.app.Notification
import android.content.ComponentName
import android.service.notification.NotificationListenerService
import android.service.notification.StatusBarNotification
import dagger.hilt.android.AndroidEntryPoint
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.launch
import money.agent.app.di.AppScope
import money.agent.core.Source
import money.agent.core.templates.TemplateRegistry
import javax.inject.Inject

/**
 * Alerts from bank and UPI apps. Only packages that have a template are read at all; every other
 * app's notifications are ignored without being looked at.
 */
@AndroidEntryPoint
class TxnNotificationListener : NotificationListenerService() {
    @Inject lateinit var processor: CaptureProcessor
    @Inject lateinit var registry: TemplateRegistry
    @Inject @AppScope lateinit var scope: CoroutineScope

    // The system binds this listener itself, so no foreground service is needed to keep it. If a
    // battery saver unbinds it, ask to be bound again (Android rebinds when it can).
    // Bound means notification access is on: tell the server now rather than at the next heartbeat.
    override fun onListenerConnected() {
        money.agent.app.sync.SyncScheduler.reportSoon(this)
    }

    override fun onListenerDisconnected() {
        requestRebind(ComponentName(this, TxnNotificationListener::class.java))
    }

    override fun onNotificationPosted(sbn: StatusBarNotification) {
        if (sbn.packageName !in registry.notificationPackages) return
        val n = sbn.notification
        if (n.flags and Notification.FLAG_GROUP_SUMMARY != 0) return
        if (n.flags and Notification.FLAG_ONGOING_EVENT != 0) return
        val extras = n.extras
        val title = extras.getCharSequence(Notification.EXTRA_TITLE)?.toString().orEmpty()
        val body = (extras.getCharSequence(Notification.EXTRA_BIG_TEXT) ?: extras.getCharSequence(Notification.EXTRA_TEXT))
            ?.toString().orEmpty()
        val text = listOf(title, body).filter { it.isNotBlank() }.joinToString("\n")
        if (text.isBlank()) return
        // postTime is stable across updates of one notification, so a re-post dedupes on client_id.
        val at = sbn.postTime
        scope.launch { processor.process(Source.NOTIFICATION, sbn.packageName, text, at) }
    }
}
