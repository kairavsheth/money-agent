package money.agent.app.ui

import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.fillMaxSize
import android.app.DatePickerDialog
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Checkbox
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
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
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import money.agent.core.Money
import money.agent.core.api.Forecast
import money.agent.core.api.ForecastItem
import money.agent.core.api.Goal
import money.agent.core.api.GoalInput
import java.time.LocalDate
import java.time.format.DateTimeFormatter

private val AheadWarn = Color(0xFFB4441F)
private val Good = Color(0xFF2E7D4F)
private val aheadDay = DateTimeFormatter.ofPattern("d MMM")

/**
 * Money ahead: the next 30 days of the member's own accounts (bills, card dues, subscriptions,
 * autopay, premiums, staff pay and salary, all found from their messages and payments), a "can I
 * afford it?" check, and savings goals and sinking funds with what each member has put in.
 */
/** Which half of money-ahead a tab shows. */
enum class AheadPart { FORECAST, GOALS }

@Composable
fun AheadScreen(vm: MainViewModel, part: AheadPart) {
    val forecast by vm.forecast.collectAsStateWithLifecycle()
    val goals by vm.goals.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    var adding by remember { mutableStateOf(false) }
    var addingTo by remember { mutableStateOf<Goal?>(null) }
    var affording by remember { mutableStateOf(false) }
    var itemMenu by remember { mutableStateOf<ForecastItem?>(null) }
    LaunchedEffect(Unit) { vm.refreshAhead() }
    LazyColumn(
        Modifier.fillMaxSize(),
        contentPadding = PaddingValues(start = 16.dp, end = 16.dp, top = 4.dp, bottom = 80.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        if (part == AheadPart.FORECAST) {
            val f = forecast
            if (f == null) {
                item { if (busy) LoadingLine() else EmptyState("Nothing to look ahead at yet", "Bills, card dues, subscriptions and salary show up here once they're found in your messages.") }
            } else {
                item { ForecastSummary(f) { affording = true } }
                if (f.items.isEmpty()) {
                    item { EmptyState("Nothing expected yet", "Nothing is due in the next ${f.days} days that I know of. Bills, card statements, subscriptions and salary show up here once they're found.") }
                } else {
                    item { SectionHeader("Expected") }
                }
                items(f.items, key = { "i" + it.key }) { ItemRow(it, f) { itemMenu = it } }
            }
        } else {
            val gs = goals?.goals.orEmpty()
            if (goals == null && busy) {
                item { LoadingLine() }
            } else if (gs.isEmpty()) {
                item {
                    EmptyState("No goals yet", "Save towards something, alone or as a family. Yearly costs like insurance and card fees are offered as funds when they're found.",
                        "New goal") { adding = true }
                }
            } else {
                item { SectionHeader("Goals and funds", "New goal") { adding = true } }
            }
            items(gs, key = { "g${it.id}" }) { g -> GoalRow(g, busy, vm) { addingTo = g } }
        }
    }
    if (adding) NewGoalDialog(onDismiss = { adding = false }) { vm.addGoal(it); adding = false }
    addingTo?.let { g ->
        AmountDialog("Set aside for ${g.name}", g.dueThisMonthPaise.takeIf { it > 0 }, onDismiss = { addingTo = null }) { p, _ ->
            vm.contributeToGoal(g.id, p); addingTo = null
        }
    }
    if (affording) {
        AmountDialog("Can I afford it?", null, withDate = true, onDismiss = { affording = false }) { p, on ->
            vm.tryAfford(p, on); affording = false
        }
    }
    itemMenu?.let { it ->
        AlertDialog(
            onDismissRequest = { itemMenu = null },
            title = { Text(it.label) },
            text = { Text("${rupees(kotlin.math.abs(it.amountPaise))} on ${day(it.on)}. Leave it out of the forecast?") },
            confirmButton = { TextButton(onClick = { vm.skipForecastItem(it.key, false); itemMenu = null }) { Text(if (it.amountPaise < 0) "Already paid" else "Not this time") } },
            dismissButton = {
                Row {
                    if (it.source == "income") TextButton(onClick = { vm.skipForecastItem(it.key.substringBeforeLast('@'), true); itemMenu = null }) { Text("Not regular") }
                    TextButton(onClick = { itemMenu = null }) { Text("Keep") }
                }
            },
        )
    }
}

@Composable
private fun ForecastSummary(f: Forecast, onAfford: () -> Unit) {
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Text("Next ${f.days} days", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
            if (f.shortPaise > 0) {
                Text("May run ${rupees(f.shortPaise)} short around ${day(f.shortOn ?: f.lowestOn)}", color = AheadWarn,
                    style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
            } else {
                Text("Lowest ${rupees(f.lowestPaise)} on ${day(f.lowestOn)}", style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
            }
            Text("Now ${rupees(f.startPaise)} · in ${rupees(f.inPaise)} · out ${rupees(f.outPaise)} · end ${rupees(f.endPaise)}",
                style = MaterialTheme.typography.bodySmall)
            if (f.setAsidePaise > 0) {
                Text("Goals still want ${rupees(f.setAsidePaise)} this month: ${rupees(f.freePaise)} free after that",
                    style = MaterialTheme.typography.bodySmall, color = if (f.freePaise < 0) AheadWarn else HomeColors.Muted)
            }
            if (f.whatIfIncluded) Text("Includes the spend you asked about", style = MaterialTheme.typography.bodySmall, color = HomeColors.Accent)
            f.notes.forEach { Text(it, style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted) }
            Sparkline(f)
            OutlinedButton(onClick = onAfford) { Text("Can I afford…?") }
        }
    }
}

/** The running balance as bars, one per day with movements; below zero in the warning colour. */
@Composable
private fun Sparkline(f: Forecast) {
    val pts = f.points
    if (pts.isEmpty()) return
    val top = maxOf(pts.maxOf { kotlin.math.abs(it.balancePaise) }, kotlin.math.abs(f.startPaise), 1L)
    Row(Modifier.fillMaxWidth().height(40.dp).padding(vertical = 4.dp), horizontalArrangement = Arrangement.spacedBy(2.dp), verticalAlignment = Alignment.Bottom) {
        pts.forEach { p ->
            val frac = (kotlin.math.abs(p.balancePaise).toFloat() / top).coerceIn(0.05f, 1f)
            Box(Modifier.weight(1f).fillMaxHeight(frac).clip(RoundedCornerShape(2.dp))
                .background(if (p.balancePaise < 0) AheadWarn else HomeColors.Accent))
        }
    }
}

@Composable
private fun ItemRow(it: ForecastItem, f: Forecast, onTap: () -> Unit) {
    val bal = f.points.firstOrNull { p -> p.on == it.on }?.balancePaise
    Row(Modifier.fillMaxWidth().padding(vertical = 2.dp), verticalAlignment = Alignment.CenterVertically) {
        Column(Modifier.weight(1f)) {
            Text(it.label, fontWeight = FontWeight.Medium)
            val facts = buildList {
                add(day(it.on))
                if (it.overdue) add("overdue")
                if (!it.sure) add("usual amount")
                if (bal != null && bal < 0) add("balance ${rupees(bal)}")
            }
            Text(facts.joinToString(" · "), style = MaterialTheme.typography.bodySmall,
                color = if (it.overdue || (bal ?: 0) < 0) AheadWarn else HomeColors.Muted)
        }
        Text((if (it.amountPaise > 0) "+" else "−") + rupees(kotlin.math.abs(it.amountPaise)),
            color = if (it.amountPaise > 0) Good else Color.Unspecified, fontWeight = FontWeight.SemiBold)
        TextButton(onClick = onTap) { Text("…") }
    }
}

@Composable
private fun GoalRow(g: Goal, busy: Boolean, vm: MainViewModel, onAdd: () -> Unit) {
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(g.name, Modifier.weight(1f), fontWeight = FontWeight.SemiBold)
                Text("${rupees(g.savedPaise)} / ${rupees(g.targetPaise)}", fontWeight = FontWeight.SemiBold)
            }
            val frac = if (g.targetPaise > 0) (g.savedPaise.toFloat() / g.targetPaise).coerceIn(0f, 1f) else 0f
            Box(Modifier.fillMaxWidth().height(6.dp).clip(RoundedCornerShape(3.dp)).background(HomeColors.AccentSoft)) {
                Box(Modifier.fillMaxWidth(frac).height(6.dp).background(if (g.onTrack) HomeColors.Accent else AheadWarn))
            }
            val facts = buildList {
                if (g.kind == "sinking") add("fund for a ${if (g.recurrence == "half_yearly") "six-monthly" else "yearly"} cost")
                g.dueOn?.let { add("by ${day(it)}") }
                if (g.monthlyPaise > 0) add("${rupees(g.monthlyPaise)} a month")
                if (g.shared) add("shared")
                g.account?.let { add("in $it") }
            }
            Text(facts.joinToString(" · "), style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
            if (g.byMember.size > 1 || (g.shared && g.byMember.isNotEmpty())) {
                Text(g.byMember.joinToString(", ") { "${it.name} ${rupees(it.paise)}" }, style = MaterialTheme.typography.bodySmall)
            }
            when (g.status) {
                "suggested" -> Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    OutlinedButton(onClick = { vm.setGoalStatus(g.id, "accept") }, enabled = !busy) { Text("Start saving") }
                    TextButton(onClick = { vm.setGoalStatus(g.id, "dismiss") }, enabled = !busy) { Text("Not needed") }
                }
                "reached" -> Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    Text("Reached", Modifier.weight(1f), color = Good)
                    TextButton(onClick = { vm.setGoalStatus(g.id, "close") }, enabled = !busy) { Text("Close") }
                }
                else -> Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(
                        if (g.dueThisMonthPaise > 0) "${rupees(g.dueThisMonthPaise)} still to set aside this month" else "This month is done",
                        Modifier.weight(1f), style = MaterialTheme.typography.bodySmall, color = if (g.onTrack) HomeColors.Muted else AheadWarn,
                    )
                    OutlinedButton(onClick = onAdd, enabled = !busy) { Text("Add money") }
                }
            }
        }
    }
}

