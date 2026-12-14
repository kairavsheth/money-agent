package money.agent.app.ui

import android.app.DatePickerDialog
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListScope
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Card
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Switch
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
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.repeatOnLifecycle
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.longOrNull
import money.agent.core.Money
import money.agent.core.api.PocketMoney
import money.agent.core.api.Bill
import money.agent.core.api.Booking
import money.agent.core.api.CashFloat
import money.agent.core.api.Deadline
import money.agent.core.api.InboxItem
import money.agent.core.api.MoneyRequest
import money.agent.core.api.MoneyContext
import money.agent.core.api.Obligation
import java.time.LocalDate

private enum class AddKind { BUDGET, EXPECTED, BILL, DEADLINE, CASH, ALLOWANCE, REQUEST }

/** Which part of the plans a tab shows: budgets, what's due, or the household's cash and pocket money. */
enum class PlanPart { BUDGETS, DUES, HOUSEHOLD }

/**
 * Budgets (trips, events, weddings, projects, anything), money we're waiting for, bills, deadlines,
 * cash handed over, pocket money and money requests (P4), one [part] at a time. Sections with
 * something in them come first; empty ones fold into one "Add" row instead of a paragraph each.
 */
@Composable
fun PlansScreen(vm: MainViewModel, part: PlanPart) {
    val plans by vm.plans.collectAsStateWithLifecycle()
    val active by vm.settings.activeContext.collectAsStateWithLifecycle()
    val lifecycle = LocalLifecycleOwner.current.lifecycle
    LaunchedEffect(Unit) { lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) { vm.refreshPlans() } }
    var adding by remember { mutableStateOf<AddKind?>(null) }
    var closing by remember { mutableStateOf<CashFloat?>(null) }

    // Each section: its title, what "Add" makes, whether it has rows, and the rows.
    class Part(val title: String, val kind: AddKind, val addLabel: String, val hint: String, val has: Boolean, val rows: LazyListScope.() -> Unit)
    val trips = plans.contexts
    val loose = plans.bookings.filter { b -> b.contextId == null || trips.none { it.id == b.contextId } }
    val parts = when (part) {
        PlanPart.BUDGETS -> listOf(
            Part("Budgets", AddKind.BUDGET, "Budget", "Trips, weddings, parties, renovations: anything with its own spend. Bookings and spending away from home suggest trips.",
                trips.isNotEmpty() || loose.isNotEmpty()) {
                items(trips, key = { "c${it.id}" }) { c -> TripCard(vm, c, active?.id == c.id, plans.bookings.filter { it.contextId == c.id }) }
                items(loose, key = { "b${it.id}" }) { b -> BookingLine(b) }
            },
        )
        PlanPart.DUES -> listOf(
            Part("Household bills", AddKind.BILL, "Bill", "Electricity, rent, broadband: hear before they're due.", plans.bills.isNotEmpty()) {
                items(plans.bills, key = { "bill${it.id}" }) { b -> BillLine(vm, b) }
            },
            Part("Deadlines", AddKind.DEADLINE, "Deadline", "Insurance renewals, FD maturities, property tax.", plans.deadlines.isNotEmpty()) {
                items(plans.deadlines, key = { "d${it.id}" }) { d -> DeadlineLine(vm, d) }
            },
            Part("Money we're waiting for", AddKind.EXPECTED, "Money owed", "Refunds and failed payments show up here on their own.", plans.obligations.isNotEmpty()) {
                items(plans.obligations, key = { "o${it.id}" }) { o -> ObligationCard(vm, o) }
            },
        )
        PlanPart.HOUSEHOLD -> listOf(
            Part("Cash handed over", AddKind.CASH, "Cash given", "Cash given for the house, tracked as it's spent.", plans.floats.isNotEmpty()) {
                items(plans.floats, key = { "f${it.id}" }) { f -> FloatCard(vm, f) { closing = f } }
            },
            Part("Pocket money", AddKind.ALLOWANCE, "Pocket money", "Paid every week or month; the payer gets a card with a UPI link when it's due.", plans.allowances.isNotEmpty()) {
                items(plans.allowances, key = { "a${it.id}" }) { a -> AllowanceCard(vm, a) }
            },
            Part("Money requests", AddKind.REQUEST, "Ask for money", "Ask for money, like ₹2,000 for books. They approve and pay in one tap.", plans.requests.isNotEmpty()) {
                items(plans.requests, key = { "r${it.id}" }) { r -> RequestLine(vm, r) }
            },
        )
    }

    LazyColumn(
        Modifier.fillMaxSize(),
        contentPadding = PaddingValues(start = 16.dp, end = 16.dp, top = 4.dp, bottom = 80.dp),
        verticalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        plans.errors.forEach { e -> item { ErrorLine("Couldn't load $e") { vm.refreshPlans() } } }
        if (!plans.loaded) {
            item { LoadingLine() }
            return@LazyColumn
        }
        if (part == PlanPart.BUDGETS) {
            item {
                Text(
                    active?.let { "New payments are being tagged to ${it.name}." } ?: "New payments aren't tagged to a budget.",
                    style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted,
                )
            }
        }
        reminders(vm, plans) { kind -> (kind == "context_question") == (part == PlanPart.BUDGETS) && part != PlanPart.HOUSEHOLD }
        val full = parts.filter { it.has }
        full.forEach { pt ->
            section(pt.title) { adding = pt.kind }
            pt.rows(this)
        }
        val empty = parts.filterNot { it.has }
        if (empty.isNotEmpty()) {
            item {
                if (full.isEmpty() && empty.size == 1) {
                    EmptyState(empty[0].title, empty[0].hint, "Add ${empty[0].addLabel.lowercase()}") { adding = empty[0].kind }
                } else {
                    AddRow(if (full.isEmpty()) null else "Add more", empty.map { it.addLabel to { adding = it.kind } },
                        hint = if (full.isEmpty()) empty.joinToString(" ") { it.hint } else null)
                }
            }
        }
    }

    when (adding) {
        AddKind.BUDGET -> BudgetDialog({ adding = null }) { k, n, s, e, b, use -> vm.createBudget(k, n, s, e, b, use); adding = null }
        AddKind.EXPECTED -> ExpectDialog({ adding = null }) { k, who, amt, due, ref -> vm.expectMoney(k, who, amt, due, ref); adding = null }
        AddKind.BILL -> BillDialog({ adding = null }) { k, n, amt, day, words -> vm.addBill(k, n, amt, day, words); adding = null }
        AddKind.DEADLINE -> DeadlineDialog({ adding = null }) { k, t, due, rec, amt -> vm.addDeadline(k, t, due, rec, amt); adding = null }
        AddKind.CASH -> CashDialog(vm, { adding = null }) { who, amt -> vm.giveFloat(who, amt); adding = null }
        AddKind.ALLOWANCE -> AllowanceDialog(vm, { adding = null }) { who, amt, period, day, budget, note ->
            vm.addAllowance(who, amt, period, day, budget, note); adding = null
        }
        AddKind.REQUEST -> RequestDialog(vm, { adding = null }) { amt, purpose, who -> vm.askForMoney(amt, purpose, who); adding = null }
        null -> {}
    }
    closing?.let { f -> CloseCashDialog(f, { closing = null }) { action, note -> vm.closeFloat(f, action, note); closing = null } }
}

