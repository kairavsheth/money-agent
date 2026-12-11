package money.agent.app.ui

import android.Manifest
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.CircularProgressIndicator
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
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import money.agent.app.people.ContactBook
import money.agent.core.api.Answer
import money.agent.core.api.CardAsk
import money.agent.core.api.CardReply
import money.agent.core.api.CardStep
import money.agent.core.api.CardTxn

/**
 * A payment card the server describes ([CardAsk]): likely whole answers first ("Groceries ·
 * Household"), each naming everything it files; "Something else" or anything a tap leaves open is
 * asked one question at a time on the same card, and anything the history is sure of is filled
 * without asking. What's settled shows above the question; tapping it asks that again. Words work
 * at every step and keep what was tapped.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun AskCardView(
    tag: String,
    at: String?,
    txn: CardTxn,
    ask: CardAsk,
    busy: Boolean,
    allCategories: List<String>,
    onFile: (Answer, String) -> Unit,
    onReply: (String, Map<String, String>?, (CardReply) -> Unit) -> Unit,
    onReject: (() -> Unit)?,
    onOpenTxn: (() -> Unit)?,
    /** The card's ⋮ menu (Why?, Not useful, snooze), when it is a Home card. */
    menu: (@Composable () -> Unit)? = null,
) {
    var fills by remember(txn) { mutableStateOf(ask.filled) }
    // Asking one question at a time (else the whole-answer chips show).
    var stepping by remember(txn) { mutableStateOf(ask.chips.isEmpty()) }
    // A question the server asked after words ("Which Rohan?").
    var asked by remember(txn) { mutableStateOf<CardStep?>(null) }
    var picked by remember(txn) { mutableStateOf(setOf<String>()) }
    var more by remember(txn) { mutableStateOf(false) }
    // A group's people left out of the split, and an uneven split's amounts (rupees as typed).
    var leftOut by remember(txn) { mutableStateOf(setOf<String>()) }
    var uneven by remember(txn) { mutableStateOf(false) }
    var amounts by remember(txn) { mutableStateOf(mapOf<String, String>()) }

    fun label(slot: String, v: String): String? = when (slot) {
        CardAsk.CATEGORY -> shortCategory(v)
        CardAsk.FOR -> when (v) {
            "me" -> "Just me"
            "family" -> "Household"
            "shared" -> "Split"
            else -> txn.forOptions.firstOrNull { it.key == v }?.label
        }
        CardAsk.SPLIT -> v.split("|").mapNotNull { k ->
            when {
                k.startsWith("person:") -> k.removePrefix("person:")
                k.startsWith("group:") -> txn.splitOptions.firstOrNull { it.key == k }?.label?.substringBefore(" (")?.let { "in $it" } ?: "a group"
                else -> null
            }
        }.joinToString(", ").ifEmpty { null }?.let { if (it.startsWith("in ")) it else "with $it" }
        CardAsk.CONTEXT -> if (v == "none") null else txn.contexts.firstOrNull { it.key == v }?.label
        else -> null
    }
    val crumbs = ask.slots.mapNotNull { s -> fills[s]?.let { v -> label(s, v)?.let { s to it } } }

    fun file(f: Map<String, String>) {
        val said = ask.slots.mapNotNull { s -> f[s]?.let { label(s, it) } }.joinToString(" · ")
        onFile(txn.answerFor(f), if (said.isEmpty()) "Filed" else "Filed as $said")
    }
    fun take(add: Map<String, String>) {
        val (next, step) = ask.next(fills + add)
        fills = next
        asked = null
        picked = emptySet()
        more = false
        leftOut = emptySet(); uneven = false; amounts = emptyMap()
        stepping = true
        if (step == null) file(next)
    }
    fun reopen(slot: String) {
        // Ask this slot again, and everything after it.
        val i = ask.slots.indexOf(slot)
        fills = fills.filterKeys { ask.slots.indexOf(it) in 0 until i }
        asked = null
        picked = emptySet()
        more = false
        stepping = true
    }
    val step: CardStep? = asked ?: if (stepping) ask.next(fills).second else null

    Card(shape = RoundedCornerShape(20.dp), colors = CardDefaults.cardColors(containerColor = Color.White), modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(tag.uppercase(), style = MaterialTheme.typography.labelSmall, color = HomeColors.Accent, fontWeight = FontWeight.SemiBold, modifier = Modifier.weight(1f))
                ago(at ?: txn.at)?.let { Text(it, style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted) }
                menu?.invoke()
            }
            TxnHeader(txn, onOpenTxn)

            if (stepping && crumbs.isNotEmpty()) {
                FlowRow(horizontalArrangement = Arrangement.spacedBy(6.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
                    crumbs.forEach { (slot, text) ->
                        Surface(shape = RoundedCornerShape(12.dp), color = HomeColors.AccentSoft, modifier = Modifier.clickable(enabled = !busy) { reopen(slot) }) {
                            Text("$text  ✎", Modifier.padding(horizontal = 10.dp, vertical = 5.dp), style = MaterialTheme.typography.labelLarge, color = HomeColors.Ink)
                        }
                    }
                }
            }

            Text(step?.question ?: ask.question, style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
            ask.note?.takeIf { step == null && it.isNotBlank() }?.let {
                Text(it, style = MaterialTheme.typography.bodySmall, color = HomeColors.Ink)
            }

            FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                when {
                    step == null -> {
                        ask.chips.forEach { c -> ChipButton(c.label, c.primary, !busy) { take(c.fills) } }
                        ChipButton("Something else", false, !busy) {
                            fills = emptyMap(); stepping = true
                        }
                    }
                    step.multi -> {
                        val shown = step.chips + if (more) step.more else emptyList()
                        shown.forEach { c ->
                            val keys = c.fills[step.slot].orEmpty().split("|").filter { it.isNotEmpty() }.toSet()
                            val on = keys.isNotEmpty() && picked.containsAll(keys)
                            FilterChip(selected = on, enabled = !busy, onClick = {
                                picked = when {
                                    on -> picked - keys
                                    // One group at a time; people add up.
                                    keys.any { it.startsWith("group:") } -> picked.filterNot { it.startsWith("group:") }.toSet() + keys
                                    else -> picked + keys
                                }
                            }, label = { Text(c.label) })
                        }
                        picked.filter { k -> shown.none { c -> c.fills[step.slot].orEmpty().split("|").contains(k) } }.forEach { k ->
                            FilterChip(selected = true, enabled = !busy, onClick = { picked = picked - k }, label = { Text(k.removePrefix("person:")) })
                        }
                    }
                    else -> {
                        val shown = step.chips + if (more) step.more else emptyList()
                        shown.forEach { c -> ChipButton(c.label, c.primary, !busy) { take(c.fills) } }
                    }
                }
                if (step != null && step.more.isNotEmpty() && !more) {
                    TextButton(onClick = { more = true }, enabled = !busy) { Text("Other…", color = HomeColors.Accent) }
                }
                if (busy) CircularProgressIndicator(Modifier.size(20.dp), strokeWidth = 2.dp)
            }
            if (step != null && step.search && more) {
                CategoryFinder(allCategories, txn.isSpend) { name -> take(mapOf(CardAsk.CATEGORY to name)) }
            }
            if (step != null && step.slot == CardAsk.SPLIT) {
                // A picked group: its people, all in unless tapped out.
                val group = picked.firstOrNull { it.startsWith("group:") }
                val groupPeople = group?.let { g -> (step.chips + step.more).firstOrNull { c -> c.fills[step.slot].orEmpty().split("|").contains(g) }?.people }.orEmpty()
                if (groupPeople.isNotEmpty()) {
                    Text("Who's in it", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
                    FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                        groupPeople.forEach { n ->
                            val inIt = n !in leftOut
                            FilterChip(selected = inIt, enabled = !busy, onClick = { leftOut = if (inIt) leftOut + n else leftOut - n }, label = { Text(n) })
                        }
                    }
                }
                PeopleFinder(enabled = !busy) { name -> picked = picked + "person:$name" }
                if (step.multi) {
                    val names = (groupPeople.filter { it !in leftOut } + picked.filter { it.startsWith("person:") }.map { it.removePrefix("person:") }).distinct()
                    if (names.isNotEmpty()) {
                        Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                            FilterChip(selected = !uneven, enabled = !busy, onClick = { uneven = false }, label = { Text("Evenly") })
                            FilterChip(selected = uneven, enabled = !busy, onClick = { uneven = true }, label = { Text("By amount") })
                        }
                    }
                    fun paise(s: String?): Long? = s?.trim()?.replace(",", "")?.takeIf { it.isNotEmpty() }?.toBigDecimalOrNull()?.movePointRight(2)?.toLong()
                    val others = names.sumOf { paise(amounts[it]) ?: 0L }
                    val mine = txn.amountPaise - others
                    if (uneven && names.isNotEmpty()) {
                        names.forEach { n ->
                            OutlinedTextField(
                                value = amounts[n].orEmpty(), onValueChange = { v -> amounts = amounts + (n to v.filter { it.isDigit() || it == '.' }) },
                                singleLine = true, enabled = !busy, label = { Text("$n’s share, ₹") }, modifier = Modifier.fillMaxWidth(),
                                keyboardOptions = androidx.compose.foundation.text.KeyboardOptions(keyboardType = androidx.compose.ui.text.input.KeyboardType.Decimal),
                            )
                        }
                        Text(
                            if (mine >= 0) "Your share: ${rupees(mine)}" else "That's ${rupees(-mine)} more than the payment",
                            style = MaterialTheme.typography.bodyMedium,
                            color = if (mine >= 0) HomeColors.Ink else MaterialTheme.colorScheme.error,
                        )
                    }
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        val ok = !uneven || (mine >= 0 && names.all { paise(amounts[it]) != null })
                        ChipButton(if (picked.isNotEmpty()) "Split" else "Split, I'll say who later", true, !busy && ok) {
                            // Part of a group: the group plus the people in it, so the rest are left out.
                            val keys = picked.toMutableSet()
                            if (group != null && leftOut.isNotEmpty()) groupPeople.filter { it !in leftOut }.forEach { keys += "person:$it" }
                            val add = mutableMapOf(CardAsk.SPLIT to if (keys.isEmpty()) "none" else keys.sorted().joinToString("|"))
                            if (uneven && names.isNotEmpty()) {
                                add[CardAsk.SHARES] = (listOf("me:$mine") + names.map { "$it:${paise(amounts[it]) ?: 0}" }).joinToString("|")
                            }
                            take(add)
                        }
                    }
                }
            }

            ReplyBox(
                hint = when (step?.slot) {
                    CardAsk.SPLIT -> "Or say who: “Rohan and Priya”"
                    CardAsk.CATEGORY -> "Or say what it was"
                    else -> if (txn.isSpend) "Or say it: “groceries, split with Rohan”" else "Or say what it was"
                },
                enabled = !busy,
                onSend = { said ->
                    val text = if (step?.slot == CardAsk.SPLIT && !said.contains("split", ignoreCase = true)) "split with $said" else said
                    onReply(text, fills) { r ->
                        r.fills?.let { fills = it }
                        asked = r.next
                        picked = emptySet()
                        more = false
                        stepping = true
                    }
                },
            )
            if (onReject != null) {
                TextButton(onClick = onReject, enabled = !busy) { Text("Not a payment", color = HomeColors.Muted) }
            }
        }
    }
}