@Composable
private fun NewGoalDialog(onDismiss: () -> Unit, onSave: (GoalInput) -> Unit) {
    var name by remember { mutableStateOf("") }
    var amount by remember { mutableStateOf("") }
    var due by remember { mutableStateOf<LocalDate?>(null) }
    var shared by remember { mutableStateOf(false) }
    val paise = Money.parseRupees(amount)
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("New goal") },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedTextField(name, { name = it }, label = { Text("For, like “New laptop”") }, singleLine = true, modifier = Modifier.fillMaxWidth())
                OutlinedTextField(amount, { amount = it }, label = { Text("How much (₹)") }, singleLine = true, modifier = Modifier.fillMaxWidth(),
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Decimal))
                PickDate("By", due) { due = it }
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Checkbox(shared, { shared = it })
                    Text("Family goal: everyone sees it and can add to it")
                }
            }
        },
        confirmButton = {
            TextButton(onClick = { onSave(GoalInput(name.trim(), paise ?: 0, due?.toString(), shared)) },
                enabled = name.isNotBlank() && paise != null && paise > 0) { Text("Save") }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

@Composable
private fun AmountDialog(title: String, suggested: Long?, withDate: Boolean = false, onDismiss: () -> Unit, onOk: (Long, String?) -> Unit) {
    var amount by remember { mutableStateOf(suggested?.let { Money.display(it).removeSuffix(".00").replace("₹", "").trim() } ?: "") }
    var on by remember { mutableStateOf<LocalDate?>(null) }
    val paise = Money.parseRupees(amount)
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(title) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedTextField(amount, { amount = it }, label = { Text("Amount (₹)") }, singleLine = true, modifier = Modifier.fillMaxWidth(),
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Decimal))
                if (withDate) PickDate("On", on) { on = it }
            }
        },
        confirmButton = { TextButton(onClick = { onOk(paise ?: 0, on?.toString()) }, enabled = paise != null && paise > 0) { Text("OK") } },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

@Composable
private fun PickDate(label: String, date: LocalDate?, onPick: (LocalDate) -> Unit) {
    val context = LocalContext.current
    OutlinedButton(onClick = {
        val d = date ?: LocalDate.now()
        DatePickerDialog(context, { _, y, m, dd -> onPick(LocalDate.of(y, m + 1, dd)) }, d.year, d.monthValue - 1, d.dayOfMonth).show()
    }) { Text("$label ${date?.format(aheadDay) ?: if (label == "On") "today" else "—"}") }
}

private fun day(iso: String): String = runCatching { LocalDate.parse(iso.take(10)).format(aheadDay) }.getOrDefault(iso)
