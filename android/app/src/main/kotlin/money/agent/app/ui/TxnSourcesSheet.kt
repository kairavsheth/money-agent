package money.agent.app.ui

import androidx.compose.animation.animateContentSize
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.navigationBarsPadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material3.AssistChip
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilterChip
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.ViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import money.agent.app.sync.SyncEngine
import money.agent.core.Money
import money.agent.core.api.SourceKind
import money.agent.core.api.TxnSource
import money.agent.core.api.AskMember
import money.agent.core.api.TxnComment
import money.agent.core.api.SplitState
import money.agent.core.api.TxnSources
import money.agent.core.api.TxnView
import java.time.OffsetDateTime
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.util.Locale
import javax.inject.Inject

@HiltViewModel
class TxnSourcesViewModel @Inject constructor(
    private val engine: SyncEngine,
    private val settings: money.agent.app.data.Settings,
) : ViewModel() {
    /** Every spending category the household has, for searching past the offered ones. */
    val allCategories: List<String> get() = settings.categories?.expense.orEmpty()

    sealed interface State {
        data object Loading : State
        data class Loaded(
            val txn: TxnSources,
            /** What can be changed outside a card (a Splitwise share): posted transactions only. */
            val view: TxnView? = null,
            val comments: List<TxnComment> = emptyList(),
            /** Household members who can be asked about it ("Ask Dad"); empty when it can't be. */
            val asks: List<AskMember> = emptyList(),
            /** The Splitwise side of a posted payment: matched, waiting, or nothing to do. */
            val split: SplitState? = null,
            val busy: Boolean = false,
            val message: String? = null,
        ) : State
        data class Failed(val message: String) : State
    }

    private val _state = MutableStateFlow<State>(State.Loading)
    val state: StateFlow<State> = _state
    private var key: Pair<Long?, Long?>? = null

    fun load(entryId: Long?, proposalId: Long?, force: Boolean = false) {
        if (!force && key == entryId to proposalId && _state.value is State.Loaded) return
        key = entryId to proposalId
        if (!force) _state.value = State.Loading
        viewModelScope.launch {
            _state.value = try {
                val api = engine.api() ?: throw IllegalStateException("Register this phone first")
                withContext(Dispatchers.IO) {
                    val t = if (entryId != null) api.txnSources(entryId) else api.proposalSources(proposalId ?: error("nothing to show"))
                    val entry = t.entryId ?: entryId
                    val view = entry?.let { runCatching { api.txnView(it) }.getOrNull() }
                    val comments = runCatching {
                        if (entry != null) api.txnComments(entry).comments else api.proposalComments(t.proposalId ?: proposalId!!).comments
                    }.getOrDefault(emptyList())
                    val asks = (t.proposalId ?: proposalId)?.let { p -> runCatching { api.asks(p).members }.getOrNull() }.orEmpty()
                    val split = entry?.let { runCatching { api.splitState(it) }.getOrNull() }?.takeIf { it.status != "none" }
                    State.Loaded(t, view, comments, asks, split)
                }
            } catch (e: Exception) {
                State.Failed(e.message ?: "Couldn't load where this came from")
            }
        }
    }

    private fun act(done: String?, block: suspend (money.agent.core.api.ApiClient, State.Loaded) -> Unit) {
        val cur = _state.value as? State.Loaded ?: return
        _state.value = cur.copy(busy = true, message = null)
        viewModelScope.launch {
            val msg = try {
                val api = engine.api() ?: throw IllegalStateException("Register this phone first")
                withContext(Dispatchers.IO) { block(api, cur) }
                done
            } catch (e: Exception) {
                friendly(e)
            }
            load(key?.first, key?.second, force = true)
            (_state.value as? State.Loaded)?.let { _state.value = it.copy(message = msg) }
        }
    }

    private fun friendly(e: Exception): String {
        val m = e.message.orEmpty()
        return Regex(""""error"\s*:\s*"([^"]+)"""").find(m)?.groupValues?.get(1) ?: m.ifBlank { "That didn't work" }
    }

    fun addComment(text: String) = act(null) { api, s ->
        api.addComment(s.txn.entryId, s.txn.proposalId ?: key?.second, text)
    }

    /** Asks [member] about this payment; [text] (optional) goes with it as a comment. */
    fun ask(member: AskMember, text: String) = act("Asked ${member.name}. It shows on their phone") { api, s ->
        api.askMember(s.txn.proposalId ?: key?.second ?: error("can't ask about this one"), member.memberId, text)
    }

    fun deleteComment(id: Long) = act("Comment deleted") { api, _ -> api.deleteComment(id) }

    fun setCategory(category: String, label: String) = act("Filed as $label") { api, s ->
        api.setTxnCategory(s.view?.entryId ?: error("not posted yet"), category)
    }

    /** Adds the split to Splitwise as the draft shows it. */
    fun splitAdd() = act("Added to Splitwise") { api, s -> api.splitAdd(s.split?.entryId ?: error("not split")) }

    /** Matches the payment to a Splitwise item near it. */
    fun splitMatch(linkId: Long) = act("Matched to Splitwise") { api, s -> api.splitMatch(s.split?.entryId ?: error("not split"), linkId) }

    /** It isn't split after all. */
    fun notSplit() = act("Not split: it's all yours") { api, s -> api.splitNotSplit(s.split?.entryId ?: error("not split")) }

    /** Puts it in (or takes it out of) a budget. */
    fun setBudget(contextId: Long, inIt: Boolean, name: String) =
        act(if (inIt) "Counted in $name" else "Taken out of $name") { api, s ->
            api.tagContext(contextId, listOf(s.view?.entryId ?: error("not posted yet")), inIt)
        }
}

/**
 * Where a transaction came from: what is known about it (each fact with the small icon of what gave
 * it), then every source behind it, newest detail last. Opened from the source icons on a History row
 * or a card; pass the entry id when posted, else the proposal id.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun TxnSourcesSheet(entryId: Long?, proposalId: Long?, onDismiss: () -> Unit, vm: TxnSourcesViewModel = hiltViewModel()) {
    var shown by remember(entryId, proposalId) { mutableStateOf(entryId to proposalId) }
    LaunchedEffect(shown) { vm.load(shown.first, shown.second) }
    val state by vm.state.collectAsStateWithLifecycle()
    val sheet = rememberModalBottomSheetState(skipPartiallyExpanded = false)
    ModalBottomSheet(onDismissRequest = onDismiss, sheetState = sheet) {
        when (val s = state) {
            TxnSourcesViewModel.State.Loading -> Box(Modifier.fillMaxWidth().padding(32.dp), contentAlignment = Alignment.Center) {
                CircularProgressIndicator(Modifier.size(24.dp), strokeWidth = 2.dp)
            }
            is TxnSourcesViewModel.State.Failed -> Text(s.message, Modifier.padding(24.dp), style = MaterialTheme.typography.bodyMedium)
            is TxnSourcesViewModel.State.Loaded -> SourcesContent(s, vm) { other -> shown = other to null }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun SourcesContent(st: TxnSourcesViewModel.State.Loaded, vm: TxnSourcesViewModel, onOpenEntry: (Long) -> Unit) {
    val t = st.txn
    var ledger by rememberSaveable { mutableStateOf(false) }
    LazyColumn(
        Modifier.fillMaxWidth().navigationBarsPadding(),
        contentPadding = androidx.compose.foundation.layout.PaddingValues(start = 20.dp, end = 20.dp, bottom = 24.dp),
        verticalArrangement = Arrangement.spacedBy(4.dp),
    ) {
        item {
            Text(Money.display(t.amountPaise), style = MaterialTheme.typography.headlineSmall)
            Text(t.title.ifBlank { "Transaction" }, style = MaterialTheme.typography.titleMedium, maxLines = 2, overflow = TextOverflow.Ellipsis)
            Text(
                listOfNotNull(dayLabelOf(t.date), statusLabel(t.status), t.place?.label).joinToString(" · "),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            st.message?.let { Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.primary, modifier = Modifier.padding(top = 6.dp)) }
            Spacer(Modifier.height(12.dp))
        }
        st.view?.let { v -> item { EditPart(v, st.busy, vm) } }
        st.split?.let { sp -> item { SplitwisePart(sp, st.busy, vm) } }
        if (st.asks.isNotEmpty()) item { AskPart(st.asks, st.busy, vm) }
        item { CommentsPart(st.comments, st.busy, vm) }
        if (t.facts.isNotEmpty()) {
            items(t.facts) { f ->
                Row(Modifier.fillMaxWidth().padding(vertical = 3.dp), verticalAlignment = Alignment.CenterVertically) {
                    Text(f.label, Modifier.width(84.dp), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                    Text(f.value, Modifier.weight(1f), style = MaterialTheme.typography.bodyMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    if (f.from.isNotBlank()) {
                        Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(4.dp)) {
                            SourceIcon(f.from, 12.dp, MaterialTheme.colorScheme.onSurfaceVariant.copy(alpha = 0.7f))
                            Text(SourceKind.label(f.from), style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                        }
                    }
                }
            }
            item { HorizontalDivider(Modifier.padding(vertical = 10.dp)) }
        }
        item { Text("Where this came from", style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(bottom = 4.dp)) }
        if (t.sources.isEmpty()) item { Text("Nothing recorded yet.", style = MaterialTheme.typography.bodySmall) }
        items(t.sources) { SourceRow(it) }
        if (t.links.isNotEmpty()) {
            item { Text("Matched with", style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(top = 10.dp, bottom = 4.dp)) }
            items(t.links) { l ->
                Row(
                    Modifier.fillMaxWidth().clickable(enabled = l.entryId != null) { l.entryId?.let(onOpenEntry) }.padding(vertical = 6.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Column(Modifier.weight(1f)) {
                        Text(l.title, style = MaterialTheme.typography.bodyMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                        Text(
                            listOfNotNull(l.detail.ifBlank { null }, if (l.by == "you") "by you" else "by the agent").joinToString(" · "),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    if (l.entryId != null) Text("Open", style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.primary)
                }
            }
        }
        if (t.entries.isNotEmpty()) {
            item {
                TextButton(onClick = { ledger = !ledger }, contentPadding = androidx.compose.foundation.layout.PaddingValues(0.dp)) {
                    Text(if (ledger) "Hide ledger lines" else "Ledger lines (${t.entries.sumOf { it.postings.size }})", style = MaterialTheme.typography.labelMedium)
                }
            }
            if (ledger) {
                items(t.entries) { e ->
                    Column(Modifier.padding(bottom = 6.dp)) {
                        Text("${e.date} · ${e.narration}", style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                        for (p in e.postings) Row(Modifier.fillMaxWidth()) {
                            Text(p.account, Modifier.weight(1f), style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace, maxLines = 1, overflow = TextOverflow.Ellipsis)
                            Text(Money.display(p.amountPaise), style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace)
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun SourceRow(s: TxnSource) {
    var open by remember { mutableStateOf(false) }
    Row(
        Modifier.fillMaxWidth().clickable(enabled = s.text.isNotBlank()) { open = !open }.padding(vertical = 6.dp).animateContentSize(),
        verticalAlignment = Alignment.Top,
    ) {
        Box(
            Modifier.size(28.dp).background(MaterialTheme.colorScheme.secondaryContainer, CircleShape),
            contentAlignment = Alignment.Center,
        ) { SourceIcon(s.kind, 15.dp, MaterialTheme.colorScheme.onSecondaryContainer) }
        Column(Modifier.padding(start = 12.dp).weight(1f)) {
            Text(s.title, style = MaterialTheme.typography.bodyMedium, maxLines = if (open) 3 else 1, overflow = TextOverflow.Ellipsis)
            Text(
                listOfNotNull(SourceKind.role(s.role, s.gave), timeLabel(s.at), s.member.ifBlank { null }).joinToString(" · "),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            if (s.gave.isNotEmpty() && s.role != "enriched") {
                Text("Gave " + s.gave.joinToString(", "), style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.onSurfaceVariant.copy(alpha = 0.8f))
            }
            if (open && s.text.isNotBlank()) {
                Text(
                    s.text,
                    Modifier.padding(top = 6.dp).fillMaxWidth()
                        .background(MaterialTheme.colorScheme.surfaceVariant, RoundedCornerShape(8.dp)).padding(10.dp),
                    style = MaterialTheme.typography.bodySmall,
                )
            }
        }
    }
}

private fun statusLabel(s: String): String? = when (s) {
    "pending" -> "waiting for you"
    "auto_posted" -> "filed automatically"
    "rejected" -> "not a payment"
    else -> null
}

private fun dayLabelOf(date: String): String? = runCatching {
    java.time.LocalDate.parse(date).format(DateTimeFormatter.ofPattern("EEE d MMM", Locale.ENGLISH))
}.getOrNull()

private fun timeLabel(at: String): String? = runCatching {
    OffsetDateTime.parse(at).atZoneSameInstant(ZoneId.systemDefault()).format(DateTimeFormatter.ofPattern("d MMM, h:mm a", Locale.ENGLISH))
}.getOrNull()

/**
 * What can be changed here: a Splitwise share someone else paid gets a category (it then counts in
 * that category's spending), and any posted transaction can be put in a running budget.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun EditPart(v: TxnView, busy: Boolean, vm: TxnSourcesViewModel) {
    if (!v.splitwise && v.budgets.isEmpty()) return
    Column(Modifier.fillMaxWidth().padding(bottom = 8.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
        if (v.splitwise) {
            Text("What was it?", style = MaterialTheme.typography.titleSmall)
            Text(
                listOfNotNull("Your Splitwise share", v.categoryLabel?.let { "now $it" }).joinToString(" · "),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            if (v.canCategorise) {
                // The likely few first (the server ranks them); the rest and a search behind Other….
                var more by remember(v.entryId) { mutableStateOf(false) }
                val shown = if (more) v.categoryOptions else v.categoryOptions.take(3)
                FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    shown.forEach { o ->
                        FilterChip(selected = o.key == v.category, enabled = !busy, onClick = { if (o.key != v.category) vm.setCategory(o.key, o.label) }, label = { Text(o.label) })
                    }
                    if (!more) TextButton(onClick = { more = true }, enabled = !busy) { Text("Other…") }
                }
                if (more) CategoryFinder(vm.allCategories, spend = true) { name -> vm.setCategory(name, shortCategory(name)) }
            } else {
                v.splitwiseNote?.let { Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant) }
            }
        }
        if (v.budgets.isNotEmpty()) {
            Text("Count it in a budget", style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(top = 4.dp))
            FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                v.budgets.forEach { b ->
                    val id = b.key.toLongOrNull() ?: return@forEach
                    val inIt = id in v.contextIds
                    FilterChip(selected = inIt, enabled = !busy, onClick = { vm.setBudget(id, !inIt, b.label) }, label = { Text(b.label) })
                }
            }
        }
        HorizontalDivider(Modifier.padding(top = 8.dp))
    }
}

/**
 * The Splitwise side of a split payment: matched (and how Splitwise's split differs from what was
 * said), added from here and waiting for sync, or not on Splitwise yet, with "Add to Splitwise" (the
 * draft's people and shares shown first), the Splitwise items near it to match, and "Not splitting".
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun SplitwisePart(sp: SplitState, busy: Boolean, vm: TxnSourcesViewModel) {
    var confirm by remember(sp.entryId) { mutableStateOf(false) }
    val muted = MaterialTheme.colorScheme.onSurfaceVariant
    Column(Modifier.fillMaxWidth().padding(bottom = 8.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
        Text("Splitwise", style = MaterialTheme.typography.titleSmall)
        when (sp.status) {
            "matched" -> {
                Text(
                    if (sp.matchedTo.isNotBlank()) "Matched to “${sp.matchedTo}” on Splitwise" else "Matched to Splitwise",
                    style = MaterialTheme.typography.bodySmall, color = muted,
                )
                if (sp.differs.isNotBlank()) Text(sp.differs, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
            }
            "created", "creating" -> Text("Added to Splitwise; it matches here once Splitwise syncs.", style = MaterialTheme.typography.bodySmall, color = muted)
            else -> {
                val d = sp.draft
                Text("You split this, but it isn't on Splitwise yet.", style = MaterialTheme.typography.bodySmall, color = muted)
                if (d != null && d.unresolved.isNotEmpty()) {
                    Text(
                        d.unresolved.joinToString(", ") + (if (d.unresolved.size == 1) " isn't" else " aren't") + " among your Splitwise friends.",
                        style = MaterialTheme.typography.bodySmall, color = muted,
                    )
                }
                if (sp.error.isNotBlank()) Text("Last try: ${sp.error}", style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
                if (confirm && d != null) {
                    Column(
                        Modifier.fillMaxWidth().background(MaterialTheme.colorScheme.surfaceVariant, RoundedCornerShape(8.dp)).padding(10.dp),
                        verticalArrangement = Arrangement.spacedBy(2.dp),
                    ) {
                        Text(listOfNotNull(d.description, d.groupName?.let { "in $it" }).joinToString(" "), style = MaterialTheme.typography.bodyMedium)
                        Text("You paid ${Money.display(d.amountPaise)}", style = MaterialTheme.typography.bodySmall, color = muted)
                        d.shares.forEach { s ->
                            Row(Modifier.fillMaxWidth()) {
                                Text(if (s.name == "You") "Your share" else s.name, Modifier.weight(1f), style = MaterialTheme.typography.bodySmall)
                                Text(Money.display(s.owedPaise), style = MaterialTheme.typography.bodySmall)
                            }
                        }
                    }
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        Button(onClick = { confirm = false; vm.splitAdd() }, enabled = !busy) { Text("Add") }
                        TextButton(onClick = { confirm = false }, enabled = !busy) { Text("Cancel") }
                    }
                }
                FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    if (sp.canAdd && !confirm) Button(onClick = { confirm = true }, enabled = !busy) { Text("Add to Splitwise") }
                    sp.nearby.take(3).forEach { n ->
                        AssistChip(
                            onClick = { vm.splitMatch(n.linkId) },
                            enabled = !busy,
                            label = { Text("It's “${n.description}” ${Money.display(n.amountPaise)}", maxLines = 1, overflow = TextOverflow.Ellipsis) },
                        )
                    }
                    TextButton(onClick = { vm.notSplit() }, enabled = !busy) { Text("Not splitting") }
                }
            }
        }
        HorizontalDivider(Modifier.padding(top = 8.dp))
    }
}

/**
 * "Ask Dad": hand this one payment to another member to file or explain. Shows who was asked, who
 * answered, and who sees it because the order email or the alert reached them.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun AskPart(list: List<AskMember>, busy: Boolean, vm: TxnSourcesViewModel) {
    var asking by remember { mutableStateOf<AskMember?>(null) }
    var text by rememberSaveable { mutableStateOf("") }
    Column(Modifier.fillMaxWidth().padding(bottom = 8.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
        Text("Ask someone", style = MaterialTheme.typography.titleSmall)
        list.filter { it.status.isNotEmpty() }.forEach { m ->
            val line = when {
                m.status == "pending" && m.why == "asked" -> "${m.name} was asked, no answer yet"
                m.status == "pending" && m.why == "order" -> "The order email went to ${m.name}; they're asked what it was"
                m.status == "answered" -> "${m.name} answered"
                m.why == "order" -> "${m.name} sees it: the order email went to them"
                m.why == "repeat" -> "${m.name} sees it: the alert reached them too"
                else -> "${m.name} sees it"
            }
            Text(line, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
        }
        FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            list.forEach { m ->
                AssistChip(
                    onClick = { asking = m },
                    enabled = !busy,
                    label = { Text(if (m.status == "pending" && m.why == "asked") "Ask ${m.name} again" else "Ask ${m.name}") },
                )
            }
        }
        asking?.let { m ->
            OutlinedTextField(
                value = text,
                onValueChange = { if (it.length <= 500) text = it },
                enabled = !busy,
                placeholder = { Text("What should ${m.name} tell you? (optional)") },
                shape = RoundedCornerShape(20.dp),
                maxLines = 3,
                modifier = Modifier.fillMaxWidth(),
            )
            Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(onClick = { vm.ask(m, text.trim()); text = ""; asking = null }, enabled = !busy) { Text("Send to ${m.name}") }
                TextButton(onClick = { asking = null }, enabled = !busy) { Text("Cancel") }
            }
        }
        HorizontalDivider(Modifier.padding(top = 8.dp))
    }
}

/** The household's comments on it, and a box to add one. */
@Composable
private fun CommentsPart(list: List<TxnComment>, busy: Boolean, vm: TxnSourcesViewModel) {
    var text by rememberSaveable { mutableStateOf("") }
    Column(Modifier.fillMaxWidth().padding(bottom = 8.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
        Text(if (list.isEmpty()) "Comments" else "Comments (${list.size})", style = MaterialTheme.typography.titleSmall)
        list.forEach { c ->
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.Top) {
                Column(Modifier.weight(1f)) {
                    Text(c.body, style = MaterialTheme.typography.bodyMedium)
                    Text(
                        listOfNotNull(if (c.mine) "You" else c.author, if (c.note) "note when filed" else null, timeLabel(c.at)).joinToString(" · "),
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                if (c.mine && !c.note && c.id > 0) {
                    TextButton(onClick = { vm.deleteComment(c.id) }, enabled = !busy) { Text("Delete", style = MaterialTheme.typography.labelSmall) }
                }
            }
        }
        OutlinedTextField(
            value = text,
            onValueChange = { if (it.length <= 1000) text = it },
            enabled = !busy,
            placeholder = { Text("Add a comment") },
            shape = RoundedCornerShape(20.dp),
            maxLines = 4,
            trailingIcon = {
                if (text.isNotBlank()) IconButton(onClick = { vm.addComment(text.trim()); text = "" }, enabled = !busy) {
                    Icon(Icons.AutoMirrored.Filled.Send, contentDescription = "Post comment", tint = MaterialTheme.colorScheme.primary)
                }
            },
            keyboardOptions = KeyboardOptions(imeAction = ImeAction.Send),
            keyboardActions = KeyboardActions(onSend = { if (text.isNotBlank()) { vm.addComment(text.trim()); text = "" } }),
            modifier = Modifier.fillMaxWidth(),
        )
        HorizontalDivider(Modifier.padding(top = 8.dp))
    }
}
