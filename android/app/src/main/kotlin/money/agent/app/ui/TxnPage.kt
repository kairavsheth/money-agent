package money.agent.app.ui

import androidx.compose.ui.draw.clip
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.graphics.Color
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material3.Surface
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.Card
import androidx.compose.foundation.verticalScroll
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.fillMaxSize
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
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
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
import money.agent.core.api.Block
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
            /** The page's blocks in the order the server picked. */
            val blocks: List<Block> = emptyList(),
            /** What the page opens with (worked out like the History row), when the server gave it. */
            val headPaise: Long? = null,
            val headName: String? = null,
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
                    // Another member's payment (read only): only what it is and where it came from.
                    val mine = !t.readOnly
                    val view = entry?.takeIf { mine }?.let { runCatching { api.txnView(it) }.getOrNull() }
                    val comments = if (!mine) emptyList() else runCatching {
                        if (entry != null) api.txnComments(entry).comments else api.proposalComments(t.proposalId ?: proposalId!!).comments
                    }.getOrDefault(emptyList())
                    val asks = (t.proposalId ?: proposalId)?.takeIf { mine }?.let { p -> runCatching { api.asks(p).members }.getOrNull() }.orEmpty()
                    val split = entry?.takeIf { mine }?.let { runCatching { api.splitState(it) }.getOrNull() }?.takeIf { it.status != "none" }
                    val page = runCatching { api.txnPage(entryId, if (entryId == null) proposalId else null) }.getOrNull()
                    // The page couldn't be read: every part, in the usual order.
                    val blocks = page?.blocks ?: if (!mine) listOf(Block.FACTS, Block.SOURCES).map { Block(it, entryId = entry, proposalId = t.proposalId ?: proposalId) } else listOf(Block.PAYMENT, Block.CATEGORY, Block.PLAN, Block.SPLITWISE, Block.PEOPLE, Block.COMMENTS,
                        Block.FACTS, Block.SOURCES).map { Block(it, entryId = entry, proposalId = t.proposalId ?: proposalId) }
                    State.Loaded(t, view, comments, asks, split, blocks, page?.amountPaise, page?.name)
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

    /** This Splitwise item was paid by [item] (a bank or card payment, or an unanswered card). */
    fun pickPayment(path: String, item: money.agent.core.api.BlockItem) = act("Matched: pick its category on the payment") { api, _ ->
        api.send("POST", path, kotlinx.serialization.json.buildJsonObject {
            item.entryId?.let { put("entry_id", kotlinx.serialization.json.JsonPrimitive(it)) }
            item.proposalId?.let { put("proposal_id", kotlinx.serialization.json.JsonPrimitive(it)) }
        })
    }

    /** It isn't split after all. */
    fun notSplit() = act("Not split: it's all yours") { api, s -> api.splitNotSplit(s.split?.entryId ?: error("not split")) }

    /** Puts it in (or takes it out of) a budget. */
    fun setBudget(contextId: Long, inIt: Boolean, name: String) =
        act(if (inIt) "Counted in $name" else "Taken out of $name") { api, s ->
            api.tagContext(contextId, listOf(s.view?.entryId ?: error("not posted yet")), inIt)
        }
}

/**
 * A transaction as one page: one big card of blocks in the order the server picked. Display blocks
 * go through the shared renderer; each editor block (payment, category, plan, Splitwise, ask,
 * comments, facts, sources) is a native part. Opened from a History row, a card or Ask; pass the
 * entry id when posted, else the proposal id.
 */
