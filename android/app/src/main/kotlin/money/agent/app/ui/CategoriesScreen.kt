package money.agent.app.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import money.agent.core.api.CategoriesManage
import money.agent.core.api.CategoryGroup
import money.agent.core.api.ManagedCategory

/** The three lists, in the order the tabs show them. */
private val KINDS = listOf("spend" to "Spends", "invest" to "Investments", "income" to "Income")

/** One row of the tree: a category, or a group that is only a heading over categories. */
private data class Node(val name: String, val depth: Int, val cat: ManagedCategory? = null, val group: CategoryGroup? = null) {
    val leaf: String get() = cat?.leaf ?: group?.leaf ?: categoryWords(name.substringAfterLast(':'))
    val hidden: Boolean get() = cat?.hidden ?: group?.hidden ?: false
    val locked: String? get() = cat?.locked ?: group?.locked
}

private fun root(kind: String) = when (kind) {
    "invest" -> "Assets:Investing"
    "income" -> "Income"
    else -> "Expenses"
}

private fun tree(m: CategoriesManage, kind: String, showHidden: Boolean): List<Node> {
    val base = root(kind)
    val nodes = m.categories.filter { it.kind == kind }.map { Node(it.name, it.name.removePrefix("$base:").count { c -> c == ':' }, cat = it) } +
        m.groups.filter { it.kind == kind }.map { Node(it.name, it.name.removePrefix("$base:").count { c -> c == ':' }, group = it) }
    return nodes.sortedBy { it.name }.filter { showHidden || !it.hidden }
}

/**
 * Categories: the family's one list (Kairav, 2026-12-14). Anyone adds; the admin renames, moves,
 * hides and merges, and every change reaches every member's pickers, chips and reports at once.
 * Payments already filed keep their category through a rename or a merge (they move with it).
 */
@Composable
fun CategoriesScreen(vm: MainViewModel) {
    val data by vm.managedCategories.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    LaunchedEffect(Unit) { vm.refreshManagedCategories() }
    var tab by remember { mutableIntStateOf(0) }
    var showHidden by remember { mutableStateOf(false) }
    var adding by remember { mutableStateOf(false) }
    var open by remember { mutableStateOf<Node?>(null) }
    val kind = KINDS[tab].first

    Column(Modifier.fillMaxSize()) {
        TabChips(KINDS.map { it.second }, tab) { tab = it }
        val m = data
        if (m == null) {
            LoadingLine()
            return
        }
        val nodes = tree(m, kind, showHidden)
        val hiddenCount = m.categories.count { it.kind == kind && it.hidden }
        LazyColumn(
            Modifier.fillMaxSize(),
            contentPadding = PaddingValues(start = 16.dp, end = 16.dp, bottom = 40.dp),
            verticalArrangement = Arrangement.spacedBy(2.dp),
        ) {
            item {
                Text(
                    when (kind) {
                        "invest" -> "Money put into a fund, shares, a deposit, PPF or gold is still the family's, so it isn't counted " +
                            "as spending. When the fund house or broker statement arrives, the payment is moved to the exact holding."
                        "income" -> "Money coming in. One list for the whole family."
                        else -> "One list for the whole family: what is added here is in everyone's picker. A spend can count " +
                            "as an obligation (rent, EMIs, pocket money), which keeps it out of spending alerts."
                    },
                    style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted, modifier = Modifier.padding(vertical = 8.dp),
                )
            }
            item { SectionHeader(if (m.canManage) "Tap one to rename, move, hide or merge it" else "Tap one to see it", "Add") { adding = true } }
            items(nodes, key = { it.name }) { n ->
                CategoryRow(n) { open = n }
            }
            if (hiddenCount > 0 || showHidden) {
                item {
                    TextButton(onClick = { showHidden = !showHidden }) {
                        Text(if (showHidden) "Leave out hidden ones" else "Show $hiddenCount hidden")
                    }
                }
            }
            if (!m.canManage) {
                item {
                    Text(
                        "Renaming, hiding and merging change everyone's categories, so only the family admin does those.",
                        style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted, modifier = Modifier.padding(top = 8.dp),
                    )
                }
            }
        }
        if (adding) AddCategoryDialog(m, kind, busy, onDismiss = { adding = false }) { parent, name, cls ->
            vm.addCategory(kind, parent, name, cls); adding = false
        }
        open?.let { n -> CategoryDialog(vm, m, n, busy) { open = null } }
    }
}

@Composable
private fun CategoryRow(n: Node, onClick: () -> Unit) {
    Surface(shape = RoundedCornerShape(12.dp), color = Color.White, modifier = Modifier.fillMaxWidth().clickable(onClick = onClick)) {
        Row(Modifier.padding(start = (14 + 18 * n.depth).dp, end = 14.dp, top = 10.dp, bottom = 10.dp), verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(
                    n.leaf,
                    style = MaterialTheme.typography.bodyLarge,
                    fontWeight = if (n.group != null) FontWeight.SemiBold else FontWeight.Normal,
                    color = if (n.hidden) HomeColors.Muted else Color.Unspecified,
                )
                val c = n.cat
                val notes = buildList {
                    if (n.hidden) add("Hidden")
                    if (c != null && c.payments > 0) add("${c.payments} payment${if (c.payments == 1) "" else "s"} this year")
                    if (c?.cls == "obligation") add("Obligation")
                }
                if (notes.isNotEmpty()) Text(notes.joinToString(" · "), style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
            }
        }
    }
}

