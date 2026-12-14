package money.agent.app.ui

import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.FilterChip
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
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import money.agent.core.api.StaffEvent
import money.agent.core.api.StaffInput
import money.agent.core.api.StaffMember
import java.time.LocalDate
import java.time.format.DateTimeFormatter

private val dayFmt = DateTimeFormatter.ofPattern("d MMM")

/**
 * Domestic staff: who works for the household, this month's pay (leave, advance held back, bonus),
 * advances still to recover and recent records. People found from monthly UPI payments are asked
 * about at the top. Each person takes words: "paid 7,500", "advance 2000", "2 days leave".
 */
@Composable
fun StaffScreen(vm: MainViewModel) {
    val list by vm.staff.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    LaunchedEffect(Unit) { vm.refreshStaff() }
    val l = list
    var adding by remember { mutableStateOf(false) }
    LazyColumn(
        Modifier.fillMaxSize(),
        contentPadding = androidx.compose.foundation.layout.PaddingValues(start = 16.dp, end = 16.dp, top = 4.dp, bottom = 80.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        if (l == null) {
            item { if (busy) LoadingLine() else EmptyState("Couldn't load this", "Check the connection and try again.", "Try again") { vm.refreshStaff() } }
            return@LazyColumn
        }
        val found = l.staff.filter { it.status == "suggested" }
        items(found, key = { "f${it.id}" }) { FoundRow(it, busy, vm) }
        val people = l.staff.filter { it.status == "active" || it.status == "left" }
        item {
            Text(
                if (people.isEmpty()) "No one yet. People you pay about the same amount every month by UPI show up here to confirm; or add someone you pay in cash."
                else "${people.count { it.status == "active" }} working for the household",
                style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold,
            )
        }
        items(people, key = { "s${it.id}" }) { s -> StaffRow(s, l.events.filter { it.staffId == s.id }.take(5), busy, vm) }
        item {
            if (adding) AddStaff(busy, onDone = { adding = false }, vm = vm)
            else OutlinedButton(onClick = { adding = true }, enabled = !busy) { Text("Add someone") }
        }
    }
}

@Composable
private fun FoundRow(s: StaffMember, busy: Boolean, vm: MainViewModel) {
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Text("You pay ${s.name} about ${s.salaryPaise?.let(::rupees) ?: "the same"} every month. Do they work for you?", fontWeight = FontWeight.SemiBold)
            Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                listOf("cook", "driver", "help").forEach { r ->
                    OutlinedButton(onClick = { vm.answerFoundStaff(s.id, r) }, enabled = !busy) { Text(r.replaceFirstChar { it.uppercase() }) }
                }
                TextButton(onClick = { vm.answerFoundStaff(s.id, null) }, enabled = !busy) { Text("Not staff") }
            }
        }
    }
}

