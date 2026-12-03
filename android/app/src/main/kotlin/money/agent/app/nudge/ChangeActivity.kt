package money.agent.app.nudge

import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp
import dagger.hilt.android.AndroidEntryPoint
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import money.agent.app.data.CaptureDao
import money.agent.app.data.Settings
import money.agent.app.di.AppScope
import money.agent.app.sync.SyncEngine
import money.agent.core.Direction
import money.agent.core.Money
import money.agent.core.ParsedTxn
import money.agent.core.api.Answer
import money.agent.core.api.ApiJson
import javax.inject.Inject

/** "Change": pick a category (or type a new one) and add a note. Opened from a nudge or a list. */
@AndroidEntryPoint
class ChangeActivity : ComponentActivity() {
    @Inject lateinit var captures: CaptureDao
    @Inject lateinit var settings: Settings
    @Inject lateinit var engine: SyncEngine
    @Inject lateinit var answers: AnswerQueue
    @Inject @AppScope lateinit var appScope: CoroutineScope

    /** What the form shows, from the intent or, for a capture, from its row. */
    data class Subject(
        val rowId: Long?,
        val proposalId: Long?,
        val title: String,
        val direction: Direction?,
        val suggested: String?,
    )

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val rowId = intent.getLongExtra(EXTRA_ROW, -1).takeIf { it >= 0 }
        val proposalId = intent.getLongExtra(EXTRA_PROPOSAL, -1).takeIf { it >= 0 }
        if (rowId == null && proposalId == null) { finish(); return }
        setContent {
            MaterialTheme {
                Surface {
                    var subject by remember { mutableStateOf<Subject?>(null) }
                    var categories by remember { mutableStateOf(settings.categories) }
                    LaunchedEffect(rowId, proposalId) {
                        subject = withContext(Dispatchers.IO) { load(rowId, proposalId) }
                        // Refresh the list when online; the cached one is used meanwhile.
                        withContext(Dispatchers.IO) {
                            runCatching { engine.api()?.categories() }.getOrNull()?.let { settings.categories = it; categories = it }
                        }
                    }
                    val sub = subject
                    if (sub == null) Text("Loading…", Modifier.padding(24.dp)) else ChangeForm(
                        subject = sub,
                        options = categories?.let { c -> if (sub.direction == Direction.CREDIT) c.income else c.expense }.orEmpty(),
                        onSave = { cat, note -> save(sub, Answer.CHANGE, cat, note) },
                        onReject = { note -> save(sub, Answer.REJECT, null, note) },
                        onCancel = { finish() },
                    )
                }
            }
        }
    }

    private suspend fun load(rowId: Long?, proposalId: Long?): Subject {
        val row = rowId?.let { captures.byId(it) }
        if (row != null) {
            val p = row.parsedJson?.let { runCatching { ApiJson.decodeFromString(ParsedTxn.serializer(), it) }.getOrNull() }
            return Subject(
                rowId = row.id,
                proposalId = proposalId ?: row.proposalId,
                title = p?.let { "${Money.display(it.amountPaise)} · ${it.counterparty ?: it.vpa ?: row.sender}" } ?: row.textRedacted,
                direction = p?.direction,
                suggested = row.suggested,
            )
        }
        return Subject(
            rowId = null,
            proposalId = proposalId,
            title = intent.getStringExtra(EXTRA_TITLE) ?: "Transaction",
            direction = if (intent.getStringExtra(EXTRA_DIRECTION) == "credit") Direction.CREDIT else Direction.DEBIT,
            suggested = intent.getStringExtra(EXTRA_SUGGESTED),
        )
    }

    private fun save(s: Subject, action: String, category: String?, note: String) {
        val app = applicationContext
        // The app scope, not the activity's: finish() below would cancel the activity's scope.
        appScope.launch {
            answers.submit(app, s.rowId, s.proposalId, action, category, note)
        }
        finish()
    }

    companion object {
        const val EXTRA_ROW = "row"
        const val EXTRA_PROPOSAL = "proposal"
        private const val EXTRA_TITLE = "title"
        private const val EXTRA_DIRECTION = "direction"
        private const val EXTRA_SUGGESTED = "suggested"

        fun intent(context: Context, rowId: Long?, proposalId: Long?, title: String? = null, direction: Direction? = null, suggested: String? = null): Intent =
            Intent(context, ChangeActivity::class.java).apply {
                rowId?.let { putExtra(EXTRA_ROW, it) }
                proposalId?.let { putExtra(EXTRA_PROPOSAL, it) }
                title?.let { putExtra(EXTRA_TITLE, it) }
                direction?.let { putExtra(EXTRA_DIRECTION, if (it == Direction.CREDIT) "credit" else "debit") }
                suggested?.let { putExtra(EXTRA_SUGGESTED, it) }
            }

        fun pendingIntent(context: Context, c: Nudger.Content, notifId: Int): PendingIntent {
            val i = intent(context, c.rowId, c.proposalId, "${Money.display(c.amountPaise)} · ${c.who}", c.direction, c.suggested)
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TASK)
            return PendingIntent.getActivity(context, notifId * 4 + 3, i, PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
        }

        /** A category the backend accepts: a Beancount name under Expenses: (debits) or Income: (credits). */
        fun normalise(input: String, direction: Direction?): String? {
            val root = if (direction == Direction.CREDIT) "Income" else "Expenses"
            val parts = input.trim().split(':').map { p ->
                p.trim().split(Regex("""\s+""")).filter { it.isNotEmpty() }
                    .joinToString("") { w -> w.replaceFirstChar { it.uppercaseChar() } }
                    .filter { it.isLetterOrDigit() || it == '-' }
            }.filter { it.isNotEmpty() }
            if (parts.isEmpty()) return null
            val withRoot = if (parts[0] == root) parts else listOf(root) + parts
            if (withRoot.size < 2 || !withRoot.drop(1).all { it[0].isUpperCase() || it[0].isDigit() }) return null
            return withRoot.joinToString(":")
        }
    }
}