private fun LazyListScope.section(title: String, add: String = "Add", onAdd: () -> Unit) {
    item { SectionHeader(title, add, onAdd) }
}

// ---- Reminders: what the agent wants you to look at ----

private fun LazyListScope.reminders(vm: MainViewModel, plans: MainViewModel.Plans, show: (String) -> Boolean) {
    // Proposed trips are answered on their trip card below.
    val list = plans.inbox.filter { it.kind != "context_proposed" && show(it.kind) }
    if (list.isEmpty()) return
    item { Text("Reminders", style = MaterialTheme.typography.titleMedium) }
    items(list, key = { "i${it.id}" }) { item ->
        Card(Modifier.fillMaxWidth()) {
            Column(Modifier.padding(12.dp)) {
                Text(item.title)
                val p = item.payload as? JsonObject
                when (item.kind) {
                    "context_question" -> ContextQuestion(vm, p, plans.answered)
                    "refund_overdue", "reimbursement_followup" -> (p?.get("follow_up") as? JsonObject)?.let { FollowUp(it) }
                }
            }
        }
    }
}

@Composable
private fun ContextQuestion(vm: MainViewModel, p: JsonObject?, answered: Set<String>) {
    val ctx = p.long("context_id") ?: return
    val entries = (p?.get("entries") as? JsonArray).orEmpty().mapNotNull { it as? JsonObject }
    val open = entries.filter { e -> e.long("entry_id")?.let { "$ctx:$it" !in answered } == true }
    if (open.isEmpty()) { Text("All answered.", style = MaterialTheme.typography.bodySmall); return }
    Text("Were these part of ${p.str("context_name") ?: "the trip"}?", style = MaterialTheme.typography.bodySmall)
    open.forEach { e ->
        val id = e.long("entry_id") ?: return@forEach
        Row(verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(listOfNotNull(e.long("amount_paise")?.let { Money.display(it) }, e.str("date")).joinToString(" · "), style = MaterialTheme.typography.bodyMedium)
                e.str("narration")?.let { Text(it, style = MaterialTheme.typography.bodySmall, maxLines = 1) }
            }
            TextButton(onClick = { vm.tagEntry(ctx, id, true) }) { Text("Yes") }
            TextButton(onClick = { vm.tagEntry(ctx, id, false) }) { Text("No") }
        }
    }
}

