package money.agent.app.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyRow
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
import money.agent.core.api.ClaimInput
import money.agent.core.api.EmergencyInput
import money.agent.core.api.EmergencyItem
import money.agent.core.api.FamilyMember
import money.agent.core.api.RelationChoice
import money.agent.core.api.MedicalClaim
import money.agent.core.api.MemberName
import java.time.LocalDate
import java.time.format.DateTimeFormatter

private val claimDay = DateTimeFormatter.ofPattern("d MMM")

private val kindLabels = linkedMapOf(
    "account" to "Bank accounts", "card" to "Cards", "investment" to "Investments and FDs", "policy" to "Insurance",
    "loan" to "Loans", "locker" to "Lockers", "property" to "Property", "document" to "Documents", "contact" to "Whom to call",
    "note" to "Notes",
)

private val statusLabels = mapOf(
    "asked" to "Claim it?", "to_file" to "To file", "filed" to "Filed", "query" to "Documents asked for", "approved" to "Approved",
    "settled" to "Settled", "rejected" to "Rejected", "dropped" to "Not claimed",
)

/**
 * Family info, open to everyone in the household: medical bills and health-insurance claims (found
 * from the insurer's SMS and mail and from hospital payments, with what the insurer still owes), and
 * the emergency list: accounts, policies, lockers and papers with their nominee and where they are kept.
 */
