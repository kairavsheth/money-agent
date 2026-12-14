package money.agent.app.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.FilterChip
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import money.agent.core.api.Block
import money.agent.core.api.SpendLine
import money.agent.core.api.SpendingReport
import java.time.LocalDate
import java.time.format.DateTimeFormatter

private val SpendUp = Color(0xFFB4441F)
private val SpendDown = Color(0xFF1B6B3A)

/**
 * Spending analytics: this week or this month, voluntary spends by category against the member's
 * usual (median of the weeks or months before), spends inside a budget apart, and obligations
 * (insurance, SIPs, EMIs, rent, bills, staff pay) apart, since they can't be cut. Any category can
 * be moved between spends and obligations. Mounted in the weekly review; self-contained so another
 * screen can mount it too.
 */
@Composable
fun SpendingSection(vm: MainViewModel, openTxn: (Long?, Long?) -> Unit) {
    val ui by vm.spending.collectAsStateWithLifecycle()
    var month by rememberSaveable { mutableStateOf(false) }
    LaunchedEffect(Unit) { vm.refreshSpending() }
    val r = ui.reports?.let { if (month) it.month else it.week }
    Column(verticalArrangement = Arrangement.spacedBy(10.dp)) {
        Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            Text("Spending", style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold, modifier = Modifier.weight(1f))
            FilterChip(selected = !month, onClick = { month = false }, label = { Text("Week") })
            FilterChip(selected = month, onClick = { month = true }, label = { Text("Month") })
        }
        ui.error?.let { e ->
            Text(e, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodyMedium)
            TextButton(onClick = { vm.refreshSpending() }) { Text("Try again") }
        }
        if (r == null) {
            if (ui.loading) Text("Working it out…", color = HomeColors.Muted)
            return@Column
        }
        SpendHero(r)
        if (r.groups.isNotEmpty()) {
            Panel {
                Text("Spends by category", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
                val top = r.groups.maxOf { maxOf(it.paise, it.usualPaise) }.coerceAtLeast(1)
                r.groups.forEach { l ->
                    LineRow(l, top, r.learning, openTxn, action = "Count as an obligation") {
                        vm.setSpendClass(l.group, l.name, "obligation")
                    }
                }
            }
        }
        if (r.budgets.isNotEmpty()) {
            Panel {
                Row {
                    Text("In budgets", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted, modifier = Modifier.weight(1f))
                    Text(rupees(r.budgetPaise), style = MaterialTheme.typography.labelLarge, fontWeight = FontWeight.SemiBold)
                }
                Text("Trips, events and projects are watched by their budget, so they're kept out of the usual.",
                    style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
                val top = r.budgets.maxOf { it.paise }.coerceAtLeast(1)
                r.budgets.forEach { l -> LineRow(l, top, true, openTxn, action = null) {} }
            }
        }
        Panel {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Column(Modifier.weight(1f)) {
                    Text("Obligations", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
                    Text("Insurance, SIPs, EMIs, rent, bills, staff, fees: not counted as spending.",
                        style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
                }
                Column(horizontalAlignment = Alignment.End) {
                    Text(rupees(r.obligationPaise), style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
                    if (!r.learning && r.usualObligationPaise > 0) {
                        Text("usually ${rupees(r.usualObligationPaise)}", style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted)
                    }
                }
            }
            if (r.obligations.isEmpty()) Text("None this ${r.period}.", color = HomeColors.Muted, style = MaterialTheme.typography.bodyMedium)
            val top = r.obligations.maxOfOrNull { maxOf(it.paise, it.usualPaise) }?.coerceAtLeast(1) ?: 1
            r.obligations.forEach { l ->
                LineRow(l, top, true, openTxn, action = if (l.group == "Expenses:Investments") null else "Count as a spend") {
                    vm.setSpendClass(l.group, l.name, "spend")
                }
            }
        }
    }
}

@Composable
private fun SpendHero(r: SpendingReport) {
    Surface(shape = RoundedCornerShape(20.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(18.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text(
                (if (r.period == "month") "Spends this month" else "Spends in the last 7 days") + "  ·  " + span(r.from, r.to),
                style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted,
            )
            Text(rupees(r.spendPaise), style = MaterialTheme.typography.displaySmall, fontWeight = FontWeight.Bold)
            val (line, color) = when (r.verdict) {
                "up" -> "Up ${pctOf(r.spendPaise, r.usualPaise)}% on your usual ${rupees(r.usualPaise)}. Worth a look." to SpendUp
                "down" -> "Down ${-pctOf(r.spendPaise, r.usualPaise)}% on your usual ${rupees(r.usualPaise)}. Well done." to SpendDown
                "usual" -> "About your usual ${rupees(r.usualPaise)}" to HomeColors.Muted
                else -> "Still learning your usual: it needs 3 ${r.period}s of history." to HomeColors.Muted
            }
            Text(line, style = MaterialTheme.typography.bodyMedium, color = color)
            if (r.trend.size > 2) {
                Spacer(Modifier.height(4.dp))
                BlockView(Block(type = Block.SPARKLINE, points = r.trend))
                Text(if (r.period == "month") "Last ${r.trend.size} months" else "Last ${r.trend.size} weeks",
                    style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted)
            }
        }
    }
}

/** One category: spent and usual with a bar; a tap shows its sub-categories and biggest payments. */
@Composable
private fun LineRow(l: SpendLine, top: Long, learning: Boolean, openTxn: (Long?, Long?) -> Unit, action: String?, onAction: () -> Unit) {
    var open by rememberSaveable(l.group) { mutableStateOf(false) }
    Column(Modifier.fillMaxWidth().clickable { open = !open }.padding(vertical = 2.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Text(l.name, style = MaterialTheme.typography.bodyLarge, modifier = Modifier.weight(1f), maxLines = 1, overflow = TextOverflow.Ellipsis)
            badge(l)?.let { (t, c) -> Text(t, style = MaterialTheme.typography.labelMedium, color = c, modifier = Modifier.padding(end = 8.dp)) }
            Text(rupees(l.paise), style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.SemiBold)
        }
        LinearProgressIndicator(
            progress = { (l.paise.toFloat() / top).coerceIn(0f, 1f) },
            modifier = Modifier.fillMaxWidth().height(6.dp),
            color = when (l.change) { "up", "new" -> SpendUp; "down" -> SpendDown; else -> HomeColors.Accent },
            trackColor = HomeColors.AccentSoft,
            drawStopIndicator = {},
        )
        if (!learning && l.usualPaise > 0) {
            Text("usually ${rupees(l.usualPaise)}", style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted)
        }
        if (open) {
            l.subs.forEach { s ->
                Row(Modifier.padding(start = 12.dp)) {
                    Text(s.name, style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted, modifier = Modifier.weight(1f))
                    Text(rupees(s.paise), style = MaterialTheme.typography.bodySmall)
                }
            }
            l.biggest.forEach { p ->
                Row(Modifier.fillMaxWidth().clickable { openTxn(p.entryId, null) }.padding(start = 12.dp, top = 2.dp, bottom = 2.dp)) {
                    Column(Modifier.weight(1f)) {
                        Text(p.label.ifBlank { "Payment" }, style = MaterialTheme.typography.bodyMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                        Text(day(p.date), style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted)
                    }
                    Text(rupees(p.paise), style = MaterialTheme.typography.bodyMedium, fontWeight = FontWeight.SemiBold)
                }
            }
            if (action != null) {
                TextButton(onClick = onAction, modifier = Modifier.padding(start = 4.dp)) { Text(action) }
            }
        }
    }
}

private fun badge(l: SpendLine): Pair<String, Color>? = when (l.change) {
    "new" -> "new" to SpendUp
    "up" -> "↑ ${pctOf(l.paise, l.usualPaise)}%" to SpendUp
    "down" -> "↓ ${-pctOf(l.paise, l.usualPaise)}%" to SpendDown
    else -> null
}

private fun pctOf(now: Long, usual: Long): Int = if (usual <= 0) 0 else ((now - usual) * 100 / usual).toInt()

@Composable
private fun Panel(content: @Composable () -> Unit) {
    Surface(shape = RoundedCornerShape(20.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) { content() }
    }
}

private val dayFmt = DateTimeFormatter.ofPattern("d MMM")

private fun day(iso: String): String = runCatching { LocalDate.parse(iso).format(dayFmt) }.getOrDefault(iso)

private fun span(from: String, to: String): String = "${day(from)} – ${day(to)}"