@Composable
private fun FollowUp(f: JsonObject) {
    val context = LocalContext.current
    val subject = f.str("subject").orEmpty()
    val body = f.str("body").orEmpty()
    if (body.isNotEmpty()) {
        OutlinedButton(onClick = { copy(context, "Follow-up email", "$subject\n\n$body") }) { Text("Copy the follow-up email") }
    }
    (f["steps"] as? JsonArray)?.mapNotNull { (it as? JsonPrimitive)?.contentOrNull }?.takeIf { it.isNotEmpty() }?.let { steps ->
        Text("If there's no answer:", style = MaterialTheme.typography.labelMedium)
        steps.forEachIndexed { i, s -> Text("${i + 1}. $s", style = MaterialTheme.typography.bodySmall) }
    }
}

private fun copy(context: Context, label: String, text: String) {
    (context.getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager).setPrimaryClip(ClipData.newPlainText(label, text))
}

// ---- Budgets ----

@Composable
private fun TripCard(vm: MainViewModel, c: MoneyContext, inUse: Boolean, bookings: List<Booking>) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp)) {
            Text(c.name, style = MaterialTheme.typography.titleSmall)
            Text(
                listOfNotNull(KINDS_BUDGET[c.kind], dates(c.startsOn, c.endsOn), c.places.takeIf { it.isNotEmpty() }?.joinToString(", "), c.budgetPaise?.let { "budget ${Money.display(it)}" })
                    .joinToString(" · "),
                style = MaterialTheme.typography.bodySmall,
            )
            if (c.status == MoneyContext.PROPOSED) {
                Text("Suggested from ${c.proposedFrom ?: "your spending"}. Track it as a ${(KINDS_BUDGET[c.kind] ?: "budget").lowercase()}?", style = MaterialTheme.typography.bodySmall)
                Row {
                    TextButton(onClick = { vm.contextAction(c.id, c.name, "confirm") }) { Text("Yes, track it") }
                    TextButton(onClick = { vm.contextAction(c.id, c.name, "reject") }) { Text("No") }
                }
            } else {
                if (c.summary.isNotBlank()) Text(c.summary)
                bookings.forEach { BookingLine(it) }
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text("Tag new payments", Modifier.weight(1f), style = MaterialTheme.typography.bodyMedium)
                    Switch(inUse, { on -> vm.useForCaptures(if (on) c else null) })
                }
                TextButton(onClick = { vm.contextAction(c.id, c.name, "close") }) { Text("End this ${(KINDS_BUDGET[c.kind] ?: "budget").lowercase()}") }
            }
        }
    }
}