@Composable
fun TxnPageScreen(entryId: Long?, proposalId: Long?, main: MainViewModel, onClose: () -> Unit, vm: TxnSourcesViewModel = hiltViewModel()) {
    var shown by remember(entryId, proposalId) { mutableStateOf(entryId to proposalId) }
    val saves by main.txnSaves.collectAsStateWithLifecycle()
    LaunchedEffect(shown) { vm.load(shown.first, shown.second) }
    LaunchedEffect(saves) { if (saves > 0) vm.load(shown.first, shown.second, force = true) }
    androidx.activity.compose.BackHandler { main.closeTxn(); onClose() }
    val state by vm.state.collectAsStateWithLifecycle()
    Surface(color = HomeColors.Ground, modifier = Modifier.fillMaxSize()) {
        Column(Modifier.fillMaxSize().imePadding()) {
            Row(Modifier.fillMaxWidth().padding(horizontal = 4.dp, vertical = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                IconButton(onClick = { main.closeTxn(); onClose() }) { Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = "Back") }
                Text("Transaction", style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
            }
            when (val s = state) {
                TxnSourcesViewModel.State.Loading -> Box(Modifier.fillMaxWidth().padding(32.dp), contentAlignment = Alignment.Center) {
                    CircularProgressIndicator(Modifier.size(24.dp), strokeWidth = 2.dp)
                }
                is TxnSourcesViewModel.State.Failed -> Text(s.message, Modifier.padding(24.dp), style = MaterialTheme.typography.bodyMedium)
                is TxnSourcesViewModel.State.Loaded -> PageContent(s, vm, main) { other -> main.closeTxn(); shown = other to null }
            }
        }
    }
}

@Composable
private fun PageContent(st: TxnSourcesViewModel.State.Loaded, vm: TxnSourcesViewModel, main: MainViewModel, onOpenEntry: (Long) -> Unit) {
    val t = st.txn
    Column(Modifier.fillMaxSize().verticalScroll(rememberScrollState()).navigationBarsPadding().padding(start = 16.dp, end = 16.dp, bottom = 24.dp)) {
        Card(shape = RoundedCornerShape(20.dp), colors = CardDefaults.cardColors(containerColor = Color.White), modifier = Modifier.fillMaxWidth()) {
            Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(12.dp)) {
                Column {
                    val head = st.headPaise ?: t.amountPaise
                    Text((if (head > 0) "+" else "") + Money.display(kotlin.math.abs(head)), style = MaterialTheme.typography.headlineSmall, fontWeight = FontWeight.Bold)
                    Text((st.headName?.takeIf { it.isNotBlank() } ?: t.title).ifBlank { "Transaction" }, style = MaterialTheme.typography.titleMedium, maxLines = 2, overflow = TextOverflow.Ellipsis)
                    Text(
                        listOfNotNull(dayLabelOf(t.date), statusLabel(t.status), t.place?.label).joinToString(" · "),
                        style = MaterialTheme.typography.bodySmall,
                        color = HomeColors.Muted,
                    )
                    st.message?.let { Text(it, style = MaterialTheme.typography.bodySmall, color = HomeColors.Accent, modifier = Modifier.padding(top = 6.dp)) }
                }
                BlockList(st.blocks, onUpdate = main::updateNow, onOpenEntry = onOpenEntry) { b -> Editor(b, st, vm, main, onOpenEntry) }
            }
        }
    }
}

/** The native part an editor block names. Parts with nothing to show draw nothing. */
@Composable
private fun Editor(b: Block, st: TxnSourcesViewModel.State.Loaded, vm: TxnSourcesViewModel, main: MainViewModel, onOpenEntry: (Long) -> Unit) {
    when (b.type) {
        Block.PAYMENT -> (b.proposalId ?: st.txn.proposalId)?.let { PaymentPart(it, main) }
        Block.CATEGORY -> st.view?.let { CategoryPart(it, st.busy, vm) }
        Block.PLAN -> st.view?.let { PlanPart(it, st.busy, vm) }
        Block.SPLITWISE -> st.split?.let { SplitwisePart(it, st.busy, vm) }
        Block.PEOPLE -> if (st.asks.isNotEmpty()) AskPart(st.asks, st.busy, vm)
        Block.COMMENTS -> CommentsPart(st.comments, st.busy, vm)
        Block.FACTS -> FactsPart(st.txn)
        Block.SOURCES -> SourcesPart(st.txn, onOpenEntry)
        Block.PICK_PAYMENT -> PickPaymentPart(b, st.busy, vm)
        else -> {}
    }
}

/** The payment as its card asks it: the same chips and steps as Home, filed or not. */
@Composable
private fun PaymentPart(proposalId: Long, main: MainViewModel) {
    LaunchedEffect(proposalId) { main.openTxn(proposalId) }
    val edit by main.txnEdit.collectAsStateWithLifecycle()
    val e = edit?.takeIf { it.proposalId == proposalId } ?: return
    e.error?.let { Text(it, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall) }
    val t = e.txn ?: run {
        if (e.error == null) CircularProgressIndicator(Modifier.size(20.dp), strokeWidth = 2.dp)
        return
    }
    // A filed payment shows what it was filed as, with Edit; the question comes back only on Edit
    // (Kairav, 2026-12-11: "Looks right" used to leave the same question on screen).
    var editing by remember(t) { mutableStateOf(!t.filed) }
    if (!editing) {
        FiledSummary(t, e.busy) { editing = true }
        return
    }
    if (t.filed) {
        TextButton(onClick = { editing = false }, enabled = !e.busy) { Text("Cancel edit") }
    }
    TxnCardView(
        tag = if (t.filed) "Filed" else "Waiting for you",
        at = t.at,
        txn = if (t.filed) t.copy(guessed = false) else t,
        busy = e.busy,
        question = e.question,
        allCategories = main.allCategories,
        onFile = { ans, done -> main.refileTxn(ans, done.replace("Filed as", if (t.filed) "Now" else "Filed as")) },
        onReply = { main.replyToTxn(it) },
        onReject = null,
        onOpenTxn = null,
        onReplyFills = { text, fills, onNext -> main.replyToTxn(text, fills, onNext) },
    )
}