@Composable
private fun ChangeForm(
    subject: ChangeActivity.Subject,
    options: List<String>,
    onSave: (String, String) -> Unit,
    onReject: (String) -> Unit,
    onCancel: () -> Unit,
) {
    var query by remember { mutableStateOf("") }
    var note by remember { mutableStateOf("") }
    val direction = subject.direction
    val filtered = options.filter { query.isBlank() || it.contains(query.trim(), ignoreCase = true) }
    val typed = ChangeActivity.normalise(query, direction)
    Column(Modifier.padding(20.dp).fillMaxWidth()) {
        Text(subject.title, style = MaterialTheme.typography.titleMedium)
        subject.suggested?.let { Text("Suggested: ${Nudger.shortCategory(it)}", style = MaterialTheme.typography.bodySmall) }
        Spacer(Modifier.padding(6.dp))
        OutlinedTextField(query, { query = it }, label = { Text("Category") }, singleLine = true, modifier = Modifier.fillMaxWidth())
        LazyColumn(Modifier.heightIn(max = 260.dp)) {
            if (typed != null && typed !in options) item {
                Text("New: $typed", Modifier.fillMaxWidth().clickable { onSave(typed, note) }.padding(vertical = 10.dp))
            }
            items(filtered) { c ->
                Text(Nudger.shortCategory(c), Modifier.fillMaxWidth().clickable { onSave(c, note) }.padding(vertical = 10.dp))
            }
        }
        OutlinedTextField(note, { note = it }, label = { Text("Note (optional)") }, modifier = Modifier.fillMaxWidth())
        Row(Modifier.fillMaxWidth().padding(top = 8.dp)) {
            TextButton(onClick = { onReject(note) }) { Text("Not a payment") }
            Spacer(Modifier.weight(1f))
            TextButton(onClick = onCancel) { Text("Cancel") }
            Spacer(Modifier.width(4.dp))
        }
    }
}