@Composable
private fun BookingLine(b: Booking) {
    val route = listOfNotNull(b.origin, b.destination).joinToString(" → ")
    Text(
        listOfNotNull(b.kind.replaceFirstChar { it.uppercase() }, b.provider, route.ifBlank { null }, b.startsOn, b.amountPaise?.let { Money.display(it) },
            b.status?.takeIf { it == "cancelled" }?.let { "cancelled" + (b.refundPaise?.let { r -> ", refund ${Money.display(r)} expected" } ?: "") })
            .joinToString(" · "),
        style = MaterialTheme.typography.bodySmall,
    )
}

// ---- Obligations, bills, deadlines, cash ----

@Composable
private fun ObligationCard(vm: MainViewModel, o: Obligation) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp)) {
            Row {
                Text(o.title.ifBlank { o.counterparty ?: o.kind }, style = MaterialTheme.typography.titleSmall, modifier = Modifier.weight(1f))
                o.expectedPaise?.let { Text(Money.display(it), style = MaterialTheme.typography.titleSmall) }
            }
            Text(
                listOfNotNull(KINDS_OBLIGATION[o.kind] ?: o.kind.replace('_', ' '), o.dueBy?.let { "due by $it" }, o.status.takeIf { it == "escalated" }?.let { "overdue" })
                    .joinToString(" · "),
                style = MaterialTheme.typography.bodySmall,
            )
            if (o.kind in setOf("refund", "reimbursement", "return_window")) {
                TextButton(onClick = { vm.cancelObligation(o) }) { Text("No longer expected") }
            }
        }
    }
}

@Composable
private fun BillLine(vm: MainViewModel, b: Bill) {
    val context = LocalContext.current
    Column(Modifier.fillMaxWidth()) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Text(b.name, Modifier.weight(1f))
            (b.billedPaise?.takeIf { b.billedDueOn == b.nextDueOn } ?: b.expectedPaise)?.let { Text(Money.display(it)) }
        }
        Text(
            listOfNotNull(
                b.nextDueOn?.let { "next due $it" },
                b.lastPaidOn?.let { "paid $it" + (b.lastPaidPaise?.let { p -> " (${Money.display(p)})" } ?: "") },
                "by ${vm.memberName(b.payerMemberId)}",
                "found in your messages".takeIf { b.source == "found" },
            ).joinToString(" · "),
            style = MaterialTheme.typography.bodySmall,
        )
        b.nextDueOn?.let { due ->
            TextButton(onClick = {
                addToCalendar(context, "${b.name} due", due, "Paid by ${vm.memberName(b.payerMemberId)}", repeatRule(b.cadence))
            }) { Text("Add to calendar") }
        }
    }
}

@Composable
private fun DeadlineLine(vm: MainViewModel, d: Deadline) {
    val context = LocalContext.current
    Column(Modifier.fillMaxWidth()) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Text(d.title, Modifier.weight(1f))
            d.amountPaise?.let { Text(Money.display(it)) }
        }
        Text(
            listOfNotNull(
                d.dueOn, d.recurrence.takeIf { it != "none" }?.replace('_', '-'), vm.memberName(d.responsibleMemberId),
                "found in your messages".takeIf { d.source == "found" },
            ).joinToString(" · "),
            style = MaterialTheme.typography.bodySmall,
        )
        if (d.status == "active") {
            TextButton(onClick = {
                addToCalendar(context, d.title, d.dueOn, "Handled by ${vm.memberName(d.responsibleMemberId)}", repeatRule(d.recurrence))
            }) { Text("Add to calendar") }
        }
    }
}

@Composable
private fun FloatCard(vm: MainViewModel, f: CashFloat, onClose: () -> Unit) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp)) {
            Text("${vm.memberName(f.giverMemberId)} → ${vm.memberName(f.holderMemberId)}", style = MaterialTheme.typography.titleSmall)
            Text(
                "${Money.display(f.leftPaise)} left of ${Money.display(f.amountPaise)}" + (if (f.pendingPaise > 0) " · ${Money.display(f.pendingPaise)} waiting to be confirmed" else ""),
                color = if (f.low) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.onSurface,
            )
            TextButton(onClick = onClose, enabled = f.pendingPaise == 0L) { Text("Settle it") }
        }
    }
}

private val WEEKDAYS = listOf("Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun")