/** A filed payment at rest: what it is, what it was filed as, and Edit. */
@Composable
private fun FiledSummary(t: money.agent.core.api.CardTxn, busy: Boolean, onEdit: () -> Unit) {
    Card(shape = RoundedCornerShape(20.dp), colors = CardDefaults.cardColors(containerColor = Color.White), modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text("FILED", style = MaterialTheme.typography.labelSmall, color = HomeColors.Accent, fontWeight = FontWeight.SemiBold, modifier = Modifier.weight(1f))
                ago(t.at)?.let { Text(it, style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted) }
            }
            TxnHeader(t, null)
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(filedAs(t), Modifier.weight(1f), style = MaterialTheme.typography.bodyMedium, color = HomeColors.Ink,
                    maxLines = 2, overflow = TextOverflow.Ellipsis)
                if (t.editable) {
                    androidx.compose.material3.OutlinedButton(onClick = onEdit, enabled = !busy) { Text("Edit", color = HomeColors.Ink) }
                }
            }
        }
    }
}

/** "Groceries · Split with Rohan · Goa trip": what a filed payment is filed as. */
internal fun filedAs(t: money.agent.core.api.CardTxn): String {
    val parts = mutableListOf(t.categoryLabel ?: "Filed")
    if (!t.transfer && t.isSpend) {
        when {
            t.`for` == "shared" -> parts += listOfNotNull(
                "Split",
                t.splitGroup?.let { "in $it" },
                t.splitWith.takeIf { it.isNotEmpty() }?.joinToString(", ", prefix = "with "),
            ).joinToString(" ")
            t.`for` == "family" -> parts += "Household"
            t.`for`?.startsWith("member:") == true -> t.forOptions.firstOrNull { it.key == t.`for` }?.label?.let { parts += it }
        }
    }
    t.contexts.firstOrNull { it.key == t.contextId?.toString() }?.let { parts += it.label }
    return parts.joinToString(" · ")
}