/** The parents a category of [kind] can go under: none (top level), or any group or category. */
private fun parents(m: CategoriesManage, kind: String, except: String? = null): List<Pair<String, String>> {
    val base = root(kind)
    val names = (m.categories.filter { it.kind == kind && !it.hidden }.map { it.name } + m.groups.filter { it.kind == kind }.map { it.name })
        .filter { except == null || (it != except && !it.startsWith("$except:")) }
        .filter { it.removePrefix("$base:").count { c -> c == ':' } < 2 }
        .distinct().sorted()
    return listOf("" to "Nothing (top level)") + names.map { it to shortCategory(it) }
}

@Composable
private fun ParentPicker(options: List<Pair<String, String>>, selected: String, onPick: (String) -> Unit) {
    Text("Under", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
    Column(Modifier.heightIn(max = 200.dp).verticalScroll(rememberScrollState())) {
        options.forEach { (name, label) ->
            Text(
                (if (name == selected) "● " else "○ ") + label,
                Modifier.fillMaxWidth().clickable { onPick(name) }.padding(vertical = 6.dp),
                fontWeight = if (name == selected) FontWeight.SemiBold else FontWeight.Normal,
            )
        }
    }
}

@Composable
private fun ClassChoice(cls: String, onPick: (String) -> Unit) {
    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
        FilterChip(selected = cls != "obligation", onClick = { onPick("spend") }, label = { Text("A spend") })
        FilterChip(selected = cls == "obligation", onClick = { onPick("obligation") }, label = { Text("An obligation") })
    }
}

@Composable
private fun AddCategoryDialog(m: CategoriesManage, kind: String, busy: Boolean, onDismiss: () -> Unit, onAdd: (String, String, String) -> Unit) {
    var name by remember { mutableStateOf("") }
    var parent by remember { mutableStateOf("") }
    var cls by remember { mutableStateOf("") }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("New category for the family") },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedTextField(name, { name = it.take(40) }, singleLine = true, label = { Text("Name") }, modifier = Modifier.fillMaxWidth())
                ParentPicker(parents(m, kind), parent) { parent = it }
                if (kind == "spend") {
                    Text("Counts as", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
                    ClassChoice(cls) { cls = it }
                }
            }
        },
        confirmButton = { TextButton(enabled = name.isNotBlank() && !busy, onClick = { onAdd(parent, name.trim(), cls) }) { Text("Add") } },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

private enum class Mode { MENU, RENAME, MERGE }

@Composable
private fun CategoryDialog(vm: MainViewModel, m: CategoriesManage, n: Node, busy: Boolean, onDismiss: () -> Unit) {
    var mode by remember { mutableStateOf(Mode.MENU) }
    val kind = n.cat?.kind ?: n.group?.kind ?: "spend"
    var name by remember { mutableStateOf(n.leaf.replace(" / ", "/")) }
    var parent by remember { mutableStateOf(n.cat?.parent ?: n.group?.parent ?: "") }
    val title = shortCategory(n.name)
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(title) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                when (mode) {
                    Mode.MENU -> {
                        val c = n.cat
                        if (c != null && c.payments > 0) Text("${c.payments} payment${if (c.payments == 1) "" else "s"} across the family this year.")
                        if (n.group != null) Text("A group: everything under it moves, hides or shows with it.")
                        if (c != null && c.kind == "spend") {
                            Text("Counts as", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
                            ClassChoice(c.cls ?: "spend") { vm.setCategoryClass(c.name, it) }
                        }
                        n.locked?.let { Text("Can't be renamed or merged: $it.", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted) }
                        if (m.canManage) {
                            HorizontalDivider()
                            if (n.locked == null) {
                                OutlinedButton(onClick = { mode = Mode.RENAME }, modifier = Modifier.fillMaxWidth()) { Text("Rename or move") }
                                if (n.cat != null) OutlinedButton(onClick = { mode = Mode.MERGE }, modifier = Modifier.fillMaxWidth()) { Text("Merge into another") }
                            }
                            OutlinedButton(
                                enabled = !busy,
                                onClick = {
                                    n.cat?.let { vm.hideCategory(it.id, !n.hidden) } ?: vm.hideGroup(n.name, !n.hidden)
                                    onDismiss()
                                },
                                modifier = Modifier.fillMaxWidth(),
                            ) { Text(if (n.hidden) "Show it again" else "Hide it from everyone's list") }
                            if (!n.hidden) Text("Hidden categories keep the payments already filed under them.", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
                        }
                    }
                    Mode.RENAME -> {
                        OutlinedTextField(name, { name = it.take(40) }, singleLine = true, label = { Text("Name") }, modifier = Modifier.fillMaxWidth())
                        ParentPicker(parents(m, kind, except = n.name), parent) { parent = it }
                        Text("Payments filed under it move with it, for everyone.", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
                    }
                    Mode.MERGE -> {
                        Text("Every payment filed under $title moves to the one you pick, on its own date. $title then goes away.")
                        val targets = m.categories.filter { it.kind == kind && it.id != n.cat?.id && !it.hidden }.sortedBy { it.name }
                        Column(Modifier.heightIn(max = 280.dp).verticalScroll(rememberScrollState())) {
                            targets.forEach { t ->
                                Text(
                                    shortCategory(t.name),
                                    Modifier.fillMaxWidth().clickable(enabled = !busy) { vm.mergeCategory(n.cat!!.id, t.id); onDismiss() }.padding(vertical = 8.dp),
                                )
                            }
                        }
                    }
                }
            }
        },
        confirmButton = {
            when (mode) {
                Mode.RENAME -> TextButton(enabled = name.isNotBlank() && !busy, onClick = {
                    n.cat?.let { vm.renameCategory(it.id, parent, name.trim()) } ?: vm.renameGroup(n.name, parent, name.trim())
                    onDismiss()
                }) { Text("Save") }
                else -> TextButton(onClick = onDismiss) { Text("Done") }
            }
        },
        dismissButton = { if (mode != Mode.MENU) TextButton(onClick = { mode = Mode.MENU }) { Text("Back") } },
    )
}