@Composable
private fun AllowanceCard(vm: MainViewModel, a: PocketMoney) {
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(12.dp)) {
            val every = if (a.period == "weekly") "every ${WEEKDAYS.getOrElse(a.day - 1) { "week" }}" else "on the ${a.day}${ordinal(a.day)} of each month"
            Text("${vm.memberName(a.payerMemberId)} → ${vm.memberName(a.memberId)} · ${Money.display(a.amountPaise)} $every", style = MaterialTheme.typography.titleSmall)
            val state = when {
                a.status == "paused" -> "Paused"
                a.instalment == "paid" -> "Paid for this ${if (a.period == "weekly") "week" else "month"}"
                a.instalment == "approved" -> "Due now: waiting for the payment"
                a.instalment == "cancelled" -> "Skipped this time"
                else -> "Next due ${a.periodStart}"
            }
            Text(state + (a.note?.let { " · $it" } ?: ""), style = MaterialTheme.typography.bodySmall)
            a.budgetPaise?.let { b ->
                Text(
                    "Spent ${Money.display(a.spentPaise)} of ${Money.display(b)} budget until ${a.periodEnd}",
                    color = if (a.spentPaise >= b) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.onSurface,
                )
            }
            if (vm.settings.members?.me != a.memberId) {
                Row {
                    if (a.status == "active") TextButton(onClick = { vm.setAllowanceStatus(a, "paused") }) { Text("Pause") }
                    else TextButton(onClick = { vm.setAllowanceStatus(a, "active") }) { Text("Resume") }
                    TextButton(onClick = { vm.setAllowanceStatus(a, "ended") }) { Text("Stop") }
                }
            }
        }
    }
}

private fun ordinal(n: Int) = if (n in 11..13) "th" else when (n % 10) { 1 -> "st"; 2 -> "nd"; 3 -> "rd"; else -> "th" }

@Composable
private fun RequestLine(vm: MainViewModel, r: MoneyRequest) {
    val me = vm.settings.members?.me
    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
        Column(Modifier.weight(1f)) {
            val who = if (r.requesterMemberId == me) "You asked ${r.approver}" else "${r.requester} asked"
            Text("${Money.display(r.amountPaise)} · ${r.purpose}", style = MaterialTheme.typography.bodyMedium)
            val status = when (r.status) {
                "pending" -> "waiting"
                "approved" -> "approved by ${r.decidedBy ?: r.approver}, not paid yet"
                "paid" -> "paid" + (if (r.paidHow == "cash") " in cash" else "")
                "declined" -> "${r.decidedBy ?: r.approver} said no" + (r.answerNote?.let { ": “$it”" } ?: "")
                else -> "withdrawn"
            }
            Text("$who · $status", style = MaterialTheme.typography.bodySmall)
        }
        if (r.status == "pending" && r.requesterMemberId == me) TextButton(onClick = { vm.withdrawRequest(r) }) { Text("Withdraw") }
    }
}

// ---- Dialogs ----

/** Kinds of budget, as the server names them. */
val KINDS_BUDGET = linkedMapOf(
    "event" to "Event", "trip" to "Trip", "wedding" to "Wedding", "project" to "Project",
    "renovation" to "Renovation", "club" to "Club", "other" to "Other",
)

@Composable
private fun BudgetDialog(onDismiss: () -> Unit, onSave: (String, String, String?, String?, String, Boolean) -> Unit) {
    var kind by remember { mutableStateOf("event") }
    var name by remember { mutableStateOf("") }
    var start by remember { mutableStateOf<LocalDate?>(LocalDate.now()) }
    var end by remember { mutableStateOf<LocalDate?>(null) }
    var budget by remember { mutableStateOf("") }
    var use by remember { mutableStateOf(false) }
    FormDialog("New budget", onDismiss, ok = name.isNotBlank() && (budget.isBlank() || Money.parseRupees(budget) != null) && (start == null || end == null || !end!!.isBefore(start)), onOk = {
        onSave(kind, name, start?.toString(), end?.toString(), budget, use)
    }) {
        Chips(KINDS_BUDGET, kind) { kind = it; if (it == "trip") use = true }
        val example = when (kind) {
            "trip" -> "Goa in December"
            "wedding" -> "Riya's wedding"
            "project", "renovation" -> "Kitchen renovation"
            "club" -> "Cricket club"
            "event" -> "Diwali party"
            else -> "New sofa"
        }
        OutlinedTextField(name, { name = it }, label = { Text("Name, like $example") }, singleLine = true, modifier = Modifier.fillMaxWidth())
        Row {
            DateButton("From", start) { start = it }
            Spacer(Modifier.size(8.dp))
            DateButton("Until", end) { end = it }
        }
        AmountField(budget, "Budget (optional)") { budget = it }
        Row(verticalAlignment = Alignment.CenterVertically) {
            Text("Tag every new payment to it", Modifier.weight(1f))
            Switch(use, { use = it })
        }
        Text("Or put single payments in it from their card or from History.", style = MaterialTheme.typography.bodySmall)
    }
}