/** "Which payment was it?": the likely bank or card payments; tapping one matches it. */
@Composable
private fun PickPaymentPart(b: Block, busy: Boolean, vm: TxnSourcesViewModel) {
    val path = b.path ?: return
    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
        b.label?.let { Text(it, style = MaterialTheme.typography.titleSmall) }
        b.items.forEach { i ->
            Row(
                Modifier.fillMaxWidth().clip(RoundedCornerShape(10.dp)).background(HomeColors.AccentSoft)
                    .clickable(enabled = !busy) { vm.pickPayment(path, i) }.padding(horizontal = 12.dp, vertical = 8.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Column(Modifier.weight(1f)) {
                    Text(i.label, style = MaterialTheme.typography.bodyMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    i.date?.let { dayLabelOf(it) }?.let { Text(it, style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted) }
                }
                i.paise?.let { Text(Money.display(kotlin.math.abs(it)).removeSuffix(".00"), style = MaterialTheme.typography.bodyMedium, fontWeight = FontWeight.SemiBold) }
            }
        }
    }
}

@Composable
private fun FactsPart(t: TxnSources) {
    if (t.facts.isEmpty()) return
    Column {
        for (f in t.facts) {
            Row(Modifier.fillMaxWidth().padding(vertical = 3.dp), verticalAlignment = Alignment.CenterVertically) {
                Text(f.label, Modifier.width(84.dp), style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
                Text(f.value, Modifier.weight(1f), style = MaterialTheme.typography.bodyMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                if (f.from.isNotBlank()) {
                    Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(4.dp)) {
                        SourceIcon(f.from, 12.dp, HomeColors.Muted.copy(alpha = 0.7f))
                        Text(SourceKind.label(f.from), style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted)
                    }
                }
            }
        }
    }
}

@Composable
private fun SourcesPart(t: TxnSources, onOpenEntry: (Long) -> Unit) {
    var ledger by rememberSaveable { mutableStateOf(false) }
    var trail by rememberSaveable { mutableStateOf(false) }
    Column {
        HorizontalDivider(Modifier.padding(bottom = 10.dp), color = HomeColors.Line)
        Text("Where this came from", style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(bottom = 4.dp))
        if (t.sources.isEmpty()) Text("Nothing recorded yet.", style = MaterialTheme.typography.bodySmall)
        t.sources.forEach { SourceRow(it) }
        if (t.links.isNotEmpty()) {
            Text("Matched with", style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(top = 10.dp, bottom = 4.dp))
            t.links.forEach { l ->
                Row(
                    Modifier.fillMaxWidth().clickable(enabled = l.entryId != null) { l.entryId?.let(onOpenEntry) }.padding(vertical = 6.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Column(Modifier.weight(1f)) {
                        Text(l.title, style = MaterialTheme.typography.bodyMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                        Text(
                            listOfNotNull(l.detail.ifBlank { null }, if (l.by == "you") "by you" else "by the agent").joinToString(" · "),
                            style = MaterialTheme.typography.bodySmall,
                            color = HomeColors.Muted,
                        )
                    }
                    if (l.entryId != null) Text("Open", style = MaterialTheme.typography.labelMedium, color = HomeColors.Accent)
                }
            }
        }
        if (t.entries.isNotEmpty()) {
            TextButton(onClick = { ledger = !ledger }, contentPadding = androidx.compose.foundation.layout.PaddingValues(0.dp)) {
                Text(if (ledger) "Hide ledger lines" else "Ledger lines (${t.entries.sumOf { it.postings.size }})", style = MaterialTheme.typography.labelMedium)
            }
            if (ledger) {
                t.entries.forEach { e -> for (p in e.postings) LedgerLine(p) }
                // Every edit is kept (the books are append-only); the lines above are where it all nets to.
                if (t.changes.size > 1) {
                    TextButton(onClick = { trail = !trail }, contentPadding = androidx.compose.foundation.layout.PaddingValues(0.dp)) {
                        Text(if (trail) "Hide changes" else "Show all changes (${t.changes.size})", style = MaterialTheme.typography.labelMedium)
                    }
                    if (trail) t.changes.forEach { c ->
                        Column(Modifier.padding(bottom = 6.dp)) {
                            val who = when (c.createdBy) { "user" -> "you"; "agent" -> "the agent"; else -> "" }
                            Text(listOfNotNull(c.date, c.label.ifBlank { c.narration }, who.ifBlank { null }).joinToString(" · "),
                                style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted)
                            for (p in c.postings) LedgerLine(p)
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun LedgerLine(p: money.agent.core.api.TxnPosting) {
    Row(Modifier.fillMaxWidth()) {
        Text(p.account, Modifier.weight(1f), style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace, maxLines = 1, overflow = TextOverflow.Ellipsis)
        Text(Money.display(p.amountPaise), style = MaterialTheme.typography.bodySmall, fontFamily = FontFamily.Monospace)
    }
}

@Composable
internal fun SourceRow(s: TxnSource) {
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

/** A Splitwise share someone else paid gets a category here (it then counts in that category's spending). */
@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun CategoryPart(v: TxnView, busy: Boolean, vm: TxnSourcesViewModel) {
    if (!v.splitwise) return
    Column(Modifier.fillMaxWidth(), verticalArrangement = Arrangement.spacedBy(6.dp)) {
        Text("What was it?", style = MaterialTheme.typography.titleSmall)
        Text(
            listOfNotNull("Your Splitwise share", v.categoryLabel?.let { "now $it" }).joinToString(" · "),
            style = MaterialTheme.typography.bodySmall,
            color = HomeColors.Muted,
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
            v.splitwiseNote?.let { Text(it, style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted) }
        }
    }
}

/** Any posted transaction can be put in a running budget. */
@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun PlanPart(v: TxnView, busy: Boolean, vm: TxnSourcesViewModel) {
    if (v.budgets.isEmpty()) return
    Column(Modifier.fillMaxWidth(), verticalArrangement = Arrangement.spacedBy(6.dp)) {
        Text("Count it in a budget", style = MaterialTheme.typography.titleSmall)
        FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            v.budgets.forEach { b ->
                val id = b.key.toLongOrNull() ?: return@forEach
                val inIt = id in v.contextIds
                FilterChip(selected = inIt, enabled = !busy, onClick = { vm.setBudget(id, !inIt, b.label) }, label = { Text(b.label) })
            }
        }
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
