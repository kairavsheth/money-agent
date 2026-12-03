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
        val rowId = intent.getLongExtra(EXTRA_ROW, -1).takeIf { it >= 0 }
        val proposalId = intent.getLongExtra(EXTRA_PROPOSAL, -1).takeIf { it >= 0 }
        if (rowId == null && proposalId == null) return
        val input = when (intent.action) {
            CONFIRM -> AnswerInput(Answer.CONFIRM)
            REJECT -> AnswerInput(Answer.REJECT, note = "not a payment")
            WHO -> AnswerInput(Answer.WHO, spentByMemberId = intent.getLongExtra(EXTRA_MEMBER, -1).takeIf { it >= 0 } ?: return)
            else -> return
        }
        val pending = goAsync()
        scope.launch {
            try {
                answers.submit(context, rowId, proposalId, input)
            } finally {
                pending.finish()
            }
        }
    }

    companion object {
        const val CONFIRM = "money.agent.nudge.CONFIRM"
        const val REJECT = "money.agent.nudge.REJECT"
        const val WHO = "money.agent.nudge.WHO"
        const val EXTRA_MEMBER = "member"
        const val EXTRA_ROW = "row"
        const val EXTRA_PROPOSAL = "proposal"
        const val EXTRA_NOTIFICATION = "notification"
    }
}

/** One answer to POST /answers, before its proposal id is known. */
data class AnswerInput(
    val action: String,
    val category: String? = null,
    val note: String? = null,
    val spentFor: String? = null,
    val spentForMemberId: Long? = null,
    val spentByMemberId: Long? = null,
)

class AnswerQueue @Inject constructor(
    private val captures: CaptureDao,
    private val answers: AnswerDao,
    private val nudger: Nudger,
    private val engine: SyncEngine,
) {
    /**
     * Queues the answer, clears the nudge, and tries to send it within a few seconds. [rowId] is the
     * local capture; null for a proposal the server made on its own.
     */
    suspend fun submit(context: Context, rowId: Long?, proposalId: Long?, a: AnswerInput) {
        val row = rowId?.let { captures.byId(it) }
        val who = a.action == Answer.WHO
        if (row?.answered == true && !who) return
        val pid = proposalId ?: row?.proposalId
        if (row == null && pid == null) return
        if (pid != null && answers.countForProposal(pid, who) > 0) return
        answers.insert(
            AnswerRow(
                proposalId = pid,
                captureClientId = row?.clientId,
                action = a.action,
                category = a.category,
                note = a.note?.takeIf { it.isNotBlank() },
                createdAtMillis = System.currentTimeMillis(),
                spentFor = a.spentFor,
                spentForMemberId = a.spentForMemberId,
                spentByMemberId = a.spentByMemberId,
            ),
        )
        // "Who made this?" is not the last question: the spender is asked the details next, possibly
        // on this phone, so the capture stays open.
        if (row != null && !who) captures.markAnswered(row.id)
        row?.let { nudger.cancel(it.id) }
        pid?.let { nudger.cancelProposal(it) }
        if (withTimeoutOrNull(8_000) { engine.sync() } != SyncEngine.Outcome.DONE) SyncScheduler.syncSoon(context)
    }
}