@Composable
private fun ExpectDialog(onDismiss: () -> Unit, onSave: (String, String, String, String?, String) -> Unit) {
    var kind by remember { mutableStateOf("refund") }
    var who by remember { mutableStateOf("") }
    var amount by remember { mutableStateOf("") }
    var due by remember { mutableStateOf<LocalDate?>(LocalDate.now().plusDays(7)) }
    var ref by remember { mutableStateOf("") }
    FormDialog(
        "Money you're waiting for", onDismiss,
        ok = who.isNotBlank() && (amount.isBlank() || Money.parseRupees(amount) != null) && (kind != "return_window" || due != null),
        onOk = { onSave(kind, who, amount, due?.toString(), ref) },
    ) {
        Chips(KINDS_OBLIGATION.filterKeys { it in setOf("refund", "reimbursement", "return_window") }, kind) { kind = it }
        OutlinedTextField(who, { who = it }, label = { Text("From (shop, company, person)") }, singleLine = true, modifier = Modifier.fillMaxWidth())
        AmountField(amount, "Amount") { amount = it }
        DateButton(if (kind == "return_window") "Return by" else "Expected by", due) { due = it }
        OutlinedTextField(ref, { ref = it }, label = { Text("Order or reference number (optional)") }, singleLine = true, modifier = Modifier.fillMaxWidth())
    }
}

@Composable
private fun BillDialog(onDismiss: () -> Unit, onSave: (String, String, String, Int, String) -> Unit) {
    var kind by remember { mutableStateOf("electricity") }
    var name by remember { mutableStateOf("Electricity") }
    var amount by remember { mutableStateOf("") }
    var day by remember { mutableStateOf("") }
    var words by remember { mutableStateOf("") }
    val dueDay = day.toIntOrNull()?.takeIf { it in 1..31 }
    FormDialog("New bill", onDismiss, ok = name.isNotBlank() && dueDay != null && (amount.isBlank() || Money.parseRupees(amount) != null), onOk = {
        onSave(kind, name, amount, dueDay ?: 1, words)
    }) {
        Chips(KINDS_BILL, kind) { k -> if (name.isBlank() || name == KINDS_BILL[kind]) name = KINDS_BILL[k].orEmpty(); kind = k }
        OutlinedTextField(name, { name = it }, label = { Text("Name") }, singleLine = true, modifier = Modifier.fillMaxWidth())
        AmountField(amount, "Usual amount (optional)") { amount = it }
        OutlinedTextField(
            day, { day = it.filter(Char::isDigit).take(2) }, label = { Text("Due day of the month") }, singleLine = true,
            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number), modifier = Modifier.fillMaxWidth(),
        )
        OutlinedTextField(words, { words = it }, label = { Text("Words on the payment, like bescom") }, singleLine = true, modifier = Modifier.fillMaxWidth())
    }
}

@Composable
private fun DeadlineDialog(onDismiss: () -> Unit, onSave: (String, String, String, String, String) -> Unit) {
    var kind by remember { mutableStateOf("insurance_renewal") }
    var title by remember { mutableStateOf("") }
    var due by remember { mutableStateOf<LocalDate?>(null) }
    var rec by remember { mutableStateOf("yearly") }
    var amount by remember { mutableStateOf("") }
    FormDialog("New deadline", onDismiss, ok = title.isNotBlank() && due != null && (amount.isBlank() || Money.parseRupees(amount) != null), onOk = {
        onSave(kind, title, due.toString(), rec, amount)
    }) {
        Chips(KINDS_DEADLINE, kind) { kind = it }
        OutlinedTextField(title, { title = it }, label = { Text("What, like Car insurance") }, singleLine = true, modifier = Modifier.fillMaxWidth())
        DateButton("Due", due) { due = it }
        Chips(RECURRENCE, rec) { rec = it }
        AmountField(amount, "Amount (optional)") { amount = it }
    }
}

