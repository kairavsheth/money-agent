package money.agent.app.nudge

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import dagger.hilt.android.AndroidEntryPoint
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
import money.agent.app.data.AnswerDao
import money.agent.app.data.AnswerRow
import money.agent.app.data.CaptureDao
import money.agent.app.di.AppScope
import money.agent.app.sync.SyncEngine
import money.agent.app.sync.SyncScheduler
import money.agent.core.api.Answer
import javax.inject.Inject

/** Confirm and "Not a payment" taps. The answer is queued first, so it survives being offline. */
@AndroidEntryPoint
class NudgeActionReceiver : BroadcastReceiver() {
    @Inject lateinit var answers: AnswerQueue
    @Inject @AppScope lateinit var scope: CoroutineScope

    override fun onReceive(context: Context, intent: Intent) {
        val rowId = intent.getLongExtra(EXTRA_ROW, -1)
        if (rowId < 0) return
        val proposalId = intent.getLongExtra(EXTRA_PROPOSAL, -1).takeIf { it >= 0 }
        val action = when (intent.action) {
            CONFIRM -> Answer.CONFIRM
            REJECT -> Answer.REJECT
            else -> return
        }
        val pending = goAsync()
        scope.launch {
            try {
                answers.submit(context, rowId, proposalId, action, category = null, note = if (action == Answer.REJECT) "not a payment" else null)
            } finally {
                pending.finish()
            }
        }
    }

    companion object {
        const val CONFIRM = "money.agent.nudge.CONFIRM"
        const val REJECT = "money.agent.nudge.REJECT"
        const val EXTRA_ROW = "row"
        const val EXTRA_PROPOSAL = "proposal"
        const val EXTRA_NOTIFICATION = "notification"
    }
}

class AnswerQueue @Inject constructor(
    private val captures: CaptureDao,
    private val answers: AnswerDao,
    private val nudger: Nudger,
    private val engine: SyncEngine,
) {
    /** Queues the answer, clears the nudge, and tries to send it within a few seconds. */
    suspend fun submit(context: Context, rowId: Long, proposalId: Long?, action: String, category: String?, note: String?) {
        val row = captures.byId(rowId) ?: return
        if (row.answered) return
        answers.insert(
            AnswerRow(
                proposalId = proposalId ?: row.proposalId,
                captureClientId = row.clientId,
                action = action,
                category = category,
                note = note?.takeIf { it.isNotBlank() },
                createdAtMillis = System.currentTimeMillis(),
            ),
        )
        captures.markAnswered(row.id)
        nudger.cancel(row.id)
        if (withTimeoutOrNull(8_000) { engine.sync() } != SyncEngine.Outcome.DONE) SyncScheduler.syncSoon(context)
    }
}