@Composable
fun FamilyInfoScreen(vm: MainViewModel) {
    val claims by vm.claims.collectAsStateWithLifecycle()
    val em by vm.emergency.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    LaunchedEffect(Unit) { vm.refreshFamilyInfo() }
    var addingClaim by remember { mutableStateOf(false) }
    var editing by remember { mutableStateOf<EmergencyItem?>(null) }
    var adding by remember { mutableStateOf(false) }
    val family by vm.family.collectAsStateWithLifecycle()
    var placing by remember { mutableStateOf<FamilyMember?>(null) }
    LazyColumn(Modifier.padding(horizontal = 16.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
        val fam = family
        val others = fam?.members.orEmpty().filter { it.id != fam?.me }
        if (others.isNotEmpty()) {
            item { Text("Family", style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold) }
            item {
                Text("Who each one is to you, so “Dad paid” or “for Mom” in a reply or a question means the right person.",
                    style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
            }
            items(others, key = { "m${it.id}" }) { m -> RelationRow(m, fam!!.relations) { placing = m } }
        }
        item { Text("Medical claims", modifier = Modifier.padding(top = if (others.isNotEmpty()) 12.dp else 0.dp), style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold) }
        val cs = claims?.claims.orEmpty()
        if (claims == null) item { if (busy) LoadingLine() else EmptyState("Couldn't load this", "Check the connection and try again.", "Try again") { vm.refreshFamilyInfo() } }
        else if (cs.isEmpty()) item {
            Text("No claims yet. Claim messages from your insurer or TPA show up here, and larger hospital payments are asked about.", color = HomeColors.Muted)
        }
        items(cs, key = { "c${it.id}" }) { ClaimRow(it, busy, vm) }
        item {
            if (addingClaim) AddClaim(busy, onDone = { addingClaim = false }, vm = vm)
            else OutlinedButton(onClick = { addingClaim = true }, enabled = !busy) { Text("Add a claim") }
        }

        item { Text("Emergency info", style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold, modifier = Modifier.padding(top = 12.dp)) }
        item {
            Text("What the family has and where it is, for the day someone else has to deal with it. Everyone in the household sees this. No balances or full numbers.",
                style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
        }
        val list = em
        if (list != null) {
            kindLabels.forEach { (kind, label) ->
                val group = list.items.filter { it.kind == kind }
                if (group.isNotEmpty()) {
                    item(key = "h$kind") { Text(label, fontWeight = FontWeight.SemiBold, color = HomeColors.Muted) }
                    items(group, key = { "e${it.id}" }) { ItemRow(it) { editing = it } }
                }
            }
            item {
                OutlinedButton(onClick = { adding = true }, enabled = !busy) { Text("Add a locker, policy, paper or contact") }
            }
        }
    }
    placing?.let { m -> EditRelation(m, family?.relations.orEmpty(), busy, vm) { placing = null } }
    val members = em?.members.orEmpty()
    editing?.let { e -> EditItem(e, members, busy, vm) { editing = null } }
    if (adding) EditItem(null, members, busy, vm) { adding = false }
}

@Composable
private fun ClaimRow(c: MedicalClaim, busy: Boolean, vm: MainViewModel) {
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                val who = listOf(c.patient, c.hospital).filter { it.isNotBlank() }.joinToString(" · ").ifBlank { c.insurer.ifBlank { "Claim" } }
                Text(who, Modifier.weight(1f), fontWeight = FontWeight.SemiBold)
                Text(statusLabels[c.status] ?: c.status, style = MaterialTheme.typography.bodySmall)
            }
            val facts = buildList {
                if (c.insurer.isNotBlank()) add(c.insurer)
                if (c.claimRef.isNotBlank()) add("claim ${c.claimRef}")
                if (c.kind == "cashless") add("cashless")
                c.treatedOn?.let { add(day(it)) }
            }
            if (facts.isNotEmpty()) Text(facts.joinToString(" · "), style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
            val money = buildList {
                c.billPaise?.let { add("paid ${rupees(it)}") }
                c.claimedPaise?.let { add("claimed ${rupees(it)}") }
                c.approvedPaise?.let { add("approved ${rupees(it)}") }
                c.settledPaise?.let { add("received ${rupees(it)}") }
            }
            if (money.isNotEmpty()) Text(money.joinToString(" · "), style = MaterialTheme.typography.bodySmall)
            c.owedPaise?.let { Text("${rupees(it)} still owed by the insurer${c.owedBy?.let { d -> ", expected by ${day(d)}" } ?: ""}", style = MaterialTheme.typography.bodySmall, fontWeight = FontWeight.SemiBold) }
            when (c.status) {
                "asked" -> Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                    OutlinedButton(onClick = { vm.answerClaim(c.id, "claim") }, enabled = !busy) { Text("I'll claim it") }
                    TextButton(onClick = { vm.answerClaim(c.id, "cashless") }, enabled = !busy) { Text("Cashless") }
                    TextButton(onClick = { vm.answerClaim(c.id, "no") }, enabled = !busy) { Text("Not claiming") }
                }
                "to_file", "query" -> Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                    OutlinedButton(onClick = { vm.updateClaim(c.id, ClaimInput(status = "filed")) }, enabled = !busy) { Text(if (c.status == "query") "Sent the papers" else "Filed it") }
                    TextButton(onClick = { vm.updateClaim(c.id, ClaimInput(status = "dropped")) }, enabled = !busy) { Text("Not claiming") }
                }
                "filed", "approved" -> TextButton(onClick = { vm.updateClaim(c.id, ClaimInput(status = "settled")) }, enabled = !busy) { Text("Money received") }
            }
        }
    }
}

@Composable
private fun AddClaim(busy: Boolean, onDone: () -> Unit, vm: MainViewModel) {
    var ref by remember { mutableStateOf("") }
    var insurer by remember { mutableStateOf("") }
    var patient by remember { mutableStateOf("") }
    var hospital by remember { mutableStateOf("") }
    var amount by remember { mutableStateOf("") }
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            OutlinedTextField(insurer, { insurer = it }, Modifier.fillMaxWidth(), label = { Text("Insurer or TPA") }, singleLine = true)
            OutlinedTextField(ref, { ref = it }, Modifier.fillMaxWidth(), label = { Text("Claim number (blank: not filed yet)") }, singleLine = true)
            Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                OutlinedTextField(patient, { patient = it }, Modifier.weight(1f), label = { Text("Patient") }, singleLine = true)
                OutlinedTextField(hospital, { hospital = it }, Modifier.weight(1f), label = { Text("Hospital") }, singleLine = true)
            }
            OutlinedTextField(amount, { amount = it.filter(Char::isDigit) }, Modifier.fillMaxWidth(), label = { Text("Claimed ₹") },
                singleLine = true, keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number))
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedButton(onClick = {
                    vm.addClaim(ClaimInput(claimRef = ref.trim().ifBlank { null }, insurer = insurer.trim(), patient = patient.trim(),
                        hospital = hospital.trim(), kind = "reimbursement", claimedPaise = amount.toLongOrNull()?.times(100),
                        treatedOn = LocalDate.now().toString()))
                    onDone()
                }, enabled = !busy && (insurer.isNotBlank() || hospital.isNotBlank())) { Text("Add") }
                TextButton(onClick = onDone) { Text("Cancel") }
            }
        }
    }
}