@Composable
private fun CashDialog(vm: MainViewModel, onDismiss: () -> Unit, onSave: (Long, String) -> Unit) {
    val members = remember { vm.settings.members }
    val others = members?.members.orEmpty().filter { it.id != members?.me }.associate { it.id.toString() to it.displayName }
    var who by remember { mutableStateOf(others.keys.firstOrNull()) }
    var amount by remember { mutableStateOf("") }
    FormDialog("Cash you gave for the house", onDismiss, ok = who != null && Money.parseRupees(amount) != null, onOk = {
        who?.toLongOrNull()?.let { onSave(it, amount) }
    }) {
        if (others.isEmpty()) Text("No one else is in the household yet.")
        Chips(others, who.orEmpty()) { who = it }
        AmountField(amount, "Amount") { amount = it }
    }
}

@Composable
private fun AllowanceDialog(vm: MainViewModel, onDismiss: () -> Unit, onSave: (Long, String, String, Int, String, String) -> Unit) {
    val members = remember { vm.settings.members }
    val others = members?.members.orEmpty().filter { it.id != members?.me }.associate { it.id.toString() to it.displayName }
    var who by remember { mutableStateOf(others.keys.firstOrNull()) }
    var amount by remember { mutableStateOf("") }
    var period by remember { mutableStateOf("monthly") }
    var day by remember { mutableStateOf(1) }
    var dayText by remember { mutableStateOf("1") }
    var budget by remember { mutableStateOf("") }
    var note by remember { mutableStateOf("") }
    val dayOk = period == "weekly" || dayText.toIntOrNull() in 1..28
    FormDialog("Pocket money you pay", onDismiss, ok = who != null && dayOk && Money.parseRupees(amount) != null && (budget.isBlank() || Money.parseRupees(budget) != null), onOk = {
        if (period == "monthly") day = dayText.toInt()
        who?.toLongOrNull()?.let { onSave(it, amount, period, day, budget, note) }
    }) {
        if (others.isEmpty()) Text("No one else is in the household yet.")
        Chips(others, who.orEmpty()) { who = it }
        AmountField(amount, "Amount") { amount = it }
        Chips(mapOf("weekly" to "Every week", "monthly" to "Every month"), period) { period = it; day = 1; dayText = "1" }
        if (period == "weekly") {
            Chips(WEEKDAYS.withIndex().associate { (i, d) -> (i + 1).toString() to d }, day.toString()) { day = it.toInt() }
        } else {
            OutlinedTextField(dayText, { dayText = it.filter(Char::isDigit).take(2) },
                label = { Text("Day of the month (1-28)") }, singleLine = true, isError = !dayOk,
                keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number), modifier = Modifier.fillMaxWidth())
        }
        AmountField(budget, "Spending budget per period (optional)") { budget = it }
        OutlinedTextField(note, { note = it.take(100) }, label = { Text("Note (optional)") }, singleLine = true, modifier = Modifier.fillMaxWidth())
    }
}

@Composable
private fun RequestDialog(vm: MainViewModel, onDismiss: () -> Unit, onSave: (String, String, Long?) -> Unit) {
    val members = remember { vm.settings.members }
    val others = members?.members.orEmpty().filter { it.id != members?.me }
    val options = linkedMapOf("" to "Any admin") + others.associate { it.id.toString() to it.displayName }
    var who by remember { mutableStateOf(if (others.count { it.role == "admin" } == 0) others.firstOrNull()?.id?.toString().orEmpty() else "") }
    var amount by remember { mutableStateOf("") }
    var purpose by remember { mutableStateOf("") }
    FormDialog("Ask for money", onDismiss, ok = Money.parseRupees(amount) != null && purpose.isNotBlank(), onOk = {
        onSave(amount, purpose, who.toLongOrNull())
    }) {
        Text("Who to ask")
        Chips(options, who) { who = it }
        AmountField(amount, "Amount") { amount = it }
        OutlinedTextField(purpose, { purpose = it.take(100) }, label = { Text("What it's for, like books") }, singleLine = true, modifier = Modifier.fillMaxWidth())
    }
}

