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
import money.agent.app.data.CaptureRow
import money.agent.app.data.Settings
import money.agent.app.di.AppScope
import money.agent.app.sync.SyncEngine
import money.agent.core.Direction
import money.agent.core.Money
import money.agent.core.ParsedTxn
import money.agent.core.api.Answer
import money.agent.core.api.ApiJson
import javax.inject.Inject

/** "Change": pick a category (or type a new one) and add a note. Opened from a nudge. */
@AndroidEntryPoint
class ChangeActivity : ComponentActivity() {
    @Inject lateinit var captures: CaptureDao
    @Inject lateinit var settings: Settings
    @Inject lateinit var engine: SyncEngine
    @Inject lateinit var answers: AnswerQueue
    @Inject @AppScope lateinit var appScope: CoroutineScope

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val rowId = intent.getLongExtra(EXTRA_ROW, -1)
        setContent {
            MaterialTheme {
                Surface {
                    var row by remember { mutableStateOf<CaptureRow?>(null) }
                    var categories by remember { mutableStateOf(settings.categories) }
                    LaunchedEffect(rowId) {
                        row = withContext(Dispatchers.IO) { captures.byId(rowId) }
                        // Refresh the list when online; the cached one is used meanwhile.
                        withContext(Dispatchers.IO) {
                            runCatching { engine.api()?.categories() }.getOrNull()?.let { settings.categories = it; categories = it }
                        }
                    }
                    val r = row
                    if (r == null) Text("Loading…", Modifier.padding(24.dp)) else ChangeForm(
                        row = r,
                        options = categories?.let { c -> if (directionOf(r) == Direction.CREDIT) c.income else c.expense }.orEmpty(),
                        onSave = { cat, note -> save(r, Answer.CHANGE, cat, note) },
                        onReject = { note -> save(r, Answer.REJECT, null, note) },
                        onCancel = { finish() },
                    )
                }
            }
        }
    }

    private fun save(row: CaptureRow, action: String, category: String?, note: String) {
        val app = applicationContext
        // The app scope, not the activity's: finish() below would cancel the activity's scope.
        appScope.launch {
            answers.submit(app, row.id, row.proposalId, action, category, note)
        }
        finish()
    }

    companion object {
        private const val EXTRA_ROW = "row"

        fun pendingIntent(context: Context, rowId: Long, notifId: Int): PendingIntent {
            val i = Intent(context, ChangeActivity::class.java)
                .putExtra(EXTRA_ROW, rowId)
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TASK)
            return PendingIntent.getActivity(context, notifId * 4 + 3, i, PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
        }

        fun directionOf(row: CaptureRow): Direction? = row.parsedJson?.let {
            runCatching { ApiJson.decodeFromString(ParsedTxn.serializer(), it).direction }.getOrNull()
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
    row: CaptureRow,
    options: List<String>,
    onSave: (String, String) -> Unit,
    onReject: (String) -> Unit,
    onCancel: () -> Unit,
) {
    val parsed = remember(row) { row.parsedJson?.let { runCatching { ApiJson.decodeFromString(ParsedTxn.serializer(), it) }.getOrNull() } }
    var query by remember { mutableStateOf("") }
    var note by remember { mutableStateOf("") }
    val direction = parsed?.direction
    val filtered = options.filter { query.isBlank() || it.contains(query.trim(), ignoreCase = true) }
    val typed = ChangeActivity.normalise(query, direction)
    Column(Modifier.padding(20.dp).fillMaxWidth()) {
        Text(
            parsed?.let { "${Money.display(it.amountPaise)} · ${it.counterparty ?: it.vpa ?: row.sender}" } ?: row.textRedacted,
            style = MaterialTheme.typography.titleMedium,
        )
        row.suggested?.let { Text("Suggested: ${Nudger.shortCategory(it)}", style = MaterialTheme.typography.bodySmall) }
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
