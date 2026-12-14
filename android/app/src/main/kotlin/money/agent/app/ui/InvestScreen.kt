package money.agent.app.ui

import androidx.compose.foundation.layout.fillMaxSize
import android.content.Intent
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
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
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import money.agent.core.api.GuessedInstrument
import money.agent.core.api.Holding
import money.agent.core.api.InvestOverview
import money.agent.core.api.RuleCitation
import money.agent.core.api.RuleDraft
import java.time.LocalDate
import java.time.format.DateTimeFormatter

private val Warn = Color(0xFFB4441F)
private val Good = Color(0xFF2E7D4F)
private val dateFmt = DateTimeFormatter.ofPattern("d MMM yyyy")

/**
 * The member's own investments (holdings at FIFO cost and latest price, cash with each broker), this
 * year's capital gains and advance tax from the tax engine, the filing pack, and for the admin the tax
 * rules that wait on their approval. A rule is approved only by the admin's own tap here, each with
 * the law it is read from.
 */
@Composable
fun InvestScreen(vm: MainViewModel) {
    val o by vm.invest.collectAsStateWithLifecycle()
    val rules by vm.taxRules.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    val income by vm.income.collectAsStateWithLifecycle()
    val context = LocalContext.current
    LaunchedEffect(Unit) { vm.refreshInvest() }
    val ov = o
    LazyColumn(
        Modifier.fillMaxSize(),
        contentPadding = androidx.compose.foundation.layout.PaddingValues(start = 16.dp, end = 16.dp, top = 4.dp, bottom = 80.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        if (ov == null) {
            item { if (busy) LoadingLine() else EmptyState("Couldn't load this", "Check the connection and try again.", "Try again") { vm.refreshInvest() } }
            return@LazyColumn
        }
        item { Summary(ov) }
        item {
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalAlignment = Alignment.CenterVertically) {
                Text(if (ov.taxEnabled) "Tax for FY ${ov.fy}" else "Sales in FY ${ov.fy}", Modifier.weight(1f), style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
                // This year offers last year (the one being filed); any other year offers this year back.
                if (ov.fy != ov.currentFy) {
                    TextButton(onClick = { vm.refreshInvest() }, enabled = !busy) { Text("This year") }
                } else if (ov.previousFy.isNotBlank()) {
                    TextButton(onClick = { vm.refreshInvest(ov.previousFy) }, enabled = !busy) { Text("FY ${ov.previousFy}") }
                }
            }
        }
        item { Gains(ov) }
        if (ov.taxEnabled && (ov.advanceTax.blocked != null || ov.advanceTax.instalments.isNotEmpty())) item { Advance(ov) }
        if (ov.gains.sales > 0) item {
            OutlinedButton(onClick = {
                vm.filingPack(ov.fy) { csv ->
                    val send = Intent(Intent.ACTION_SEND).setType("text/csv")
                        .putExtra(Intent.EXTRA_SUBJECT, "Capital gains FY ${ov.fy}").putExtra(Intent.EXTRA_TEXT, csv)
                    context.startActivity(Intent.createChooser(send, "Share the capital-gains schedule"))
                }
            }, enabled = !busy) { Text(if (ov.taxEnabled) "Share filing pack (CSV)" else "Share sales for your CA (CSV)") }
        }
        if (ov.taxEnabled && ov.guessed.isNotEmpty()) {
            item { Header("Check these facts", "Tax on these is held back until you confirm what kind of fund or share each is.") }
            items(ov.guessed, key = { "g${it.isin}" }) { GuessedRow(it, busy) { vm.confirmInstrument(it.isin) } }
        }
        val drafts = rules?.drafts.orEmpty()
        if (!ov.taxEnabled) {
            // Tax calculations are switched off: only the inputs a CA needs are shown.
        } else if (ov.rules.canApprove && drafts.isNotEmpty()) {
            item {
                Header("Tax rules to approve",
                    "${ov.rules.approved} approved, ${drafts.size} waiting. Each needs the passage of the law it comes from; nothing is approved without your tap.")
            }
            items(drafts, key = { "r${it.id}" }) { RuleCard(it, busy, vm) }
        } else if (!ov.rules.canApprove && ov.rules.approved == 0) {
            item { Text("Tax figures wait for the household admin to approve the tax rules.", color = HomeColors.Muted, style = MaterialTheme.typography.bodySmall) }
        }
        income?.let { inc -> incomeItems(inc, busy, vm) }
        item { Header("Holdings", if (ov.holdings.isEmpty()) "None yet. Contract notes and CAS statements from email add them." else null) }
        items(ov.holdings, key = { "h${it.instrumentId}:${it.pool}" }) { HoldingRow(it) }
        if (ov.brokerCash.isNotEmpty()) {
            item { Header("Cash with brokers", null) }
            items(ov.brokerCash, key = { "b${it.broker}${it.account}" }) { b ->
                Row(Modifier.fillMaxWidth()) {
                    Text(b.broker.replaceFirstChar { it.uppercase() }, Modifier.weight(1f))
                    Text(rupees(b.balancePaise), fontWeight = FontWeight.SemiBold)
                }
            }
        }
        item { Text(" ") }
    }
}

/** SIPs, the year's dividends, IPO money and the AIS check (all found from mail, SMS and statements). */
private fun androidx.compose.foundation.lazy.LazyListScope.incomeItems(inc: money.agent.core.api.InvestIncome, busy: Boolean, vm: MainViewModel) {
    val a = inc.ais
    if (a.imported) {
        item {
            Header("AIS for FY ${a.fy}", if (a.open > 0) "${a.open} figure${if (a.open == 1) "" else "s"} differ from your books. Say which is right; the filing pack follows it."
                else "Every figure checked matches your books, or you've said which side is right.")
        }
        items(a.checks, key = { "ais${it.id}" }) { c ->
            Tile {
                Text(listOfNotNull(c.what.replaceFirstChar { it.uppercase() }, c.source).joinToString(" · "), fontWeight = FontWeight.SemiBold)
                Text("AIS ${rupees(c.aisPaise)} · your books ${rupees(c.oursPaise)}",
                    color = if (c.status == "mismatch") Warn else HomeColors.Muted, style = MaterialTheme.typography.bodySmall)
                when (c.status) {
                    "mismatch" -> Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        OutlinedButton(onClick = { vm.answerAis(c.id, "ais") }, enabled = !busy) { Text("AIS is right") }
                        OutlinedButton(onClick = { vm.answerAis(c.id, "ours") }, enabled = !busy) { Text("My books are right") }
                    }
                    "ais_right" -> Text("You said the AIS is right", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
                    "ours_right" -> Text("You said your books are right: give feedback on the AIS on the tax portal",
                        style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
                }
            }
        }
    }
    val active = inc.sips.filter { it.status == "active" }
    if (inc.sips.isNotEmpty()) {
        item { Header("SIPs", if (active.isNotEmpty()) "${rupees(inc.sipMonthlyPaise)} a month across ${active.size}" else null) }
        items(inc.sips, key = { "sip${it.id}" }) { s ->
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                Column(Modifier.weight(1f)) {
                    Text(s.scheme, style = MaterialTheme.typography.bodyMedium)
                    val bits = listOfNotNull(
                        s.dayOfMonth?.let { "on the ${ordinal(it)}" },
                        if (s.status == "stopped") "stopped" else null,
                        s.lastPaidOn?.let { "last paid ${day(it)}" },
                        if (s.missed > 0) "${s.missed} missed this year" else null,
                    )
                    Text(bits.joinToString(" · "), style = MaterialTheme.typography.bodySmall,
                        color = if (s.missed > 0) Warn else HomeColors.Muted)
                }
                s.amountPaise?.let { Text(rupees(it), fontWeight = FontWeight.SemiBold) }
                if (s.status == "active") TextButton(onClick = { vm.stopSip(s.id) }, enabled = !busy) { Text("Stopped") }
            }
        }
    }
    if (inc.dividends.isNotEmpty()) {
        item { Header("Dividends in FY ${inc.fy}", "${rupees(inc.dividendGrossPaise)} received" +
            if (inc.dividendTdsPaise > 0) ", ${rupees(inc.dividendTdsPaise)} TDS" else "") }
        items(inc.dividends, key = { "div${it.id}" }) { d ->
            Row(Modifier.fillMaxWidth()) {
                Column(Modifier.weight(1f)) {
                    Text(d.company, style = MaterialTheme.typography.bodyMedium)
                    Text(listOfNotNull(when (d.status) {
                        "received" -> "received"
                        "expected" -> "expected"
                        "missing" -> "hasn't arrived"
                        "asked" -> "waiting for your answer"
                        else -> "not yours"
                    }, d.payDate?.let { day(it) }).joinToString(" · "), style = MaterialTheme.typography.bodySmall,
                        color = if (d.status == "missing") Warn else HomeColors.Muted)
                }
                (d.netPaise ?: d.grossPaise)?.let { Text(rupees(it), fontWeight = FontWeight.SemiBold) }
            }
        }
    }
    if (inc.ipos.isNotEmpty()) {
        item { Header("IPOs", null) }
        items(inc.ipos, key = { "ipo${it.id}" }) { i ->
            Row(Modifier.fillMaxWidth()) {
                Column(Modifier.weight(1f)) {
                    Text(i.company, style = MaterialTheme.typography.bodyMedium)
                    Text(when (i.status) {
                        "allotted" -> "allotted${i.shares?.let { " $it shares" } ?: ""}"
                        "not_allotted" -> "not allotted"
                        "released" -> "money released"
                        "withdrawn" -> "withdrawn"
                        else -> "applied ${day(i.appliedOn)}"
                    } + if (i.stillBlocked) " · money still blocked" else "", style = MaterialTheme.typography.bodySmall,
                        color = if (i.stillBlocked && i.status != "applied") Warn else HomeColors.Muted)
                }
                (i.debitedPaise ?: i.blockedPaise)?.let { Text(rupees(it), fontWeight = FontWeight.SemiBold) }
            }
        }
    }
}

private fun ordinal(n: Int) = "$n" + when {
    n in 11..13 -> "th"
    n % 10 == 1 -> "st"
    n % 10 == 2 -> "nd"
    n % 10 == 3 -> "rd"
    else -> "th"
}

@Composable
private fun Header(title: String, note: String?) {
    Column(Modifier.padding(top = 10.dp)) {
        Text(title, style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
        note?.let { Text(it, style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted) }
    }
}

@Composable
private fun Tile(content: @Composable () -> Unit) {
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) { content() }
    }
}

