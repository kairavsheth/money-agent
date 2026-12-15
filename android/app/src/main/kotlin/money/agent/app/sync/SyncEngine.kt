package money.agent.app.sync

import android.util.Log
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import money.agent.app.data.AnswerDao
import money.agent.app.data.AnswerRow
import money.agent.app.data.CaptureDao
import money.agent.app.data.CaptureRow
import money.agent.app.data.Settings
import money.agent.app.nudge.Nudger
import money.agent.app.security.DeviceKey
import money.agent.core.CaptureEvent
import money.agent.core.CapturePolicy
import money.agent.core.Source
import money.agent.core.api.Answer
import money.agent.core.api.ApiClient
import money.agent.core.api.ApiException
import money.agent.core.api.ApiJson
import money.agent.core.api.EventResult
import money.agent.core.api.NudgeKind
import money.agent.core.ParsedTxn
import money.agent.core.templates.ServedTemplateSet
import java.io.IOException
import javax.inject.Inject
import javax.inject.Singleton

/**
 * Moves the local queue to the backend: captured events to POST /events, then answers to
 * POST /answers. One run at a time per process; both the capture path (for the 5-second nudge) and
 * SyncWorker (for everything that missed it) call [sync].
 */
@Singleton
class SyncEngine @Inject constructor(
    @dagger.hilt.android.qualifiers.ApplicationContext private val context: android.content.Context,
    private val settings: Settings,
    private val captures: CaptureDao,
    private val answers: AnswerDao,
    private val cardEvents: money.agent.app.data.CardEventDao,
    private val nudger: Nudger,
    private val policy: CapturePolicy,
    private val locations: money.agent.app.location.LocationTracker,
) {
    enum class Outcome { DONE, RETRY, AUTH_FAILED, NOT_REGISTERED }

    private val mutex = Mutex()
    private var telemetryAt = 0L

    fun api(): ApiClient? {
        val reg = settings.registration.value ?: return null
        return ApiClient(reg.serverUrl).apply { credentials = ApiClient.Credentials(reg.deviceId, DeviceKey.signer) }
    }

    suspend fun sync(): Outcome = mutex.withLock {
        val api = api() ?: return Outcome.NOT_REGISTERED
        val outcome = try {
            refreshMembersIfStale(api)
            sendEvents(api)
            sendAnswers(api)
            // Card events are only for learning: a failure waits for the next sync and never fails this one.
            runCatching { sendCardEvents(api) }.onFailure { Log.w(TAG, "card events", it) }
            nudgeServerProposals(api)
            // Location is extra: a failed upload is retried next time and never fails the sync.
            runCatching { locations.upload(api) }.onFailure { Log.w(TAG, "location upload", it) }
            // Telemetry config (PostHog key) at most every 6 hours; never fails the sync.
            if (System.currentTimeMillis() - telemetryAt > 6 * 3600_000L) {
                telemetryAt = System.currentTimeMillis()
                money.agent.app.telemetry.Telemetry.refresh(context, api)
            }
            settings.lastSyncError = null
            Outcome.DONE
        } catch (e: ApiException) {
            settings.lastSyncError = e.message
            if (e.unauthorized) { settings.authFailed = true; Outcome.AUTH_FAILED } else Outcome.RETRY
        } catch (e: IOException) {
            settings.lastSyncError = e.message ?: e.javaClass.simpleName
            Outcome.RETRY
        }
        if (outcome == Outcome.DONE) settings.lastSyncMillis = System.currentTimeMillis()
        outcome
    }

    private suspend fun sendEvents(api: ApiClient) {
        while (true) {
            val batch = captures.pending(ApiClient.MAX_BATCH)
            if (batch.isEmpty()) return
            postBatch(api, batch)
        }
    }

    /**
     * Sends a batch. A 400 refuses the whole batch without saying which event was bad, so the batch
     * is split in halves until the bad event is alone; it is then marked refused (kept, shown on the
     * home screen, never retried) so it can't block the queue.
     */
    private suspend fun postBatch(api: ApiClient, batch: List<CaptureRow>) {
        val results = try {
            api.postEvents(batch.map { row -> toEvent(row).copy(location = locationFor(row)) })
        } catch (e: ApiException) {
            if (e.retryable || e.unauthorized || e.status !in 400..499) {
                captures.markAttempt(batch.map { it.id }, e.message ?: "HTTP ${e.status}")
                throw e
            }
            if (batch.size == 1) {
                captures.markRefused(batch[0].id, e.message ?: "HTTP ${e.status}")
                return
            }
            val mid = batch.size / 2
            postBatch(api, batch.subList(0, mid))
            postBatch(api, batch.subList(mid, batch.size))
            return
        }
        val byClient = results.results.associateBy { it.clientId }
        for (row in batch) {
            val r = byClient[row.clientId] ?: continue // not answered: stays pending, retried next run
            captures.markSent(row.clientId, r.status, r.proposalId, r.nudgeId, r.suggested, r.message, r.nudgeKind)
            val synced = captures.byId(row.id) ?: continue
            // Read back from the inbox: it waits on the pending list, never a notification.
            if (!synced.backfill) nudger.onSynced(synced, r)
        }
    }

    /** Card events, oldest first. One the server refuses as it stands is dropped, so it can't block the queue. */
    private suspend fun sendCardEvents(api: ApiClient) {
        repeat(20) {
            val batch = cardEvents.pending(200)
            if (batch.isEmpty()) return
            try {
                api.cardEvents(batch.map { r ->
                    money.agent.core.api.CardEvent(
                        clientId = r.clientId, cardId = r.cardId, cardKind = r.cardKind, event = r.event, detail = r.detail,
                        until = r.untilMillis?.let { java.time.Instant.ofEpochMilli(it).toString() }, msToAct = r.msToAct,
                        at = java.time.Instant.ofEpochMilli(r.atMillis).toString(),
                    )
                })
            } catch (e: ApiException) {
                if (e.retryable || e.unauthorized || e.status !in 400..499) throw e
            }
            cardEvents.delete(batch.map { it.id })
        }
    }

    /** Where the phone was when the alert arrived; a backfilled (old) alert gets none. */
    private suspend fun locationFor(row: CaptureRow): money.agent.core.LocationFix? {
        if (row.backfill) return null
        return runCatching { locations.fixFor(java.time.Instant.ofEpochMilli(row.receivedAtMillis)) }.getOrNull()
    }

    private suspend fun sendAnswers(api: ApiClient) {
        for (a in answers.pending()) {
            val proposalId = a.proposalId ?: a.captureClientId?.let { resolveProposal(it) }?.also { answers.setProposal(a.id, it) }
            if (proposalId == null) {
                // Still waiting for the event to reach the backend, or it never became a proposal.
                val cap = a.captureClientId?.let { captures.byClientId(it) }
                if (cap != null && cap.state != CaptureRow.STATE_PENDING) {
                    answers.setState(a.id, AnswerRow.STATE_DROPPED, "no proposal (${cap.resultStatus ?: cap.state})")
                }
                continue
            }
            try {
                api.answer(Answer(proposalId, a.action, a.category, a.note, a.spentFor, a.spentForMemberId, a.spentByMemberId))
                answers.setState(a.id, AnswerRow.STATE_SENT, null)
            } catch (e: ApiException) {
                when {
                    e.conflict -> answers.setState(a.id, AnswerRow.STATE_DROPPED, "already answered")
                    e.retryable || e.unauthorized -> throw e
                    // Refused as it stands (e.g. the account isn't in the registry yet). Kept and
                    // retried on each sync, so it lands once the cause is fixed; shown on the home screen.
                    else -> answers.setState(a.id, AnswerRow.STATE_PENDING, e.message)
                }
            }
        }
    }

    /**
     * Without FCM the phone pulls: any pending proposal it hasn't nudged and isn't already answering
     * (an unparsed alert the server read later, a statement line) gets one silent notification.
     */
    private suspend fun nudgeServerProposals(api: ApiClient) {
        var posted = 0
        for (p in api.pendingProposals().proposals) {
            val kind = p.nudgeKind
            if (settings.wasProposalNudged(p.id, kind)) continue
            // An old payment (read back by a backfill, on this phone or another) waits on the list.
            if (isOld(p.occurredAt)) continue
            // A backlog (first install, a long time offline) stays on the To answer tab instead.
            if (posted >= MAX_PROPOSAL_NUDGES) { settings.markProposalNudged(p.id, kind); continue }
            if (answers.countForProposal(p.id, who = kind == NudgeKind.WHO_MADE) > 0) {
                settings.markProposalNudged(p.id, kind)
                continue
            }
            nudger.showProposal(p)
            posted++
        }
    }

    private fun isOld(occurredAt: String?): Boolean {
        val at = occurredAt?.let { runCatching { java.time.OffsetDateTime.parse(it).toInstant() }.getOrNull() } ?: return false
        return at.isBefore(java.time.Instant.now().minus(java.time.Duration.ofDays(OLD_DAYS)))
    }

    /** "Who made this?" buttons name the household's members; kept for a day. */
    private fun refreshMembersIfStale(api: ApiClient) {
        if (System.currentTimeMillis() - settings.membersFetchedMillis < 24 * 3600_000L && settings.members != null) return
        runCatching { api.members() }.getOrNull()?.let { settings.members = it }
    }

    /** Daily: the backend's learned templates (GET /templates). */
    suspend fun refreshTemplates(): Outcome = mutex.withLock {
        val api = api() ?: return Outcome.NOT_REGISTERED
        try {
            val t = api.templates()
            settings.servedTemplates = t
            policy.served = ServedTemplateSet(t.templates)
            Outcome.DONE
        } catch (e: ApiException) {
            if (e.unauthorized) Outcome.AUTH_FAILED else Outcome.RETRY
        } catch (e: IOException) {
            Outcome.RETRY
        }
    }

    /** The proposal a capture became; for a duplicate, the original payment's proposal. */
    private suspend fun resolveProposal(clientId: String): Long? {
        val c = captures.byClientId(clientId) ?: return null
        return when (c.resultStatus) {
            EventResult.NEW, EventResult.DUPLICATE -> c.proposalId
            null -> c.duplicateOf?.let { resolveProposal(it) } // an earlier capture may have synced
            else -> null
        }
    }

    companion object {
        private const val TAG = "SyncEngine"
        private const val MAX_PROPOSAL_NUDGES = 5
        /** Proposals for payments older than this are never pushed as notifications. */
        private const val OLD_DAYS = 3L

        fun toEvent(row: CaptureRow) = CaptureEvent(
            clientId = row.clientId,
            source = if (row.source == "sms") Source.SMS else Source.NOTIFICATION,
            sender = row.sender,
            textRedacted = row.textRedacted,
            receivedAt = row.receivedAt,
            placeId = null,
            contextId = row.contextId,
            parsed = row.parsedJson?.let {
                runCatching { ApiJson.decodeFromString(ParsedTxn.serializer(), it) }
                    .onFailure { e -> Log.w(TAG, "bad parsed json for ${row.clientId}", e) }
                    .getOrNull()
            },
        )
    }
}