@Composable
private fun ChipButton(label: String, primary: Boolean, enabled: Boolean, onClick: () -> Unit) {
    if (primary) {
        Button(onClick = onClick, enabled = enabled, colors = ButtonDefaults.buttonColors(containerColor = HomeColors.Ink)) { Text(label) }
    } else {
        OutlinedButton(onClick = onClick, enabled = enabled, border = BorderStroke(1.dp, HomeColors.Line)) { Text(label, color = HomeColors.Ink) }
    }
}

/** Search every category, for when none offered fits. */
@Composable
fun CategoryFinder(all: List<String>, spend: Boolean, onPick: (String) -> Unit) {
    var q by remember { mutableStateOf("") }
    OutlinedTextField(value = q, onValueChange = { q = it }, singleLine = true, placeholder = { Text("Search all categories") }, modifier = Modifier.fillMaxWidth())
    if (q.isNotBlank()) {
        val root = if (spend) "Expenses:" else "Income:"
        // Never the ledger's holding accounts (Uncategorized, Splitwise's).
        all.filter { it.startsWith(root) && !it.endsWith(":Uncategorized") && !it.startsWith("Expenses:Splitwise") && it.contains(q.trim(), ignoreCase = true) }.take(6).forEach { c ->
            Text(shortCategory(c), Modifier.fillMaxWidth().clickable { onPick(c) }.padding(vertical = 10.dp), style = MaterialTheme.typography.bodyLarge)
        }
    }
}