@Composable
private fun Summary(o: InvestOverview) = Tile {
    if (o.holdings.isEmpty()) {
        Text("No investments yet", fontWeight = FontWeight.SemiBold)
        return@Tile
    }
    Text(rupees(o.valuePaise), style = MaterialTheme.typography.headlineSmall, fontWeight = FontWeight.SemiBold)
    Text("${signed(o.gainPaise)} on ${rupees(o.costPaise - unpricedCost(o))} invested",
        color = if (o.gainPaise >= 0) Good else Warn, style = MaterialTheme.typography.bodyMedium)
    if (o.unpriced > 0) {
        Text("${o.unpriced} holding${if (o.unpriced == 1) " has" else "s have"} no price yet (cost ${rupees(unpricedCost(o))}), left out above.",
            style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
    }
}

private fun unpricedCost(o: InvestOverview) = o.holdings.filter { it.valuePaise == null }.sumOf { it.costPaise }

@Composable
private fun Gains(o: InvestOverview) = Tile {
    val g = o.gains
    if (g.sales == 0) {
        Text(if (o.taxEnabled) "No sales this year, so no capital-gains tax." else "No sales this year.", color = HomeColors.Muted)
        return@Tile
    }
    Text("${g.sales} sale${if (g.sales == 1) "" else "s"}", fontWeight = FontWeight.SemiBold)
    if (!g.complete && o.taxEnabled) {
        Text("The tax can't be worked out yet:", color = Warn, style = MaterialTheme.typography.bodySmall)
        g.blocked.map { it.reason.removePrefix("blocked: ") }.distinct().take(3).forEach {
            Text("• $it", style = MaterialTheme.typography.bodySmall)
        }
        return@Tile
    }
    g.buckets.forEach { b ->
        Row(Modifier.fillMaxWidth()) {
            Text(if (o.taxEnabled) "${if (b.term == "long") "Long-term" else "Short-term"} ${b.rate?.let { "at ${pct(it)}" } ?: "(slab)"}"
                else if (b.term == "long") "Long-term gain" else "Short-term gain",
                Modifier.weight(1f), style = MaterialTheme.typography.bodyMedium)
            Text(signed(b.netPaise), style = MaterialTheme.typography.bodyMedium)
        }
    }
    if (o.taxEnabled && g.exemptionUsedPaise > 0) {
        Text("${rupees(g.exemptionUsedPaise)} of the ${rupees(g.exemptionLimitPaise)} exemption used",
            style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
    }
    if (o.taxEnabled) Row(Modifier.fillMaxWidth()) {
        Text("Tax with cess", Modifier.weight(1f), fontWeight = FontWeight.SemiBold)
        Text(rupees(g.totalTaxPaise ?: 0), fontWeight = FontWeight.SemiBold)
    }
    g.warnings.filterNot { it.startsWith("incomplete") }.forEach {
        Text(it.replaceFirstChar { c -> c.uppercase() }, style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
    }
}

@Composable
private fun Advance(o: InvestOverview) = Tile {
    val a = o.advanceTax
    Text("Advance tax", fontWeight = FontWeight.SemiBold)
    a.blocked?.let {
        Text(it, style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
        return@Tile
    }
    a.next?.let { Text("${it.cumulativePct}% of the year's tax is due by ${day(it.due)}") }
    Text(
        when {
            a.taxSoFarPaise != null -> "Tax on gains so far: ${rupees(a.taxSoFarPaise!!)}. Salary and other income aren't counted here."
            o.gains.sales > 0 && !o.gains.complete -> "The tax on this year's gains isn't known yet (see above)."
            else -> "No capital-gains tax so far this year."
        },
        style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted,
    )
}

@Composable
private fun GuessedRow(g: GuessedInstrument, busy: Boolean, confirm: () -> Unit) = Tile {
    Text(g.name, fontWeight = FontWeight.SemiBold)
    Text(listOf(assetLabel(g.assetClass), if (g.listed) "listed" else "not listed", if (g.sttPaid) "STT paid" else "no STT").joinToString(" · "),
        style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        OutlinedButton(onClick = confirm, enabled = !busy) { Text("That's right") }
    }
    Text("If it's wrong, leave it: its sales stay out of the tax figures until it's corrected.",
        style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
}

@Composable
private fun HoldingRow(h: Holding) = Tile {
    Row(verticalAlignment = Alignment.CenterVertically) {
        Text(h.name, Modifier.weight(1f), fontWeight = FontWeight.SemiBold, maxLines = 2)
        Text(rupees(h.valuePaise ?: h.costPaise), fontWeight = FontWeight.SemiBold)
    }
    val facts = buildList {
        add("${h.units} units")
        add("cost ${rupees(h.costPaise)}")
        h.priceOn?.let { add("price on ${day(it)}") }
    }
    Text(facts.joinToString(" · "), style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
    h.gainPaise?.let { Text(signed(it), style = MaterialTheme.typography.bodySmall, color = if (it >= 0) Good else Warn) }
        ?: Text("No price yet", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
}

@Composable
private fun RuleCard(r: RuleDraft, busy: Boolean, vm: MainViewModel) {
    var citing by remember { mutableStateOf(false) }
    var confirming by remember { mutableStateOf(false) }
    Tile {
        Text(r.description.ifBlank { r.key }, fontWeight = FontWeight.SemiBold)
        Text("${r.key} · from ${day(r.from)}${r.until?.let { " until ${day(it)}" } ?: ""}",
            style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
        Text(r.value.toString(), style = MaterialTheme.typography.bodySmall)
        if (r.cited) {
            Text("${r.source.title}${r.source.ref?.let { ", $it" } ?: ""}: “${r.source.quote.orEmpty().take(300)}”",
                style = MaterialTheme.typography.bodySmall)
        } else {
            Text("Not cited yet: ${r.source.title.ifBlank { "no source" }}", style = MaterialTheme.typography.bodySmall, color = Warn)
        }
        r.replaces.forEach { Text("Replaces the approved ${it.value} for ${it.effective}", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted) }
        if (r.alternatives.isNotEmpty()) {
            Text("Another draft covers the same dates; approve the one the law says and set the other aside.",
                style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
        }
        val g = r.golden
        Text(
            if (g.failed.isEmpty()) "Tests: ${g.passed} pass${if (g.notRun > 0) ", ${g.notRun} need other rules first" else ""}"
            else "Tests fail with it: ${g.failed.joinToString()}",
            style = MaterialTheme.typography.bodySmall, color = if (g.failed.isEmpty()) Good else Warn,
        )
        r.impact.forEach { i -> Text(impactLine(i), style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted) }
        Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            if (r.cited) {
                Button(onClick = { confirming = true }, enabled = !busy && g.failed.isEmpty()) { Text("Approve") }
            } else {
                Button(onClick = { citing = true }, enabled = !busy && g.failed.isEmpty()) { Text("Cite and approve") }
            }
            OutlinedButton(onClick = { vm.rejectRule(r.id) }, enabled = !busy) { Text("Set aside") }
        }
    }
    if (confirming) {
        AlertDialog(
            onDismissRequest = { confirming = false },
            title = { Text("Approve this rule?") },
            text = { Text("Tax figures will use it from ${day(r.from)}. An approved rule can only be replaced by a newer one, never edited.") },
            confirmButton = { TextButton(onClick = { confirming = false; vm.approveRule(r.id, null) }) { Text("Approve") } },
            dismissButton = { TextButton(onClick = { confirming = false }) { Text("Cancel") } },
        )
    }
    if (citing) CiteDialog(r, onDismiss = { citing = false }) { c -> citing = false; vm.approveRule(r.id, c) }
}

@Composable
private fun CiteDialog(r: RuleDraft, onDismiss: () -> Unit, onApprove: (RuleCitation) -> Unit) {
    var title by remember { mutableStateOf("Income-tax Act, 1961") }
    var ref by remember { mutableStateOf("") }
    var url by remember { mutableStateOf("") }
    var passage by remember { mutableStateOf("") }
    val ok = title.isNotBlank() && ref.isNotBlank() && passage.trim().length >= 20
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("Where does this come from?") },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
                Text("Paste the exact words of the law that give ${r.key}. They are kept with the rule as its proof.",
                    style = MaterialTheme.typography.bodySmall)
                OutlinedTextField(title, { title = it }, label = { Text("Act, notification or circular") }, singleLine = true)
                OutlinedTextField(ref, { ref = it }, label = { Text("Section, e.g. s.112A(1)") }, singleLine = true)
                OutlinedTextField(url, { url = it }, label = { Text("Link (optional)") }, singleLine = true)
                OutlinedTextField(passage, { passage = it }, label = { Text("The passage") }, modifier = Modifier.heightIn(min = 120.dp))
            }
        },
        confirmButton = {
            TextButton(onClick = { onApprove(RuleCitation(title = title.trim(), ref = ref.trim(), url = url.trim(), passage = passage.trim())) }, enabled = ok) {
                Text("Approve")
            }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

private fun impactLine(i: money.agent.core.api.RuleImpact): String {
    fun fig(p: Long?, done: Boolean) = if (!done) "can't be worked out" else rupees(p ?: 0)
    return "Your FY ${i.fy} tax (${i.sales} sale${if (i.sales == 1) "" else "s"}): ${fig(i.nowPaise, i.nowComplete)} now, ${fig(i.withPaise, i.withComplete)} with this rule"
}

private fun assetLabel(c: String) = when (c) {
    "equity_share" -> "share"
    "equity_mf" -> "equity fund"
    "debt_mf" -> "debt fund"
    "etf" -> "ETF"
    else -> c.replace('_', ' ')
}

private fun pct(rate: String) = rate.toBigDecimalOrNull()?.multiply(java.math.BigDecimal(100))?.stripTrailingZeros()?.toPlainString()?.plus("%") ?: rate

private fun signed(p: Long) = (if (p >= 0) "+" else "−") + rupees(kotlin.math.abs(p))

private fun day(iso: String): String = runCatching { LocalDate.parse(iso.take(10)).format(dateFmt) }.getOrDefault(iso)