@Composable
private fun ItemRow(e: EmergencyItem, onEdit: () -> Unit) {
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth(), onClick = onEdit) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(3.dp)) {
            Text(e.title + (if (e.refHint.isNotBlank()) " ••${e.refHint}" else ""), fontWeight = FontWeight.SemiBold)
            val facts = buildList {
                if (e.holder.isNotBlank()) add(e.holder)
                if (e.institution.isNotBlank() && !e.title.contains(e.institution, ignoreCase = true)) add(e.institution)
                when (e.nomineeStatus) {
                    "set" -> add("nominee ${e.nominee}")
                    "none" -> add("no nominee")
                    "not_sure" -> add("nominee not known")
                    else -> if (e.kind in setOf("account", "investment", "policy")) add("nominee?")
                }
            }
            Text(facts.joinToString(" · "), style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
            if (e.keptWhere.isNotBlank()) Text("Kept: ${e.keptWhere}", style = MaterialTheme.typography.bodySmall)
            if (e.contact.isNotBlank()) Text("Call: ${e.contact}", style = MaterialTheme.typography.bodySmall)
            if (e.notes.isNotBlank()) Text(e.notes, style = MaterialTheme.typography.bodySmall)
        }
    }
}

/** Edit one item, or add one (item null). Found items keep their kind and title. */
@Composable
private fun EditItem(item: EmergencyItem?, members: List<MemberName>, busy: Boolean, vm: MainViewModel, onDone: () -> Unit) {
    var kind by remember { mutableStateOf(item?.kind ?: "locker") }
    var title by remember { mutableStateOf(item?.title ?: "") }
    var institution by remember { mutableStateOf(item?.institution ?: "") }
    var refHint by remember { mutableStateOf(item?.refHint ?: "") }
    var holder by remember { mutableStateOf(item?.holderMemberId) }
    var nominee by remember { mutableStateOf(item?.nominee ?: "") }
    var kept by remember { mutableStateOf(item?.keptWhere ?: "") }
    var contact by remember { mutableStateOf(item?.contact ?: "") }
    var notes by remember { mutableStateOf(item?.notes ?: "") }
    val found = item?.found == true
    androidx.compose.material3.AlertDialog(
        onDismissRequest = onDone,
        title = { Text(if (item == null) "Add to emergency info" else item.title) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
                if (!found) {
                    LazyRow(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                        items(kindLabels.keys.toList()) { k -> FilterChip(selected = kind == k, onClick = { kind = k }, label = { Text(kindLabels[k] ?: k) }) }
                    }
                    OutlinedTextField(title, { title = it }, Modifier.fillMaxWidth(), label = { Text("What, like Bank locker") }, singleLine = true)
                    Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                        OutlinedTextField(institution, { institution = it }, Modifier.weight(1f), label = { Text("Bank or company") }, singleLine = true)
                        OutlinedTextField(refHint, { refHint = it.filter(Char::isLetterOrDigit).takeLast(6) }, Modifier.weight(1f),
                            label = { Text("Last digits") }, singleLine = true)
                    }
                }
                if (members.isNotEmpty()) {
                    LazyRow(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                        items(members) { m -> FilterChip(selected = holder == m.id, onClick = { holder = m.id }, label = { Text(m.name) }) }
                    }
                }
                OutlinedTextField(nominee, { nominee = it }, Modifier.fillMaxWidth(), label = { Text("Nominee") }, singleLine = true)
                OutlinedTextField(kept, { kept = it }, Modifier.fillMaxWidth(), label = { Text("Where the papers or key are") }, singleLine = true)
                OutlinedTextField(contact, { contact = it }, Modifier.fillMaxWidth(), label = { Text("Whom to call") }, singleLine = true)
                OutlinedTextField(notes, { notes = it }, Modifier.fillMaxWidth(), label = { Text("Notes") })
                if (item != null) TextButton(onClick = { vm.removeEmergency(item.id); onDone() }, enabled = !busy) {
                    Text(if (found) "Closed / not ours: hide it" else "Remove")
                }
            }
        },
        confirmButton = {
            TextButton(onClick = {
                vm.saveEmergency(item?.id, EmergencyInput(
                    kind = if (found) null else kind, title = if (found) null else title.trim(),
                    institution = if (found) null else institution, refHint = if (found) null else refHint,
                    holderMemberId = holder, nominee = nominee, keptWhere = kept, contact = contact, notes = notes,
                ))
                onDone()
            }, enabled = !busy && (found || title.isNotBlank())) { Text("Save") }
        },
        dismissButton = { TextButton(onClick = onDone) { Text("Cancel") } },
    )
}

