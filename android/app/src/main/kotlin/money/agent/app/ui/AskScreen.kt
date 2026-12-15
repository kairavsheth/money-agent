package money.agent.app.ui

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material3.AssistChip
import androidx.compose.material3.AssistChipDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.SuggestionChip
import androidx.compose.material3.SuggestionChipDefaults
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import money.agent.core.api.TimelineRow

/** Questions to start from when nothing has been asked yet. */
private val STARTERS = listOf(
    "How much did we spend on food this month?",
    "What were my biggest payments this week?",
    "Who owes me money right now?",
    "How does this month compare with last month?",
)

/**
 * Ask: a conversation with the agent over the household's records. Each answer shows the
 * payments it rests on (tap one to open it), questions that might come next, and "Think harder"
 * to ask again with the stronger model.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun AskScreen(vm: MainViewModel, seed: String?, openTxn: (Long?, Long?) -> Unit, onClose: () -> Unit) {
    androidx.compose.runtime.LaunchedEffect(Unit) { money.agent.app.telemetry.Telemetry.screen("ask") }
    val ui by vm.ask.collectAsStateWithLifecycle()
    val list = rememberLazyListState()
    BackHandler(onBack = onClose)
    // A question brought from elsewhere (search, the weekly review) starts its own conversation.
    LaunchedEffect(seed) { seed?.let { vm.newConversation(); vm.ask(it) } }
    // Keep the newest turn in view as it arrives and as it's answered.
    LaunchedEffect(ui.turns.size, ui.turns.lastOrNull()?.loading) {
        if (ui.turns.isNotEmpty()) list.animateScrollToItem(ui.turns.size - 1)
    }
    Column(Modifier.fillMaxSize().background(HomeColors.Ground).imePadding()) {
        Row(Modifier.fillMaxWidth().padding(horizontal = 4.dp, vertical = 8.dp), verticalAlignment = Alignment.CenterVertically) {
            IconButton(onClick = onClose) { Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = "Back") }
            Text("Ask", style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
            Spacer(Modifier.weight(1f))
            if (ui.turns.isNotEmpty()) TextButton(onClick = { vm.newConversation() }, enabled = !ui.busy) { Text("New question") }
        }
        Box(Modifier.weight(1f).fillMaxWidth()) {
            if (ui.turns.isEmpty()) {
                Column(Modifier.fillMaxWidth().padding(horizontal = 24.dp, vertical = 24.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
                    Icon(HomeIcons.Sparkle, contentDescription = null, tint = HomeColors.Accent, modifier = Modifier.size(32.dp))
                    Text("Ask about your money", style = MaterialTheme.typography.headlineSmall, fontWeight = FontWeight.Bold)
                    Text("Answers come from your own records, with the payments behind them.", style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted)
                    Spacer(Modifier.size(6.dp))
                    FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                        STARTERS.forEach { q -> Prompt(q) { vm.ask(q) } }
                    }
                }
            } else {
                LazyColumn(
                    Modifier.fillMaxSize(),
                    state = list,
                    contentPadding = PaddingValues(start = 16.dp, end = 16.dp, top = 4.dp, bottom = 16.dp),
                    verticalArrangement = Arrangement.spacedBy(14.dp),
                ) {
                    itemsIndexed(ui.turns) { i, t ->
                        TurnView(vm, t, last = i == ui.turns.lastIndex, openTxn = openTxn)
                    }
                }
            }
        }
        Surface(color = HomeColors.Ground) {
            Box(Modifier.padding(start = 16.dp, end = 16.dp, top = 6.dp, bottom = 12.dp)) {
                ReplyBox(
                    hint = if (ui.turns.isEmpty()) "Ask anything about your money" else "Ask a follow-up",
                    enabled = !ui.busy,
                    onSend = { vm.ask(it) },
                )
            }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun TurnView(vm: MainViewModel, t: MainViewModel.AskTurn, last: Boolean, openTxn: (Long?, Long?) -> Unit) {
    Column(Modifier.fillMaxWidth(), verticalArrangement = Arrangement.spacedBy(8.dp)) {
        // The member's question, on the right like a chat.
        Row(Modifier.fillMaxWidth()) {
            Spacer(Modifier.weight(1f))
            Surface(color = HomeColors.AccentSoft, shape = RoundedCornerShape(18.dp, 18.dp, 4.dp, 18.dp), modifier = Modifier.widthIn(max = 300.dp)) {
                Text(t.question, style = MaterialTheme.typography.bodyLarge, modifier = Modifier.padding(horizontal = 14.dp, vertical = 10.dp))
            }
        }
        Surface(color = Color.White, shape = RoundedCornerShape(20.dp), modifier = Modifier.fillMaxWidth()) {
            Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
                val a = t.answer
                when {
                    t.loading -> Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                        CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp, color = HomeColors.Accent)
                        Text(if (t.deep) "Thinking harder, checking more closely…" else "Looking through your records…",
                            style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted)
                    }
                    t.error != null -> {
                        Text(t.error, style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.error)
                        if (last) TextButton(onClick = { vm.retryAsk() }, contentPadding = PaddingValues(0.dp)) { Text("Try again") }
                    }
                    a != null -> {
                        if (t.deep) Text("THOUGHT HARDER", style = MaterialTheme.typography.labelSmall, color = HomeColors.Accent, fontWeight = FontWeight.SemiBold)
                        Text(a.answer, style = MaterialTheme.typography.bodyLarge)
                        if (a.blocks.isNotEmpty()) BlockList(a.blocks, onUpdate = vm::updateNow)
                        if (a.entries.isNotEmpty()) Cited(a.entries, vm, openTxn)
                    }
                }
            }
        }
        val a = t.answer
        if (last && a != null && !t.loading) {
            FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
                if (!t.deep) {
                    AssistChip(
                        onClick = { vm.thinkHarder() },
                        label = { Text("Think harder") },
                        leadingIcon = { Icon(HomeIcons.Sparkle, contentDescription = null, modifier = Modifier.size(16.dp), tint = HomeColors.Accent) },
                        colors = AssistChipDefaults.assistChipColors(containerColor = Color.White),
                        border = null,
                    )
                }
                a.followUps.forEach { f -> Prompt(f) { vm.ask(f) } }
            }
        }
    }
}

/** The payments an answer rests on; the first few, then the rest on a tap. */
@Composable
internal fun Cited(rows: List<TimelineRow>, vm: MainViewModel, openTxn: (Long?, Long?) -> Unit) {
    var all by remember(rows) { mutableStateOf(false) }
    val shown = if (all) rows else rows.take(CITED_SHOWN)
    Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
        Text(if (rows.size == 1) "Based on 1 payment" else "Based on ${rows.size} payments",
            style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted)
        shown.forEach { r ->
            Surface(color = HomeColors.Ground, shape = RoundedCornerShape(14.dp)) {
                TxnRow(r, onSources = { openTxn(r.entryId, null) }, compact = true) { openTxn(r.entryId, r.proposalId) }
            }
        }
        if (!all && rows.size > CITED_SHOWN) {
            TextButton(onClick = { all = true }, contentPadding = PaddingValues(0.dp)) { Text("Show all ${rows.size}") }
        }
    }
}

private const val CITED_SHOWN = 4

@Composable
private fun Prompt(text: String, onClick: () -> Unit) {
    SuggestionChip(
        onClick = onClick,
        label = { Text(text) },
        shape = RoundedCornerShape(16.dp),
        colors = SuggestionChipDefaults.suggestionChipColors(containerColor = Color.White),
        border = SuggestionChipDefaults.suggestionChipBorder(enabled = true, borderColor = HomeColors.Line),
    )
}
