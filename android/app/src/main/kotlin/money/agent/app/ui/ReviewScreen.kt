package money.agent.app.ui

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.compose.foundation.clickable
import androidx.compose.ui.draw.clip
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.runtime.saveable.rememberSaveable
import money.agent.core.api.DueDetail
import money.agent.core.api.DueItem
import money.agent.core.api.WeekCategory
import money.agent.core.api.WeekReview
import java.time.LocalDate
import java.time.format.DateTimeFormatter
import java.time.temporal.ChronoUnit
import kotlin.math.abs
import kotlin.math.roundToInt

private val Up = Color(0xFFB4441F)
private val Down = Color(0xFF1B6B3A)

/**
 * The weekly two-minute review: what changed against the week before, what falls due in the
 * next two weeks, and what needs a decision (the home cards), with a way to ask about any of it.
 */
@Composable
fun ReviewScreen(
    vm: MainViewModel,
    openTxn: (Long?, Long?) -> Unit,
    onAsk: (String) -> Unit,
    onDecisions: () -> Unit,
    onClose: () -> Unit,
    openBills: () -> Unit = {},
) {
    androidx.compose.runtime.LaunchedEffect(Unit) { money.agent.app.telemetry.Telemetry.screen("review") }
    val ui by vm.review.collectAsStateWithLifecycle()
    val home by vm.home.collectAsStateWithLifecycle()
    BackHandler(onBack = onClose)
    LaunchedEffect(Unit) { vm.refreshReview() }
    val w = ui.review
    var opened by rememberSaveable { mutableStateOf<String?>(null) }
    opened?.let { ref ->
        DueSheet(vm, ref, openTxn = { e, p -> opened = null; openTxn(e, p) }, onAsk = { q -> opened = null; onAsk(q) },
            openBills = { opened = null; openBills() }) { opened = null }
    }
    Column(Modifier.fillMaxSize().background(HomeColors.Ground)) {
        Row(Modifier.fillMaxWidth().padding(horizontal = 4.dp, vertical = 8.dp), verticalAlignment = Alignment.CenterVertically) {
            IconButton(onClick = onClose) { Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = "Back") }
            Column(Modifier.weight(1f)) {
                Text("Your week", style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
                w?.let { Text(range(it.from, it.to), style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted) }
            }
            if (ui.loading) CircularProgressIndicator(Modifier.padding(end = 16.dp).size(18.dp), strokeWidth = 2.dp)
        }
        LazyColumn(
            Modifier.fillMaxSize(),
            contentPadding = PaddingValues(start = 20.dp, end = 20.dp, bottom = 32.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            ui.error?.let { e ->
                item {
                    Column {
                        Text(e, color = MaterialTheme.colorScheme.error)
                        TextButton(onClick = { vm.refreshReview() }, contentPadding = PaddingValues(0.dp)) { Text("Try again") }
                    }
                }
            }
            if (w == null) return@LazyColumn
            item { Hero(w) }
            item { SpendingSection(vm, openTxn) }
            w.summary?.let { s ->
                item {
                    Block {
                        Text("FROM YOUR AGENT", style = MaterialTheme.typography.labelSmall, color = HomeColors.Accent, fontWeight = FontWeight.SemiBold)
                        Text(s.title, style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
                        Text(s.body, style = MaterialTheme.typography.bodyLarge)
                        if (s.entries.isNotEmpty()) Cited(s.entries, vm, openTxn)
                    }
                }
            }

            val cards = home.cards
            item { Heading("Needs a decision", if (cards.isEmpty()) null else "${cards.size}") }
            item {
                Block {
                    if (cards.isEmpty()) {
                        Text("Nothing waiting on you. You're all caught up.", color = HomeColors.Muted)
                    } else {
                        cards.take(3).forEach { c ->
                            Row(verticalAlignment = Alignment.CenterVertically) {
                                Box(Modifier.size(6.dp).background(HomeColors.Accent, RoundedCornerShape(3.dp)))
                                Spacer(Modifier.width(10.dp))
                                Text(c.title, style = MaterialTheme.typography.bodyLarge, maxLines = 1, overflow = TextOverflow.Ellipsis)
                            }
                        }
                        if (cards.size > 3) Text("and ${cards.size - 3} more", style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted)
                        Button(
                            onClick = onDecisions,
                            colors = ButtonDefaults.buttonColors(containerColor = HomeColors.Accent),
                            modifier = Modifier.padding(top = 4.dp),
                        ) { Text("Go through them") }
                    }
                }
            }

            item { Heading("Coming up", "next 2 weeks") }
            item {
                Block {
                    if (w.due.isEmpty()) Text("Nothing due in the next two weeks.", color = HomeColors.Muted)
                    w.due.forEach { d -> DueRow(d) { if (d.ref.isNotBlank()) opened = d.ref } }
                }
            }

            if (w.categories.isNotEmpty()) {
                item { Heading("Where it went", "vs last week") }
                item {
                    Block {
                        val top = w.categories.maxOf { maxOf(it.paise, it.prevPaise) }.coerceAtLeast(1)
                        w.categories.forEach { CategoryRow(it, top) }
                    }
                }
            }
            if (w.biggest.isNotEmpty()) {
                item { Heading("Biggest payments", null) }
                items(w.biggest, key = { "b" + it.key }) { r ->
                    TxnRow(r, onSources = { openTxn(r.entryId, null) }) { openTxn(r.entryId, r.proposalId) }
                }
            }
            item {
                OutlinedButton(
                    onClick = { onAsk("What changed in my money this week, and is there anything I should look at?") },
                    modifier = Modifier.fillMaxWidth().padding(top = 8.dp),
                ) {
                    Icon(HomeIcons.Sparkle, contentDescription = null, modifier = Modifier.size(18.dp), tint = HomeColors.Accent)
                    Spacer(Modifier.width(8.dp))
                    Text("Ask about my week")
                }
            }
        }
    }
}

/** The week's line on the home screen: spent, against last week, and what's due soon. */
@Composable
fun WeekStrip(w: WeekReview, onOpen: () -> Unit) {
    Surface(onClick = onOpen, shape = RoundedCornerShape(16.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Row(Modifier.padding(horizontal = 14.dp, vertical = 12.dp), verticalAlignment = Alignment.CenterVertically) {
            Icon(HomeIcons.Week, contentDescription = null, tint = HomeColors.Accent, modifier = Modifier.size(20.dp))
            Spacer(Modifier.width(12.dp))
            Column(Modifier.weight(1f)) {
                Text("Your week", style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted)
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(rupees(w.spentPaise) + " spent", style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
                    change(w.spentPaise, w.prevSpentPaise)?.let { (t, c) -> Text("  $t", style = MaterialTheme.typography.labelMedium, color = c) }
                }
            }
            val due = w.due.size
            val overdue = w.due.count { it.overdue }
            if (due > 0) {
                Surface(color = if (overdue > 0) Up.copy(alpha = 0.12f) else HomeColors.AccentSoft, shape = RoundedCornerShape(12.dp)) {
                    Text(
                        if (overdue > 0) "$overdue overdue" else "$due due soon",
                        style = MaterialTheme.typography.labelMedium,
                        color = if (overdue > 0) Up else HomeColors.Accent,
                        modifier = Modifier.padding(horizontal = 10.dp, vertical = 4.dp),
                    )
                }
            }
        }
    }
}

@Composable
private fun Hero(w: WeekReview) {
    Surface(shape = RoundedCornerShape(20.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(18.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text("Spent this week", style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted)
            Text(rupees(w.spentPaise), style = MaterialTheme.typography.displaySmall, fontWeight = FontWeight.Bold)
            val ch = change(w.spentPaise, w.prevSpentPaise)
            Text(
                ch?.let { "${it.first} vs last week (${rupees(w.prevSpentPaise)})" } ?: if (w.prevSpentPaise == 0L) "Nothing spent the week before" else "Same as last week",
                style = MaterialTheme.typography.bodyMedium,
                color = ch?.second ?: HomeColors.Muted,
            )
            Spacer(Modifier.height(6.dp))
            val parts = listOfNotNull(
                if (w.payments == 1) "1 payment" else "${w.payments} payments",
                if (w.incomePaise > 0) "${rupees(w.incomePaise)} came in" else null,
            )
            Text(parts.joinToString(" · "), style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
            if (w.obligationPaise > 0) {
                Text("${rupees(w.obligationPaise)} of obligations (bills, rent, insurance, EMIs, SIPs) kept apart",
                    style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted)
            }
        }
    }
}

@Composable
private fun CategoryRow(c: WeekCategory, top: Long) {
    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Text(c.name, style = MaterialTheme.typography.bodyLarge, modifier = Modifier.weight(1f), maxLines = 1, overflow = TextOverflow.Ellipsis)
            change(c.paise, c.prevPaise)?.let { (t, col) -> Text(t, style = MaterialTheme.typography.labelMedium, color = col, modifier = Modifier.padding(end = 8.dp)) }
            Text(rupees(c.paise), style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.SemiBold)
        }
        LinearProgressIndicator(
            progress = { c.paise.toFloat() / top },
            modifier = Modifier.fillMaxWidth().height(6.dp),
            color = HomeColors.Accent,
            trackColor = HomeColors.AccentSoft,
            drawStopIndicator = {},
        )
        if (c.prevPaise > 0) Text("last week ${rupees(c.prevPaise)}", style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted)
    }
}

@Composable
private fun DueRow(d: DueItem, onOpen: () -> Unit) {
    val date = runCatching { LocalDate.parse(d.dueOn) }.getOrNull()
    Row(
        Modifier.fillMaxWidth().clip(RoundedCornerShape(10.dp)).clickable(enabled = d.ref.isNotBlank(), onClick = onOpen).padding(vertical = 2.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Surface(color = if (d.overdue) Up.copy(alpha = 0.12f) else HomeColors.AccentSoft, shape = RoundedCornerShape(10.dp), modifier = Modifier.size(44.dp)) {
            Column(horizontalAlignment = Alignment.CenterHorizontally, verticalArrangement = Arrangement.Center) {
                Text(date?.dayOfMonth?.toString() ?: "?", style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.Bold,
                    color = if (d.overdue) Up else HomeColors.Accent, textAlign = TextAlign.Center)
                Text(date?.format(DateTimeFormatter.ofPattern("MMM"))?.uppercase() ?: "", style = MaterialTheme.typography.labelSmall,
                    color = if (d.overdue) Up else HomeColors.Accent)
            }
        }
        Spacer(Modifier.width(12.dp))
        Column(Modifier.weight(1f)) {
            Text(d.title, style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.Medium, maxLines = 1, overflow = TextOverflow.Ellipsis)
            val meta = listOfNotNull(when_(date, d.overdue), DUE_KINDS[d.kind], d.who.takeIf { it.isNotBlank() }?.let { "$it's" })
            Text(meta.joinToString(" · "), style = MaterialTheme.typography.labelMedium, color = if (d.overdue) Up else HomeColors.Muted)
        }
        d.amountPaise?.let {
            Text((if (d.incoming) "+" else "") + rupees(it), style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.SemiBold,
                color = if (d.incoming) Down else HomeColors.Ink)
        }
    }
}

private val DUE_KINDS = mapOf(
    "bill" to "Bill", "deadline" to "Deadline", "refund" to "Refund due", "reimbursement" to "Reimbursement due",
    "return_window" to "Return window", "card_bill" to "Card bill", "subscription" to "Subscription", "settlement" to "Settlement",
)

/** A Coming up row opened: what it is, why it's here, the messages it came from and its payments. */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun DueSheet(
    vm: MainViewModel,
    ref: String,
    openTxn: (Long?, Long?) -> Unit,
    onAsk: (String) -> Unit,
    openBills: () -> Unit,
    onClose: () -> Unit,
) {
    var detail by remember(ref) { mutableStateOf<DueDetail?>(null) }
    var failed by remember(ref) { mutableStateOf<String?>(null) }
    LaunchedEffect(ref) {
        money.agent.app.telemetry.Telemetry.screen("due_detail")
        vm.dueDetail(ref).onSuccess { detail = it }.onFailure { failed = it.message ?: "Couldn't load it" }
    }
    ModalBottomSheet(onDismissRequest = onClose, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true), containerColor = HomeColors.Ground) {
        val d = detail
        LazyColumn(Modifier.fillMaxWidth(), contentPadding = PaddingValues(start = 20.dp, end = 20.dp, bottom = 32.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            when {
                failed != null -> item { Text(failed!!, color = HomeColors.Muted) }
                d == null -> item { Box(Modifier.fillMaxWidth().padding(24.dp), contentAlignment = Alignment.Center) { CircularProgressIndicator() } }
                else -> {
                    item {
                        Column {
                            Text(d.title, style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
                            val date = runCatching { LocalDate.parse(d.dueOn) }.getOrNull()
                            val state = when (d.status) {
                                "settled" -> "Settled"
                                "cancelled" -> "No longer expected"
                                "done" -> "Done"
                                else -> when_(date, d.status == "overdue")
                            }
                            Row(verticalAlignment = Alignment.CenterVertically, modifier = Modifier.padding(top = 4.dp)) {
                                Text(
                                    listOfNotNull(state, DUE_KINDS[d.kind]).joinToString(" · "),
                                    style = MaterialTheme.typography.labelLarge,
                                    color = if (d.status == "overdue") Up else HomeColors.Muted,
                                    modifier = Modifier.weight(1f),
                                )
                                d.amountPaise?.let {
                                    Text((if (d.incoming) "+" else "") + rupees(it), style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold,
                                        color = if (d.incoming) Down else HomeColors.Ink)
                                }
                            }
                        }
                    }
                    if (d.facts.isNotEmpty()) item {
                        Block {
                            d.facts.forEach { f ->
                                Row(Modifier.fillMaxWidth()) {
                                    Text(f.label, style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted, modifier = Modifier.width(120.dp))
                                    Text(f.value, style = MaterialTheme.typography.bodyMedium, modifier = Modifier.weight(1f))
                                }
                            }
                        }
                    }
                    if (d.note.isNotBlank()) item { Text(d.note, style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted) }
                    d.payments.forEach { g ->
                        item { Text(g.title, style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(top = 6.dp)) }
                        items(g.rows, key = { "${g.title}:${it.key}" }) { r ->
                            TxnRow(r, onSources = { openTxn(r.entryId, null) }) { openTxn(r.entryId, r.proposalId) }
                        }
                    }
                    if (d.messages.isNotEmpty()) {
                        item { Text("Where this came from", style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(top = 6.dp)) }
                        items(d.messages, key = { "m${it.rawEventId}" }) { SourceRow(it) }
                    }
                    item {
                        Column(Modifier.padding(top = 8.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                            if (d.canCancel && d.obligationId != null) {
                                OutlinedButton(onClick = { vm.cancelDue(d.obligationId!!); onClose() }, modifier = Modifier.fillMaxWidth()) {
                                    Text("Not expecting it any more")
                                }
                            }
                            if (d.page == "bills") {
                                OutlinedButton(onClick = openBills, modifier = Modifier.fillMaxWidth()) { Text("Open in Bills and dues") }
                            }
                            TextButton(onClick = { onAsk("Tell me about \"${d.title}\": what is it, and what should I do about it?") }, modifier = Modifier.fillMaxWidth()) {
                                Icon(HomeIcons.Sparkle, contentDescription = null, modifier = Modifier.size(16.dp), tint = HomeColors.Accent)
                                Spacer(Modifier.width(6.dp))
                                Text("Ask about this")
                            }
                        }
                    }
                }
            }
        }
    }
}

private fun when_(d: LocalDate?, overdue: Boolean): String? {
    d ?: return null
    val n = ChronoUnit.DAYS.between(LocalDate.now(), d)
    return when {
        overdue || n < 0 -> if (n == -1L) "Overdue since yesterday" else "Overdue by ${-n} days"
        n == 0L -> "Today"
        n == 1L -> "Tomorrow"
        else -> "In $n days"
    }
}

/** "↑ 18%" in warm red when spend went up, "↓ 9%" in green when down; null when there's nothing to compare. */
private fun change(now: Long, before: Long): Pair<String, Color>? {
    if (before <= 0 || now == before) return null
    val pct = ((now - before) * 100.0 / before).roundToInt()
    if (pct == 0) return null
    return if (pct > 0) "↑ $pct%" to Up else "↓ ${abs(pct)}%" to Down
}

private fun range(from: String, to: String): String = runCatching {
    val a = LocalDate.parse(from)
    val b = LocalDate.parse(to)
    if (a.month == b.month) "${a.dayOfMonth} – ${b.format(DateTimeFormatter.ofPattern("d MMM"))}"
    else "${a.format(DateTimeFormatter.ofPattern("d MMM"))} – ${b.format(DateTimeFormatter.ofPattern("d MMM"))}"
}.getOrDefault("$from – $to")

@Composable
private fun Heading(text: String, note: String?) {
    Row(Modifier.padding(top = 8.dp), verticalAlignment = Alignment.CenterVertically) {
        Text(text, style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
        note?.let { Text("  ·  $it", style = MaterialTheme.typography.titleSmall, color = HomeColors.Muted) }
    }
}

@Composable
private fun Block(content: @Composable () -> Unit) {
    Surface(shape = RoundedCornerShape(20.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) { content() }
    }
}