@Composable
private fun StaffRow(s: StaffMember, events: List<StaffEvent>, busy: Boolean, vm: MainViewModel) {
    var words by remember { mutableStateOf("") }
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text("${s.name} · ${s.role}", Modifier.weight(1f), fontWeight = FontWeight.SemiBold)
                s.salaryPaise?.let { Text("${rupees(it)} a month") }
            }
            val facts = buildList {
                s.payDay?.let { add("paid on the ${ordinal(it)}") }
                add(if (s.payMode == "cash") "cash" else "UPI")
                if (s.advanceOutstandingPaise > 0) add("${rupees(s.advanceOutstandingPaise)} advance to recover")
                if (s.status == "left") add("left")
            }
            Text(facts.joinToString(" · "), style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
            s.due?.let { d ->
                val parts = buildList {
                    if (d.leaveDays > 0) add("${fmt(d.leaveDays)} days off")
                    if (d.leaveCutPaise > 0) add("− ${rupees(d.leaveCutPaise)}")
                    if (d.recoverPaise > 0) add("− ${rupees(d.recoverPaise)} advance")
                    if (d.bonusOwedPaise > 0) add("+ ${rupees(d.bonusOwedPaise)} bonus")
                }
                val head = if (d.paid) "This month: paid ${rupees(d.paidPaise)}" else "This month: ${rupees(d.netPaise)} due${d.payOn?.let { " on ${day(it)}" } ?: ""}"
                Text((listOf(head) + parts).joinToString(" · "), style = MaterialTheme.typography.bodySmall)
            }
            events.forEach { e ->
                val what = when {
                    e.kind == "leave" -> "${fmt(e.days ?: 1.0)} days leave"
                    e.kind == "recovery" -> "${rupees(e.amountPaise ?: 0)} advance held back"
                    e.status == "owed" -> "${rupees(e.amountPaise ?: 0)} bonus with the next pay"
                    e.status == "awaiting" -> "${rupees(e.amountPaise ?: 0)} ${e.kind}, waiting for the payment"
                    e.kind == "unsorted" -> "${rupees(e.amountPaise ?: 0)}: what was it? (see card)"
                    else -> "${rupees(e.amountPaise ?: 0)} ${e.kind}"
                }
                Text("${day(e.onDate)}  $what", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
            }
            if (s.status == "active") {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    OutlinedTextField(words, { words = it }, Modifier.weight(1f), singleLine = true,
                        placeholder = { Text("“paid 7,500”, “advance 2000”, “2 days leave”") })
                    TextButton(onClick = { vm.sayStaff(s.id, words); words = "" }, enabled = !busy && words.isNotBlank()) { Text("Save") }
                }
            }
        }
    }
}

@Composable
private fun AddStaff(busy: Boolean, onDone: () -> Unit, vm: MainViewModel) {
    var name by remember { mutableStateOf("") }
    var role by remember { mutableStateOf("help") }
    var salary by remember { mutableStateOf("") }
    var payDay by remember { mutableStateOf("1") }
    var upi by remember { mutableStateOf("") }
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            OutlinedTextField(name, { name = it }, Modifier.fillMaxWidth(), label = { Text("Name") }, singleLine = true)
            Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                listOf("cook", "driver", "help", "nanny").forEach { r ->
                    FilterChip(selected = role == r, onClick = { role = r }, label = { Text(r) })
                }
            }
            Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                OutlinedTextField(salary, { salary = it.filter(Char::isDigit) }, Modifier.weight(1f), label = { Text("Salary ₹") },
                    singleLine = true, keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number))
                OutlinedTextField(payDay, { payDay = it.filter(Char::isDigit).take(2) }, Modifier.weight(1f), label = { Text("Pay day") },
                    singleLine = true, keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number))
            }
            OutlinedTextField(upi, { upi = it.trim() }, Modifier.fillMaxWidth(), label = { Text("UPI ID (blank: paid in cash)") }, singleLine = true)
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedButton(onClick = {
                    vm.addStaff(StaffInput(name = name.trim(), role = role, salaryPaise = salary.toLongOrNull()?.times(100),
                        payDay = payDay.toIntOrNull()?.coerceIn(1, 31), payMode = if (upi.isBlank()) "cash" else "upi", vpa = upi.ifBlank { null }))
                    onDone()
                }, enabled = !busy && name.isNotBlank()) { Text("Add") }
                TextButton(onClick = onDone) { Text("Cancel") }
            }
        }
    }
}

private fun ordinal(n: Int) = n.toString() + when {
    n % 100 in 11..13 -> "th"
    n % 10 == 1 -> "st"
    n % 10 == 2 -> "nd"
    n % 10 == 3 -> "rd"
    else -> "th"
}

private fun fmt(d: Double) = if (d % 1.0 == 0.0) d.toLong().toString() else d.toString()

private fun day(iso: String): String = runCatching { LocalDate.parse(iso.take(10)).format(dayFmt) }.getOrDefault(iso)
