package money.agent.app.nudge

import android.Manifest
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.content.ContextCompat
import dagger.hilt.android.qualifiers.ApplicationContext
import money.agent.app.R
import money.agent.app.data.CaptureDao
import money.agent.app.data.CaptureRow
import money.agent.app.data.Settings
import money.agent.core.Money
import money.agent.core.NudgePolicy
import money.agent.core.NudgeStyle
import money.agent.core.ParsedTxn
import money.agent.core.api.ApiJson
import money.agent.core.api.EventResult
import java.time.LocalTime
import javax.inject.Inject
import javax.inject.Singleton

object Channels {
    const val NUDGE = "nudge"
    const val NUDGE_QUIET = "nudge_quiet"
    const val STATUS = "status"

    fun create(context: Context) {
        val nm = context.getSystemService(NotificationManager::class.java)
        nm.createNotificationChannels(
            listOf(
                NotificationChannel(NUDGE, "Transaction nudges", NotificationManager.IMPORTANCE_HIGH).apply {
                    description = "Asks about a payment the moment it lands"
                },
                NotificationChannel(NUDGE_QUIET, "Quiet-hours nudges", NotificationManager.IMPORTANCE_LOW).apply {
                    description = "The same questions during quiet hours, without sound"
                },
                NotificationChannel(STATUS, "Capture status", NotificationManager.IMPORTANCE_MIN).apply {
                    description = "Shown while capture is running"
                    setShowBadge(false)
                },
            ),
        )
    }
}

/**
 * Posts and updates the "what was this?" notification for a debit. The notification id is tied to
 * the capture row, so the local nudge (shown before the backend answers) and the backend's version
 * (with a suggested category) are the same notification, and an update never alerts twice.
 */
@Singleton
class Nudger @Inject constructor(
    @ApplicationContext private val context: Context,
    private val settings: Settings,
    private val captures: CaptureDao,
) {
    private val nm = NotificationManagerCompat.from(context)

    fun quietNow(): Boolean = settings.quietHours.value.isQuiet(LocalTime.now())

    /** First nudge, from what the phone parsed. Returns true if one was posted. */
    suspend fun showLocal(row: CaptureRow): Boolean {
        val parsed = parsed(row) ?: return false
        val style = NudgePolicy.style(parsed, duplicate = row.duplicateOf != null, quiet = quietNow())
        if (style == NudgeStyle.NONE) return false
        post(row, parsed, proposalId = null, suggested = null, style = style)
        captures.markNudged(row.id)
        return true
    }

    /** The backend answered for this capture. */
    suspend fun onSynced(row: CaptureRow, r: EventResult) {
        if (row.answered) return
        val parsed = parsed(row)
        when {
            r.status == EventResult.NEW && row.duplicateOf == null && parsed != null && r.proposalId != null -> {
                val style = NudgePolicy.style(parsed, duplicate = false, quiet = quietNow())
                if (style == NudgeStyle.NONE) return
                // An update of a nudge already on screen stays silent (setOnlyAlertOnce).
                post(row, parsed, r.proposalId, r.suggested, if (row.nudgeShown) NudgeStyle.SILENT else style)
                captures.markNudged(row.id)
            }
            // Seen already (another phone, or the SMS for an app notification): never ask twice.
            row.nudgeShown -> nm.cancel(notificationId(row.id))
        }
    }

    fun cancel(rowId: Long) = nm.cancel(notificationId(rowId))

    private fun parsed(row: CaptureRow): ParsedTxn? =
        row.parsedJson?.let { runCatching { ApiJson.decodeFromString(ParsedTxn.serializer(), it) }.getOrNull() }

    private fun post(row: CaptureRow, p: ParsedTxn, proposalId: Long?, suggested: String?, style: NudgeStyle) {
        if (ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) return
        val id = notificationId(row.id)
        val who = p.counterparty ?: p.vpa ?: "someone"
        val title = "${Money.display(p.amountPaise)} to $who"
        val account = p.accountLast4?.let { " · ${p.accountKind?.name?.lowercase() ?: "a/c"} $it" } ?: ""
        val text = if (suggested != null) "Looks like ${shortCategory(suggested)}$account. Right?" else "What was this?$account"

        val b = NotificationCompat.Builder(context, if (style == NudgeStyle.HEADS_UP) Channels.NUDGE else Channels.NUDGE_QUIET)
            .setSmallIcon(R.drawable.ic_notify)
            .setContentTitle(title)
            .setContentText(text)
            .setCategory(NotificationCompat.CATEGORY_REMINDER)
            .setPriority(if (style == NudgeStyle.HEADS_UP) NotificationCompat.PRIORITY_HIGH else NotificationCompat.PRIORITY_LOW)
            .setOnlyAlertOnce(true)
            .setAutoCancel(true)
            .setContentIntent(ChangeActivity.pendingIntent(context, row.id, id))
        if (style == NudgeStyle.SILENT) b.setSilent(true)

        if (suggested != null) b.addAction(0, "Confirm", action(NudgeActionReceiver.CONFIRM, row, proposalId, id))
        b.addAction(0, if (suggested != null) "Change" else "Categorise", ChangeActivity.pendingIntent(context, row.id, id))
        b.addAction(0, "Not a payment", action(NudgeActionReceiver.REJECT, row, proposalId, id))
        nm.notify(id, b.build())
    }

    private fun action(kind: String, row: CaptureRow, proposalId: Long?, notifId: Int): PendingIntent {
        val i = Intent(context, NudgeActionReceiver::class.java).apply {
            action = kind
            putExtra(NudgeActionReceiver.EXTRA_ROW, row.id)
            putExtra(NudgeActionReceiver.EXTRA_NOTIFICATION, notifId)
            if (proposalId != null) putExtra(NudgeActionReceiver.EXTRA_PROPOSAL, proposalId)
        }
        return PendingIntent.getBroadcast(
            context, notifId * 4 + (if (kind == NudgeActionReceiver.CONFIRM) 1 else 2), i,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
    }

    companion object {
        fun notificationId(rowId: Long): Int = 1000 + (rowId % 1_000_000).toInt()

        /** "Expenses:Food:Groceries" -> "Food: Groceries". */
        fun shortCategory(c: String): String =
            c.substringAfter(':', c).replace(":", ": ")
    }
}