/**
 * Search the phone's contacts by name or nickname to add someone to the split. Asks for contacts
 * access the first time; a name nobody has can still be added as typed.
 */
@Composable
private fun PeopleFinder(enabled: Boolean, onPick: (String) -> Unit) {
    val context = LocalContext.current
    var q by remember { mutableStateOf("") }
    var permitted by remember { mutableStateOf(ContactBook.permitted(context)) }
    var people by remember { mutableStateOf<List<ContactBook.Person>>(emptyList()) }
    val ask = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { ok -> permitted = ok }
    LaunchedEffect(permitted) {
        if (permitted) people = withContext(Dispatchers.IO) { ContactBook.read(context.applicationContext) }
    }
    OutlinedTextField(
        value = q, onValueChange = { q = it }, singleLine = true, enabled = enabled,
        placeholder = { Text("Find someone in your contacts") }, modifier = Modifier.fillMaxWidth(),
    )
    if (!permitted) {
        TextButton(onClick = { ask.launch(Manifest.permission.READ_CONTACTS) }) { Text("Allow contacts to find people", color = HomeColors.Accent) }
    }
    if (q.isNotBlank()) {
        val hits = ContactBook.search(people, q)
        Column {
            hits.forEach { p ->
                val nick = p.nicknames.firstOrNull { it.startsWith(q.trim(), ignoreCase = true) }
                Text(
                    p.name + (nick?.let { " ($it)" } ?: ""),
                    Modifier.fillMaxWidth().clickable { onPick(p.name); q = "" }.padding(vertical = 10.dp),
                    style = MaterialTheme.typography.bodyLarge,
                )
            }
            if (hits.none { it.name.equals(q.trim(), ignoreCase = true) }) {
                Text(
                    "Add “${q.trim()}”",
                    Modifier.fillMaxWidth().clickable { onPick(q.trim()); q = "" }.padding(vertical = 10.dp),
                    color = HomeColors.Accent,
                )
            }
        }
    }
}
