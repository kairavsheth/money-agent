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
import money.agent.core.Direction
import money.agent.core.Money
import money.agent.core.NudgePolicy
import money.agent.core.NudgeStyle
import money.agent.core.ParsedTxn
import money.agent.core.api.ApiJson
import money.agent.core.api.EventResult
import money.agent.core.api.NudgeKind
import money.agent.core.api.Proposal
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
 * Proposals the backend made on its own (an unparsed alert read later on the server) get their own
 * id space.
 */
@Singleton
class Nudger @Inject constructor(
    @ApplicationContext private val context: Context,
    private val settings: Settings,
    private val captures: CaptureDao,
) {
    private val nm = NotificationManagerCompat.from(context)

    fun quietNow(): Boolean = settings.quietHours.value.isQuiet(LocalTime.now())

    /** What a nudge says and where its buttons lead. */
    data class Content(
        val amountPaise: Long,
        val direction: Direction,
        val who: String,
        val accountText: String,
        val suggested: String?,
        val autoPosted: Boolean,
        val rowId: Long?,
        val proposalId: Long?,
        val nudgeKind: String? = null,
    )

    /** First nudge, from what the phone parsed. Returns true if one was posted. */
    suspend fun showLocal(row: CaptureRow): Boolean {
        val parsed = parsed(row) ?: return false
        val style = NudgePolicy.style(parsed, duplicate = row.duplicateOf != null, quiet = quietNow())
        if (style == NudgeStyle.NONE) return false
        post(notificationId(row.id), content(row, parsed, null, null, false), style)
        captures.markNudged(row.id)
        return true
    }

    /** The backend answered for this capture. */
    suspend fun onSynced(row: CaptureRow, r: EventResult) {
        if (row.answered) {
            // Answered from the local nudge before the backend knew it: don't ask again later.
            r.proposalId?.let { settings.markProposalNudged(it, r.nudgeKind) }
            return
        }
        val parsed = parsed(row)
        when {
            r.status == EventResult.NEW && row.duplicateOf == null && parsed != null && r.proposalId != null -> {
                val autoPosted = r.autoPosted || r.nudgeKind == NudgeKind.AUTO_POSTED
                val style = NudgePolicy.style(parsed, duplicate = false, quiet = quietNow(), autoPosted = autoPosted)
                if (style == NudgeStyle.NONE) return
                // An update of a nudge already on screen stays silent (setOnlyAlertOnce).
                val shown = if (row.nudgeShown) NudgeStyle.SILENT else style
                post(notificationId(row.id), content(row, parsed, r.proposalId, r.suggested, autoPosted).copy(nudgeKind = r.nudgeKind), shown)
                captures.markNudged(row.id)
                r.proposalId?.let { settings.markProposalNudged(it, r.nudgeKind) }
            }
            // Seen already (another phone, or the SMS for an app notification): never ask twice.
            row.nudgeShown -> nm.cancel(notificationId(row.id))
        }
    }

    /**
     * A pending proposal this phone has not nudged: the server read an unparsed alert later, or it
     * came from another source. Posted once, silently; it is also on the "To answer" tab.
     */
    fun showProposal(p: Proposal) {
        if (settings.wasProposalNudged(p.id, p.nudgeKind)) return
        val dir = if (p.direction == "credit") Direction.CREDIT else Direction.DEBIT
        post(
            proposalNotificationId(p.id),
            Content(
                p.amountPaise, dir, p.counterparty ?: "unknown", p.account?.let { " · $it" } ?: "", p.suggested,
                p.nudgeKind == NudgeKind.AUTO_POSTED, null, p.id, p.nudgeKind,
            ),
            NudgeStyle.SILENT,
        )
        settings.markProposalNudged(p.id, p.nudgeKind)
    }

    fun cancel(rowId: Long) = nm.cancel(notificationId(rowId))

    fun cancelProposal(proposalId: Long) = nm.cancel(proposalNotificationId(proposalId))

    private fun parsed(row: CaptureRow): ParsedTxn? =
        row.parsedJson?.let { runCatching { ApiJson.decodeFromString(ParsedTxn.serializer(), it) }.getOrNull() }

    private fun content(row: CaptureRow, p: ParsedTxn, proposalId: Long?, suggested: String?, autoPosted: Boolean) = Content(
        amountPaise = p.amountPaise,
        direction = p.direction,
        who = p.counterparty ?: p.vpa ?: "someone",
        accountText = p.accountLast4?.let { " · ${p.accountKind?.name?.lowercase() ?: "a/c"} $it" } ?: "",
        suggested = suggested,
        autoPosted = autoPosted,
        rowId = row.id,
        proposalId = proposalId,
    )

    private fun post(id: Int, c: Content, style: NudgeStyle) {
        if (ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) return
        val title = if (c.direction == Direction.CREDIT) "${Money.display(c.amountPaise)} from ${c.who}" else "${Money.display(c.amountPaise)} to ${c.who}"
        val text = when {
            c.nudgeKind == NudgeKind.WHO_MADE -> "Who made this payment?${c.accountText}"
            c.autoPosted && c.suggested != null -> "Filed as ${shortCategory(c.suggested)}${c.accountText}"
            c.suggested != null -> "Looks like ${shortCategory(c.suggested)}${c.accountText}. Right?"
            else -> "What was this?${c.accountText}"
        }
        val change = ChangeActivity.pendingIntent(context, c, id)
        val b = NotificationCompat.Builder(context, if (style == NudgeStyle.HEADS_UP) Channels.NUDGE else Channels.NUDGE_QUIET)
            .setSmallIcon(R.drawable.ic_notify)
            .setContentTitle(title)
            .setContentText(text)
            .setCategory(NotificationCompat.CATEGORY_REMINDER)
            .setPriority(if (style == NudgeStyle.HEADS_UP) NotificationCompat.PRIORITY_HIGH else NotificationCompat.PRIORITY_LOW)
            .setOnlyAlertOnce(true)
            .setAutoCancel(true)
            .setContentIntent(change)
        if (style == NudgeStyle.SILENT) b.setSilent(true)

        if (c.nudgeKind == NudgeKind.WHO_MADE) {
            // The account's manager is asked who paid: one button per member (3 fit; else 2 and "Someone else").
            val members = settings.members?.members.orEmpty()
            val shown = if (members.size <= 3) members else members.take(2)
            shown.forEachIndexed { i, m ->
                val label = if (m.id == settings.members?.me) "Me" else m.displayName
                b.addAction(0, label, action(NudgeActionReceiver.WHO, c, id, slot = 4 + i, memberId = m.id))
            }
            if (members.size > 3 || members.isEmpty()) b.addAction(0, if (members.isEmpty()) "Answer" else "Someone else", change)
        } else if (c.autoPosted) {
            // Already posted: the only question is whether it was right.
            b.addAction(0, "Change", change)
        } else {
            if (c.suggested != null) b.addAction(0, "Confirm", action(NudgeActionReceiver.CONFIRM, c, id))
            b.addAction(0, if (c.suggested != null) "Change" else "Categorise", change)
            b.addAction(0, "Not a payment", action(NudgeActionReceiver.REJECT, c, id))
        }
        nm.notify(id, b.build())
    }

    private fun action(kind: String, c: Content, notifId: Int, slot: Int? = null, memberId: Long? = null): PendingIntent {
        val i = Intent(context, NudgeActionReceiver::class.java).apply {
            action = kind
            memberId?.let { putExtra(NudgeActionReceiver.EXTRA_MEMBER, it) }
            c.rowId?.let { putExtra(NudgeActionReceiver.EXTRA_ROW, it) }
            c.proposalId?.let { putExtra(NudgeActionReceiver.EXTRA_PROPOSAL, it) }
            putExtra(NudgeActionReceiver.EXTRA_NOTIFICATION, notifId)
        }
        return PendingIntent.getBroadcast(
            context, notifId * 8 + (slot ?: if (kind == NudgeActionReceiver.CONFIRM) 1 else 2), i,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
    }

    companion object {
        fun notificationId(rowId: Long): Int = 1000 + (rowId % 1_000_000).toInt()

        fun proposalNotificationId(proposalId: Long): Int = 2_000_000 + (proposalId % 1_000_000).toInt()

        /** "Expenses:Food:Groceries" -> "Food: Groceries". */
        fun shortCategory(c: String): String =
            c.substringAfter(':', c).replace(":", ": ")
    }
}