@Composable
private fun CloseCashDialog(f: CashFloat, onDismiss: () -> Unit, onSave: (String, String?) -> Unit) {
    var action by remember { mutableStateOf("return") }
    var note by remember { mutableStateOf("") }
    FormDialog("Settle ${Money.display(f.leftPaise)}", onDismiss, ok = action == "return" || note.isNotBlank(), onOk = { onSave(action, note) }) {
        Chips(mapOf("return" to "Cash came back", "write_off" to "Spent, write it off"), action) { action = it }
        OutlinedTextField(note, { note = it }, label = { Text(if (action == "write_off") "What it went on" else "Note (optional)") }, modifier = Modifier.fillMaxWidth())
    }
}

@Composable
private fun FormDialog(title: String, onDismiss: () -> Unit, ok: Boolean, onOk: () -> Unit, content: @Composable () -> Unit) {
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(title) },
        text = { Column(verticalArrangement = Arrangement.spacedBy(8.dp)) { content() } },
        confirmButton = { TextButton(onClick = onOk, enabled = ok) { Text("Save") } },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

@Composable
private fun Chips(options: Map<String, String>, selected: String, onPick: (String) -> Unit) {
    Row(Modifier.horizontalScroll(rememberScrollState())) {
        options.forEach { (k, label) ->
            FilterChip(selected = k == selected, onClick = { onPick(k) }, label = { Text(label) }, modifier = Modifier.padding(end = 6.dp))
        }
    }
}

@Composable
private fun AmountField(value: String, label: String, onChange: (String) -> Unit) {
    OutlinedTextField(
        value, onChange, label = { Text("$label (₹)") }, singleLine = true,
        isError = value.isNotBlank() && Money.parseRupees(value) == null,
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Decimal), modifier = Modifier.fillMaxWidth(),
    )
}

@Composable
private fun DateButton(label: String, date: LocalDate?, onPick: (LocalDate) -> Unit) {
    val context = LocalContext.current
    OutlinedButton(onClick = {
        val d = date ?: LocalDate.now()
        DatePickerDialog(context, { _, y, m, day -> onPick(LocalDate.of(y, m + 1, day)) }, d.year, d.monthValue - 1, d.dayOfMonth).show()
    }) { Text("$label ${date?.toString() ?: "—"}") }
}

private fun dates(from: String?, to: String?): String? = when {
    from != null && to != null -> "$from to $to"
    from != null -> "from $from"
    to != null -> "until $to"
    else -> null
}

private fun JsonObject?.str(k: String): String? = (this?.get(k) as? JsonPrimitive)?.contentOrNull?.takeIf { it.isNotBlank() }
private fun JsonObject?.long(k: String): Long? = (this?.get(k) as? JsonPrimitive)?.longOrNull

internal val KINDS_OBLIGATION = linkedMapOf(
    "refund" to "Refund", "reimbursement" to "Reimbursement", "return_window" to "Return window",
    "card_bill" to "Card bill", "subscription" to "Subscription",
)
private val KINDS_BILL = linkedMapOf(
    "electricity" to "Electricity", "gas" to "Gas", "broadband" to "Broadband", "maintenance" to "Maintenance",
    "rent" to "Rent", "school_fees" to "School fees", "water" to "Water", "mobile" to "Postpaid mobile", "other" to "Other",
)
private val KINDS_DEADLINE = linkedMapOf(
    "insurance_renewal" to "Insurance renewal", "insurance_premium" to "Insurance premium", "fd_maturity" to "FD maturity",
    "sip" to "SIP", "property_tax" to "Property tax", "vehicle_insurance" to "Vehicle insurance", "puc" to "PUC", "fee" to "Fees", "other" to "Other",
)
private val RECURRENCE = linkedMapOf(
    "none" to "Once", "monthly" to "Monthly", "quarterly" to "Quarterly", "half_yearly" to "Half-yearly", "yearly" to "Yearly",
)
