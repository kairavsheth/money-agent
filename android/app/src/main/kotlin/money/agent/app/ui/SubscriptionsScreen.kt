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
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import money.agent.core.api.Mandate
import money.agent.core.api.Subscription
import java.time.LocalDate
import java.time.format.DateTimeFormatter

private val Warn = Color(0xFFB4441F)
private val dayFmt = DateTimeFormatter.ofPattern("d MMM")

/**
 * Subscriptions the household pays (found from repeated charges, mandates, trial and price mail)
 * and every autopay mandate on the member's accounts. A tap says "still using it" or "cancelling";
 * a shared one shows who each charge is split with.
 */
@Composable
fun SubscriptionsScreen(vm: MainViewModel) {
    val list by vm.subs.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    LaunchedEffect(Unit) { vm.refreshSubs() }
    val l = list
    LazyColumn(
        Modifier.fillMaxSize(),
        contentPadding = androidx.compose.foundation.layout.PaddingValues(start = 16.dp, end = 16.dp, top = 4.dp, bottom = 80.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        if (l == null) {
            item { if (busy) LoadingLine() else EmptyState("Couldn't load this", "Check the connection and try again.", "Try again") { vm.refreshSubs() } }
            return@LazyColumn
        }
        item {
            Text(
                if (l.subscriptions.isEmpty()) "No subscriptions found yet. They show up after a few charges, a mandate SMS or a trial email."
                else "${rupees(l.monthlyPaise)} a month across ${l.subscriptions.size} subscription${if (l.subscriptions.size == 1) "" else "s"}",
                style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold,
            )
        }
        items(l.subscriptions, key = { "s${it.id}" }) { s -> SubRow(s, busy, vm) }
        item {
            Text("Autopay mandates", Modifier.padding(top = 12.dp), style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
        }
        if (l.mandates.isEmpty()) {
            item { Text("None seen yet. UPI AutoPay, e-mandate (NACH) and standing instruction messages add them here.", color = HomeColors.Muted) }
        }
        items(l.mandates, key = { "m${it.id}" }) { MandateRow(it) }
    }
}

@Composable
private fun SubRow(s: Subscription, busy: Boolean, vm: MainViewModel) {
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(s.name, Modifier.weight(1f), fontWeight = FontWeight.SemiBold)
                s.amountPaise?.let { Text("${rupees(it)} ${per(s.recurrence)}", fontWeight = FontWeight.SemiBold) }
            }
            val facts = buildList {
                s.nextCharge?.let { add("next ${day(it)}") }
                if (s.yearPaise > 0) add("${rupees(s.yearPaise)} in the last year")
                s.mandate?.let { add(kindLabel(it)) }
                if (s.member.isNotBlank()) add(s.member)
            }
            if (facts.isNotEmpty()) Text(facts.joinToString(" · "), style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
            s.trialEndsOn?.let { Text("Free trial ends ${day(it)}", color = Warn, style = MaterialTheme.typography.bodySmall) }
            s.newPricePaise?.let { Text("Going up to ${rupees(it)} from ${s.newPriceFrom?.let(::day) ?: "soon"}", color = Warn, style = MaterialTheme.typography.bodySmall) }
            val split = s.splitWith.joinToString(", ").ifBlank { s.splitGroup ?: "" }
            if (split.isNotBlank()) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text("Each charge split with $split", Modifier.weight(1f), style = MaterialTheme.typography.bodySmall)
                    TextButton(onClick = { vm.stopSubSplit(s.id) }, enabled = !busy) { Text("Stop") }
                }
            }
            when (s.verdict) {
                "cancel" -> Text("You said you'd cancel it. I'll flag any charge after that.", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
                else -> Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    if (s.verdict == null) OutlinedButton(onClick = { vm.setSubVerdict(s.id, "using") }, enabled = !busy) { Text("Still using") }
                    OutlinedButton(onClick = { vm.setSubVerdict(s.id, "cancel") }, enabled = !busy) { Text("Cancelling") }
                }
            }
        }
    }
}

@Composable
private fun MandateRow(m: Mandate) {
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(m.payee, Modifier.weight(1f), fontWeight = FontWeight.SemiBold)
                m.amountPaise?.let { Text(rupees(it)) }
            }
            val facts = buildList {
                add(kindLabel(m.kind))
                m.account?.takeIf { it.isNotBlank() }?.let { add(it) }
                m.lastChargedOn?.let { add("last ${day(it)}") }
                if (m.status != "active") add(m.status)
            }
            Text(facts.joinToString(" · "), style = MaterialTheme.typography.bodySmall,
                color = if (m.status == "active") HomeColors.Muted else Warn)
        }
    }
}

private fun per(recurrence: String) = if (recurrence == "yearly") "a year" else "a month"

private fun kindLabel(kind: String) = when (kind) {
    "upi_autopay" -> "UPI AutoPay"
    "emandate" -> "e-mandate"
    "standing_instruction" -> "standing instruction"
    "card" -> "card autopay"
    else -> "autopay"
}

private fun day(iso: String): String = runCatching { LocalDate.parse(iso.take(10)).format(dayFmt) }.getOrDefault(iso)