private fun relLabel(key: String?, choices: List<RelationChoice>): String? =
    key?.takeIf { it.isNotBlank() }?.let { k -> choices.firstOrNull { it.key == k }?.label ?: k }

@Composable
private fun RelationRow(m: FamilyMember, choices: List<RelationChoice>, onEdit: () -> Unit) {
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth(), onClick = onEdit) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(3.dp)) {
            Text(m.name, fontWeight = FontWeight.SemiBold)
            val rel = relLabel(m.relation, choices)
            val line = when {
                rel == null -> "Not set. Tap to say who they are to you"
                m.setBy == "derived" -> "Probably your ${rel.lowercase()}. Tap to confirm"
                else -> "Your ${rel.lowercase()}" + (m.called?.takeIf { it.isNotBlank() }?.let { ", you call them $it" } ?: "")
            }
            Text(line, style = MaterialTheme.typography.bodySmall, color = if (rel == null || m.setBy == "derived") HomeColors.Muted else Color.Unspecified)
            relLabel(m.theirRelation, choices)?.let { Text("You're their ${it.lowercase()}", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted) }
            if (m.nicknames.isNotEmpty()) Text("Also called " + m.nicknames.joinToString(", "), style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
        }
    }
}

/** Say who [m] is to you, what you call them, and the names the whole family uses for them. */
@Composable
private fun EditRelation(m: FamilyMember, choices: List<RelationChoice>, busy: Boolean, vm: MainViewModel, onDone: () -> Unit) {
    var rel by remember { mutableStateOf(m.relation.orEmpty()) }
    var called by remember { mutableStateOf(m.called.orEmpty()) }
    var nicks by remember { mutableStateOf(m.nicknames.joinToString(", ")) }
    androidx.compose.material3.AlertDialog(
        onDismissRequest = onDone,
        title = { Text("Who is ${m.name} to you?") },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
                LazyRow(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                    items(choices, key = { it.key }) { c -> FilterChip(selected = rel == c.key, onClick = { rel = c.key }, label = { Text(c.label) }) }
                }
                OutlinedTextField(called, { called = it.take(40) }, Modifier.fillMaxWidth(), label = { Text("What you call them (optional), like Bade Papa") }, singleLine = true)
                OutlinedTextField(nicks, { nicks = it }, Modifier.fillMaxWidth(), label = { Text("Names the family uses, separated by commas") }, singleLine = true)
                if (m.relation != null && m.setBy != "derived") TextButton(onClick = { vm.saveRelation(m.id, "", "", null); onDone() }, enabled = !busy) { Text("Clear") }
            }
        },
        confirmButton = {
            TextButton(onClick = {
                val list = nicks.split(",").map { it.trim() }.filter { it.isNotEmpty() }
                vm.saveRelation(m.id, rel, called, list.takeIf { it != m.nicknames })
                onDone()
            }, enabled = !busy && rel.isNotBlank()) { Text("Save") }
        },
        dismissButton = { TextButton(onClick = onDone) { Text("Cancel") } },
    )
}

private fun day(iso: String): String = runCatching { LocalDate.parse(iso.take(10)).format(claimDay) }.getOrDefault(iso)
