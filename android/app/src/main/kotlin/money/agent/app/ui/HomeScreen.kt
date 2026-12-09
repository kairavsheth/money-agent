package money.agent.app.ui

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.net.Uri
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyRow
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Menu
import androidx.compose.material.icons.filled.Search
import androidx.compose.material3.Badge
import androidx.compose.material3.BadgedBox
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.DrawerValue
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.ModalDrawerSheet
import androidx.compose.material3.ModalNavigationDrawer
import androidx.compose.material3.NavigationDrawerItem
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.SnackbarDuration
import androidx.compose.material3.SnackbarHost
import androidx.compose.material3.SnackbarResult
import androidx.compose.material3.SnackbarHostState
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.material3.rememberDrawerState
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.graphics.vector.addPathNodes
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.repeatOnLifecycle
import kotlinx.coroutines.launch
import money.agent.app.nudge.ChangeActivity
import money.agent.core.Money
import money.agent.core.looksLikeQuestion
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.longOrNull
import money.agent.core.api.Answer
import money.agent.core.api.CardAction
import money.agent.core.api.Glance
import money.agent.core.api.GmailLinkRequest
import money.agent.core.api.HomeCard
import money.agent.core.api.MoneyContext
import money.agent.core.api.TimelineRow
import java.time.Duration
import java.time.LocalDate
import java.time.OffsetDateTime
import java.time.format.DateTimeFormatter

/** Colours of the home screen (see the approved mockup). */
object HomeColors {
    val Ground = Color(0xFFF4F3EF)
    val Ink = Color(0xFF17191E)
    val Muted = Color(0xFF5B606B)
    val Accent = Color(0xFF2B50D6)
    val AccentSoft = Color(0xFFE8EDFC)
    val Line = Color(0xFFD9D7D0)
}

/** Pages the menu opens over the home screen; null is home. */
enum class Page(val title: String) {
    ACCOUNTS("Accounts and cards"), PLANS("Plans, budgets and bills"), AHEAD("Money ahead and goals"), SUBSCRIPTIONS("Subscriptions and autopay"), INVEST("Investments and tax"), STAFF("Staff: cook, driver, help"), PEOPLE("People and Splitwise"), EMAIL("Email"), CAPTURED("Captured messages"), BACKFILL("Read past history"), SETUP("Settings")
}

private enum class Sheet { SEARCH, HISTORY, PENDING }

/** Full screens drawn over home: Ask and the weekly review. */
private enum class Overlay { ASK, REVIEW }

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun HomeScreen(vm: MainViewModel, openPage: (Page) -> Unit, openTxn: (entryId: Long?, proposalId: Long?) -> Unit = { _, _ -> }) {
    val ui by vm.home.collectAsStateWithLifecycle()
    val plans by vm.plans.collectAsStateWithLifecycle()
    val toast by vm.toast.collectAsStateWithLifecycle()
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val drawer = rememberDrawerState(DrawerValue.Closed)
    val snackbar = remember { SnackbarHostState() }
    var sheet by remember { mutableStateOf<Sheet?>(null) }
    var overlay by rememberSaveable { mutableStateOf<Overlay?>(null) }
    var askSeed by remember { mutableStateOf<String?>(null) }
    val review by vm.review.collectAsStateWithLifecycle()
    var historyContext by remember { mutableStateOf<Long?>(null) }
    // Contacts: asked for once, then every contact is imported so people can be picked on splits.
    val contactsAsk = androidx.activity.compose.rememberLauncherForActivityResult(
        androidx.activity.result.contract.ActivityResultContracts.RequestPermission(),
    ) { ok -> if (ok) vm.importContacts(force = true) }
    LaunchedEffect(Unit) {
        if (!money.agent.app.people.ContactBook.permitted(context) && !vm.settings.contactsAsked) {
            vm.settings.contactsAsked = true
            contactsAsk.launch(android.Manifest.permission.READ_CONTACTS)
        }
    }
    var dictating by remember { mutableStateOf(false) }
    var paying by remember { mutableStateOf<PayTarget?>(null) }
    var editingAccount by remember { mutableStateOf<Long?>(null) }
    val undo by vm.undo.collectAsStateWithLifecycle()
    val questions by vm.cardQuestions.collectAsStateWithLifecycle()
    val txnEdit by vm.txnEdit.collectAsStateWithLifecycle()

    val lifecycle = LocalLifecycleOwner.current.lifecycle
    LaunchedEffect(Unit) { lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) { vm.refreshHome(); vm.refreshReview() } }
    LaunchedEffect(toast) {
        toast?.let { snackbar.showSnackbar(it); vm.toast.value = null }
    }
    LaunchedEffect(undo) {
        val u = undo ?: return@LaunchedEffect
        val r = snackbar.showSnackbar(u.message, actionLabel = "Undo", duration = SnackbarDuration.Short)
        if (r == SnackbarResult.ActionPerformed) {
            if (u.restoreAccountId != null) vm.restoreAccount(u.restoreAccountId) else vm.undoFile(u.cardId)
        }
        vm.undo.value = null
    }
    LaunchedEffect(Unit) { vm.loadCategories() }

    fun act(card: HomeCard, a: CardAction) {
        when (a.type) {
            CardAction.CALL, CardAction.SNOOZE -> vm.runAction(card, a)
            CardAction.CHANGE -> a.proposalId?.let { context.startActivity(ChangeActivity.intent(context, null, it, card.title)) }
            CardAction.PAY -> if (a.vpa != null) {
                // "Approve & pay": the card's call (approve) runs first, then the UPI app opens.
                if (a.path != null) vm.runAction(card, a.copy(type = CardAction.CALL, clears = false, done = null))
                paying = PayTarget(a.vpa!!, a.payee.orEmpty(), a.amountPaise ?: 0, a.note.orEmpty())
            }
            CardAction.COPY -> {
                context.getSystemService(ClipboardManager::class.java).setPrimaryClip(ClipData.newPlainText(card.title, a.text.orEmpty()))
                vm.toast.value = a.done ?: "Copied"
            }
            CardAction.SHARE -> a.text?.let { t ->
                val send = Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, t)
                if (runCatching { context.startActivity(Intent.createChooser(send, a.label)) }.isFailure) vm.toast.value = "No app to send it with"
            }
            CardAction.EDIT_ACCOUNT -> { vm.refreshAccounts(); editingAccount = a.accountId ?: 0L }
            CardAction.CALENDAR -> a.date?.let { d ->
                if (!addToCalendar(context, a.text ?: card.title, d, a.note)) vm.toast.value = "No calendar app on this phone"
            }
            CardAction.EMAIL -> if (composeEmail(context, a.to.orEmpty(), a.subject.orEmpty(), a.text.orEmpty())) {
                vm.toast.value = a.done ?: "Opened in your mail app"
            } else {
                val all = listOfNotNull(a.to?.takeIf { it.isNotBlank() }?.let { "To: $it" }, a.subject, a.text).joinToString("\n\n")
                context.getSystemService(ClipboardManager::class.java).setPrimaryClip(ClipData.newPlainText(card.title, all))
                vm.toast.value = "No mail app on this phone. The email is copied"
            }
            CardAction.OPEN -> when (a.page) {
                "invest" -> openPage(Page.INVEST)
                "ahead" -> openPage(Page.AHEAD)
            }
            CardAction.LINK_SPLITWISE -> vm.linkSplitwise { url -> openUrl(context, url) }
            CardAction.LINK_GMAIL -> {
                val id = (a.body as? JsonObject)?.get("connection_id")?.jsonPrimitive?.longOrNull
                vm.linkGmail(GmailLinkRequest(connectionId = id)) { url -> openUrl(context, url) }
            }
        }
    }

    ModalNavigationDrawer(
        drawerState = drawer,
        drawerContent = {
            ModalDrawerSheet {
                Text("Money agent", Modifier.padding(start = 28.dp, top = 24.dp, bottom = 12.dp), style = MaterialTheme.typography.titleLarge)
                Page.entries.forEach { p ->
                    NavigationDrawerItem(
                        label = { Text(p.title) },
                        selected = false,
                        onClick = { scope.launch { drawer.close() }; openPage(p) },
                        modifier = Modifier.padding(horizontal = 12.dp),
                    )
                }
                HorizontalDivider(Modifier.padding(vertical = 8.dp, horizontal = 24.dp))
                NavigationDrawerItem(
                    label = { Text("Ask") },
                    icon = { Icon(HomeIcons.Sparkle, contentDescription = null) },
                    selected = false,
                    onClick = { scope.launch { drawer.close() }; askSeed = null; overlay = Overlay.ASK },
                    modifier = Modifier.padding(horizontal = 12.dp),
                )
                NavigationDrawerItem(
                    label = { Text("Your week") },
                    icon = { Icon(HomeIcons.Week, contentDescription = null) },
                    selected = false,
                    onClick = { scope.launch { drawer.close() }; overlay = Overlay.REVIEW },
                    modifier = Modifier.padding(horizontal = 12.dp),
                )
                HorizontalDivider(Modifier.padding(vertical = 8.dp, horizontal = 24.dp))
                NavigationDrawerItem(
                    label = { Text("Sync now") },
                    selected = false,
                    onClick = { scope.launch { drawer.close() }; vm.syncNow(); vm.refreshHome() },
                    modifier = Modifier.padding(horizontal = 12.dp),
                )
            }
        },
    ) {
        Box(Modifier.fillMaxSize()) {
            Column(Modifier.fillMaxSize()) {
                TopBar(
                    pending = vm.pendingCount,
                    onMenu = { scope.launch { drawer.open() } },
                    onAsk = { askSeed = null; overlay = Overlay.ASK },
                    onSearch = { historyContext = null; sheet = Sheet.SEARCH },
                    onHistory = { historyContext = null; sheet = Sheet.HISTORY },
                    onPending = { sheet = Sheet.PENDING },
                )
                PullToRefreshBox(isRefreshing = ui.loading && ui.home != null, onRefresh = { vm.refreshHome() }, modifier = Modifier.weight(1f)) {
                    LazyColumn(
                        Modifier.fillMaxSize(),
                        contentPadding = PaddingValues(start = 20.dp, end = 20.dp, bottom = 120.dp),
                        verticalArrangement = Arrangement.spacedBy(12.dp),
                    ) {
                        item {
                            GlanceRow(ui.home?.glance.orEmpty()) { g ->
                                when (g.key) {
                                    "people" -> openPage(Page.PEOPLE)
                                    "context" -> { historyContext = g.contextId; sheet = Sheet.HISTORY }
                                    else -> { historyContext = null; sheet = Sheet.HISTORY }
                                }
                            }
                        }
                        val cards = ui.cards
                        review.review?.let { w -> item { WeekStrip(w) { overlay = Overlay.REVIEW } } }
                        item {
                            Row(Modifier.fillMaxWidth().padding(top = 4.dp), verticalAlignment = Alignment.CenterVertically) {
                                Text("Needs you", style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
                                if (ui.home != null) Text("  ·  ${cards.size}", style = MaterialTheme.typography.titleSmall, color = HomeColors.Muted)
                                Spacer(Modifier.weight(1f))
                                if (ui.loading && ui.home == null) CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                            }
                        }
                        ui.error?.let { e -> item { Text(e, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall) } }
                        items(cards, key = { it.id }) { c ->
                            val t = c.txn
                            val busy = ui.running?.startsWith(c.id + "/") == true
                            if (t != null && t.editable) {
                                TxnCardView(
                                    tag = c.tag,
                                    at = c.at,
                                    txn = t,
                                    busy = busy,
                                    question = questions[c.id],
                                    allCategories = vm.allCategories,
                                    onFile = { ans, done -> vm.fileCard(c, ans, done) },
                                    onReply = { text -> vm.replyToCard(c, t.proposalId, text) },
                                    onReject = { vm.fileCard(c, Answer(t.proposalId, Answer.REJECT, note = "not a payment"), "Left out: not a payment") },
                                    onOpenTxn = { openTxn(null, t.proposalId) },
                                    onReplyFills = { text, fills, onNext -> vm.replyToCard(c, t.proposalId, text, fills, onNext) },
                                )
                            } else {
                                HomeCardView(c, ui.running, questions[c.id], onReply = { text -> vm.replyTo(c, text) }) { a -> act(c, a) }
                            }
                        }
                        if (ui.home != null && cards.isEmpty()) item { CaughtUp() }
                    }
                }
            }
            SnackbarHost(snackbar, Modifier.align(Alignment.BottomCenter).padding(bottom = 96.dp))
            MicDock(Modifier.align(Alignment.BottomCenter)) { dictating = true }
            when (overlay) {
                Overlay.ASK -> AskScreen(vm, askSeed, openTxn) { overlay = null; askSeed = null }
                Overlay.REVIEW -> ReviewScreen(
                    vm, openTxn,
                    onAsk = { q -> askSeed = q; overlay = Overlay.ASK },
                    onDecisions = { overlay = null },
                    onClose = { overlay = null },
                )
                null -> {}
            }
        }
    }

    when (sheet) {
        Sheet.SEARCH, Sheet.HISTORY -> HistorySheet(vm, focusSearch = sheet == Sheet.SEARCH, contextId = historyContext, contexts = plans.contexts, openTxn = openTxn,
            onAsk = { q -> sheet = null; askSeed = q; overlay = Overlay.ASK }) { sheet = null }
        Sheet.PENDING -> PendingSheet(vm, plans, openPage = { sheet = null; openPage(it) }) { sheet = null }
        null -> {}
    }
    if (dictating) DictateSheet(vm) { dictating = false; vm.refreshHome() }
    paying?.let { t -> PayDialog(t, onDismiss = { paying = null }) }
    editingAccount?.let { id -> AccountEditor(vm, id.takeIf { it > 0 }) { editingAccount = null } }
    txnEdit?.let { e -> TxnEditSheet(vm, e, openTxn) }
}

/** A filed payment opened from History: the same card, to change what it was, who it was for or its note. */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun TxnEditSheet(vm: MainViewModel, e: MainViewModel.TxnEdit, openTxn: (Long?, Long?) -> Unit) {
    ModalBottomSheet(onDismissRequest = { vm.closeTxn() }, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true), containerColor = HomeColors.Ground) {
        Column(Modifier.fillMaxWidth().padding(start = 20.dp, end = 20.dp, bottom = 32.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            Text("Change this payment", style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
            e.error?.let { Text(it, color = MaterialTheme.colorScheme.error) }
            val t = e.txn
            if (t == null) {
                if (e.error == null) CircularProgressIndicator(Modifier.padding(16.dp))
            } else {
                TxnCardView(
                    tag = if (t.filed) "Filed" else "New spend",
                    at = t.at,
                    txn = t.copy(guessed = false),
                    busy = e.busy,
                    question = e.question,
                    allCategories = vm.allCategories,
                    onFile = { ans, done -> vm.refileTxn(ans, done.replace("Filed as", "Now")) },
                    onReply = { vm.replyToTxn(it) },
                    onReject = null,
                    onOpenTxn = { openTxn(null, t.proposalId) },
                    onReplyFills = { text, fills, onNext -> vm.replyToTxn(text, fills, onNext) },
                )
                TextButton(onClick = { openTxn(null, t.proposalId) }) { Text("Comments and where it came from") }
            }
        }
    }
}

@Composable
private fun TopBar(pending: Int, onMenu: () -> Unit, onAsk: () -> Unit, onSearch: () -> Unit, onHistory: () -> Unit, onPending: () -> Unit) {
    Row(Modifier.fillMaxWidth().padding(horizontal = 8.dp, vertical = 8.dp), verticalAlignment = Alignment.CenterVertically) {
        IconButton(onClick = onMenu) { Icon(Icons.Default.Menu, contentDescription = "Menu") }
        Spacer(Modifier.weight(1f))
        IconButton(onClick = onAsk) { Icon(HomeIcons.Sparkle, contentDescription = "Ask", tint = HomeColors.Accent) }
        IconButton(onClick = onSearch) { Icon(Icons.Default.Search, contentDescription = "Search or ask") }
        IconButton(onClick = onHistory) { Icon(HomeIcons.History, contentDescription = "History") }
        IconButton(onClick = onPending, modifier = Modifier.semantics { contentDescription = "Pending, $pending" }) {
            BadgedBox(badge = { if (pending > 0) Badge(containerColor = HomeColors.Accent) { Text("$pending") } }) {
                Icon(HomeIcons.Hourglass, contentDescription = null)
            }
        }
    }
}

@Composable
private fun GlanceRow(list: List<Glance>, onOpen: (Glance) -> Unit) {
    if (list.isEmpty()) return
    LazyRow(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
        items(list, key = { it.key }) { g ->
            Card(
                onClick = { onOpen(g) },
                shape = RoundedCornerShape(16.dp),
                colors = CardDefaults.cardColors(containerColor = Color.White),
                modifier = Modifier.width(if (g.key == "context") 172.dp else 140.dp),
            ) {
                Column(Modifier.padding(horizontal = 14.dp, vertical = 12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
                    Text(g.label, style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    val value = when (g.key) {
                        "people" -> if (g.valuePaise < 0) "−" + rupees(-g.valuePaise) else rupees(g.valuePaise)
                        else -> rupees(g.valuePaise)
                    }
                    Row(verticalAlignment = Alignment.Bottom) {
                        Text(value, style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.Bold)
                        g.budgetPaise?.let { Text(" of ${rupeesShort(it)}", style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted) }
                    }
                    val budget = g.budgetPaise
                    if (budget != null && budget > 0) {
                        LinearProgressIndicator(
                            progress = { (g.valuePaise.toFloat() / budget).coerceIn(0f, 1f) },
                            modifier = Modifier.fillMaxWidth().height(6.dp),
                            color = HomeColors.Accent,
                            trackColor = HomeColors.AccentSoft,
                            drawStopIndicator = {},
                        )
                    } else {
                        g.note?.let { Text(it, style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted, maxLines = 1) }
                    }
                }
            }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun HomeCardView(c: HomeCard, running: String?, question: String?, onReply: (String) -> Unit, onAction: (CardAction) -> Unit) {
    Card(shape = RoundedCornerShape(20.dp), colors = CardDefaults.cardColors(containerColor = Color.White), modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(c.tag.uppercase(), style = MaterialTheme.typography.labelSmall, color = HomeColors.Accent, fontWeight = FontWeight.SemiBold, modifier = Modifier.weight(1f))
                ago(c.at)?.let { Text(it, style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted) }
            }
            val t = c.txn
            if (t != null) {
                TxnHeader(t, null)
                Text(t.question, style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
            } else {
                Text(c.title, style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
                c.body?.takeIf { it.isNotBlank() }?.let { Text(it, style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted) }
            }
            FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                c.actions.forEach { a ->
                    val busy = running == "${c.id}/${a.label}"
                    val enabled = running == null
                    if (a.primary) {
                        Button(onClick = { onAction(a) }, enabled = enabled, colors = androidx.compose.material3.ButtonDefaults.buttonColors(containerColor = HomeColors.Ink)) {
                            if (busy) CircularProgressIndicator(Modifier.size(16.dp), color = Color.White, strokeWidth = 2.dp) else Text(a.label)
                        }
                    } else {
                        OutlinedButton(onClick = { onAction(a) }, enabled = enabled) {
                            if (busy) CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp) else Text(a.label, color = HomeColors.Ink)
                        }
                    }
                }
            }
            question?.let { Text(it, style = MaterialTheme.typography.bodyMedium, color = HomeColors.Accent) }
            c.reply?.let { r -> ReplyBox(hint = r.placeholder ?: "Or answer in your own words", enabled = running == null, onSend = onReply) }
        }
    }
}

@Composable
private fun CaughtUp() {
    Card(shape = RoundedCornerShape(20.dp), colors = CardDefaults.cardColors(containerColor = Color.White), modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.fillMaxWidth().padding(vertical = 28.dp, horizontal = 16.dp), horizontalAlignment = Alignment.CenterHorizontally) {
            Text("All caught up", style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
            Text("New payments and reminders show up here.", style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted)
        }
    }
}

@Composable
private fun MicDock(modifier: Modifier, onTap: () -> Unit) {
    Surface(color = HomeColors.Ground, modifier = modifier.fillMaxWidth()) {
        Surface(
            onClick = onTap,
            shape = RoundedCornerShape(32.dp),
            color = HomeColors.Accent,
            modifier = Modifier.padding(start = 20.dp, end = 20.dp, top = 12.dp, bottom = 20.dp).fillMaxWidth().height(64.dp),
        ) {
            Row(Modifier.padding(horizontal = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                Surface(shape = CircleShape, color = Color.White, modifier = Modifier.size(48.dp)) {
                    Box(contentAlignment = Alignment.Center) { Icon(HomeIcons.Mic, contentDescription = null, tint = HomeColors.Accent) }
                }
                Column(Modifier.padding(start = 14.dp)) {
                    Text("Tell me anything", color = Color.White, style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
                    Text("“600 cash for the auto, split with Rohan”", color = Color(0xFFDCE3FF), style = MaterialTheme.typography.labelMedium, maxLines = 1)
                }
            }
        }
    }
}

// ---- Search and History ----

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun HistorySheet(vm: MainViewModel, focusSearch: Boolean, contextId: Long?, contexts: List<MoneyContext>, openTxn: (Long?, Long?) -> Unit, onAsk: (String) -> Unit, onClose: () -> Unit) {
    val h by vm.history.collectAsStateWithLifecycle()
    var text by remember { mutableStateOf("") }
    var ctx by remember { mutableStateOf(contextId) }
    var kind by remember { mutableStateOf<String?>(null) }
    val focus = remember { FocusRequester() }
    LaunchedEffect(Unit) {
        vm.search("", ctx)
        if (focusSearch) runCatching { focus.requestFocus() }
    }
    val rows = h.rows.filter { kind == null || it.kind == kind }
    ModalBottomSheet(onDismissRequest = onClose, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true), containerColor = HomeColors.Ground) {
        Column(Modifier.fillMaxWidth().padding(horizontal = 20.dp)) {
            Text(if (focusSearch) "Search or ask" else "History", style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
            Spacer(Modifier.height(10.dp))
            OutlinedTextField(
                value = text,
                onValueChange = { text = it },
                singleLine = true,
                placeholder = { Text("Swiggy, Goa trip, or “how much on food this month?”") },
                leadingIcon = { Icon(Icons.Default.Search, contentDescription = null) },
                trailingIcon = { if (text.isNotEmpty()) IconButton(onClick = { text = ""; vm.search("", ctx) }) { Icon(Icons.Default.Close, contentDescription = "Clear") } },
                keyboardOptions = KeyboardOptions(imeAction = ImeAction.Search),
                keyboardActions = KeyboardActions(onSearch = { if (looksLikeQuestion(text)) onAsk(text.trim()) else vm.search(text, ctx) }),
                modifier = Modifier.fillMaxWidth().focusRequester(focus),
            )
            LazyRow(horizontalArrangement = Arrangement.spacedBy(8.dp), modifier = Modifier.padding(vertical = 8.dp)) {
                item { FilterChip(selected = kind == null && ctx == null, onClick = { kind = null; if (ctx != null) { ctx = null; vm.search(text, null) } }, label = { Text("All") }) }
                item { FilterChip(selected = kind == "spend", onClick = { kind = if (kind == "spend") null else "spend" }, label = { Text("Spent") }) }
                item { FilterChip(selected = kind == "income", onClick = { kind = if (kind == "income") null else "income" }, label = { Text("Money in") }) }
                items(contexts.filter { it.status == MoneyContext.ACTIVE }, key = { it.id }) { c ->
                    FilterChip(selected = ctx == c.id, onClick = { ctx = if (ctx == c.id) null else c.id; vm.search(text, ctx) }, label = { Text(c.name) })
                }
            }
        }
        LazyColumn(
            Modifier.fillMaxWidth(),
            contentPadding = PaddingValues(start = 20.dp, end = 20.dp, bottom = 32.dp),
            verticalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            h.error?.let { e -> item { Text(e, color = MaterialTheme.colorScheme.error) } }
            if (h.loading && h.rows.isEmpty()) item { CircularProgressIndicator(Modifier.padding(16.dp)) }
            if (!h.loading && rows.isEmpty() && h.error == null) {
                item { Text(if (h.query.isEmpty()) "No transactions yet in this period." else "Nothing matches “${h.query}”.", color = HomeColors.Muted) }
            }
            var lastDate = ""
            rows.forEach { r ->
                if (r.date != lastDate) {
                    lastDate = r.date
                    item(key = "d" + r.date) { Text(dayLabel(r.date), style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted, modifier = Modifier.padding(top = 8.dp)) }
                }
                item(key = r.key) { TxnRow(r, onSources = { openTxn(r.entryId, null) }) { r.proposalId?.let { vm.openTxn(it) } } }
            }
            if (h.nextBefore != null && h.rows.isNotEmpty()) {
                item {
                    TextButton(onClick = { vm.loadOlder() }, enabled = !h.loading, modifier = Modifier.fillMaxWidth()) {
                        Text(if (h.loading) "Loading…" else "Show older")
                    }
                }
            }
        }
    }
}

/** One transaction; [compact] sits inside another card (Ask's citations, the weekly review). */
@Composable
internal fun TxnRow(r: TimelineRow, onSources: () -> Unit, compact: Boolean = false, onOpen: () -> Unit) {
    // A payment the member can't edit opens where it came from instead.
    Surface(shape = RoundedCornerShape(14.dp), color = if (compact) Color.Transparent else Color.White, modifier = Modifier.fillMaxWidth(), onClick = if (r.proposalId != null) onOpen else onSources) {
        Row(Modifier.padding(horizontal = if (compact) 12.dp else 14.dp, vertical = if (compact) 9.dp else 12.dp), verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(r.narration, style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.Medium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                // A split payment shows what left the account (what the bank and the card SMS say);
                // the member's own share, what counts in their spending, goes with it.
                val split = when {
                    r.splitwisePaise > 0 && r.kind == "spend" -> "your share " + rupees(kotlin.math.abs(r.amountPaise)) + " · " + rupees(r.splitwisePaise) + " on Splitwise"
                    r.splitwisePaise > 0 -> rupees(r.splitwisePaise) + " on Splitwise"
                    r.splitwisePaise < 0 -> "Splitwise settle-up"
                    else -> null
                }
                val meta = listOfNotNull(if (compact) dayLabel(r.date) else null, r.category.ifEmpty { if (r.kind == "transfer") "Transfer" else "" }, r.account, split) + r.contexts
                Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                    Text(meta.filter { it.isNotBlank() }.joinToString(" · "), style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted,
                        maxLines = 1, overflow = TextOverflow.Ellipsis, modifier = Modifier.weight(1f, fill = false))
                    SourceIcons(r.sources, r.place, onClick = onSources)
                    if (r.comments > 0) {
                        Text("💬 ${r.comments}", style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted,
                            modifier = Modifier.clickable(onClick = onSources))
                    }
                }
            }
            val sign = when { r.amountPaise < 0 -> "−"; r.kind == "income" -> "+"; else -> "" }
            Text(sign + rupees(r.paidPaise), style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.SemiBold,
                color = if (r.kind == "income") Color(0xFF1B6B3A) else HomeColors.Ink)
        }
    }
}

// ---- Pending ----

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun PendingSheet(vm: MainViewModel, plans: MainViewModel.Plans, openPage: (Page) -> Unit, onClose: () -> Unit) {
    LaunchedEffect(Unit) { vm.refreshPlans() }
    val waiting = plans.obligations.filter { it.status in OPEN_OBLIGATION }
    ModalBottomSheet(onDismissRequest = onClose, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true), containerColor = HomeColors.Ground) {
        LazyColumn(contentPadding = PaddingValues(start = 20.dp, end = 20.dp, bottom = 32.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            item {
                Text("Pending", style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
                Text("Open, but not waiting on you right now. Anything that needs a tap moves to the home screen.", style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted)
            }
            if (!plans.loaded) item { CircularProgressIndicator(Modifier.padding(16.dp)) }
            if (plans.loaded && waiting.isEmpty() && plans.deadlines.isEmpty() && plans.floats.isEmpty() && plans.bills.isEmpty()) {
                item { Text("Nothing pending.", color = HomeColors.Muted, modifier = Modifier.padding(vertical = 8.dp)) }
            }
            if (waiting.isNotEmpty()) {
                item { Group("Waiting on others") }
                items(waiting, key = { "o${it.id}" }) { o ->
                    PendingRow(
                        o.title.ifBlank { o.counterparty ?: o.kind.replace('_', ' ') },
                        listOfNotNull(KINDS_OBLIGATION[o.kind] ?: o.kind.replace('_', ' '), o.dueBy?.let { "due ${dayLabel(it)}" }, if (o.status == "escalated") "overdue" else null).joinToString(" · "),
                        o.expectedPaise,
                    )
                }
            }
            val coming = plans.deadlines.sortedBy { it.dueOn }
            val bills = plans.bills.sortedBy { it.nextDueOn ?: "9999" }
            if (coming.isNotEmpty() || bills.isNotEmpty()) {
                item { Group("Coming up") }
                items(coming, key = { "d${it.id}" }) { d -> PendingRow(d.title, "due ${dayLabel(d.dueOn)}", d.amountPaise) }
                items(bills, key = { "b${it.id}" }) { b -> PendingRow(b.name, b.nextDueOn?.let { "due ${dayLabel(it)}" } ?: "${b.cadence}, day ${b.dueDay}", b.expectedPaise ?: b.lastPaidPaise) }
            }
            if (plans.floats.isNotEmpty()) {
                item { Group("Cash with people") }
                items(plans.floats, key = { "f${it.id}" }) { f -> PendingRow(vm.memberName(f.holderMemberId), "${rupees(f.leftPaise)} left of ${rupees(f.amountPaise)}", null) }
            }
            item {
                Row(Modifier.padding(top = 12.dp), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    OutlinedButton(onClick = { openPage(Page.PLANS) }) { Text("Plans and bills") }
                    OutlinedButton(onClick = { openPage(Page.PEOPLE) }) { Text("People") }
                }
            }
        }
    }
}

@Composable
private fun Group(text: String) =
    Text(text, style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted, modifier = Modifier.padding(top = 12.dp))

@Composable
private fun PendingRow(title: String, meta: String, paise: Long?) {
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Row(Modifier.padding(horizontal = 14.dp, vertical = 12.dp), verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(title, style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.Medium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                if (meta.isNotBlank()) Text(meta, style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted)
            }
            paise?.let { Text(rupees(it), style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.SemiBold) }
        }
    }
}

// ---- Helpers ----

/** ₹1,240 (paise only when there are some). */
fun rupees(paise: Long): String = Money.display(paise).removeSuffix(".00")

/** ₹25k, ₹1.2L: for tight spaces. */
fun rupeesShort(paise: Long): String {
    val r = paise / 100
    return when {
        r >= 1_00_000 -> "₹" + "%.1f".format(r / 1_00_000.0).removeSuffix(".0") + "L"
        r >= 1_000 -> "₹" + "%.1f".format(r / 1_000.0).removeSuffix(".0") + "k"
        else -> "₹$r"
    }
}

internal fun ago(at: String?): String? {
    val t = at?.let { runCatching { OffsetDateTime.parse(it) }.getOrNull() } ?: return null
    val d = Duration.between(t, OffsetDateTime.now())
    return when {
        d.isNegative || d.toMinutes() < 1 -> "just now"
        d.toMinutes() < 60 -> "${d.toMinutes()} min ago"
        d.toHours() < 24 -> "${d.toHours()} h ago"
        d.toDays() < 7 -> "${d.toDays()} d ago"
        else -> t.format(DateTimeFormatter.ofPattern("d MMM"))
    }
}

internal fun dayLabel(date: String): String {
    val d = runCatching { LocalDate.parse(date.take(10)) }.getOrNull() ?: return date
    val today = LocalDate.now()
    return when (d) {
        today -> "Today"
        today.minusDays(1) -> "Yesterday"
        today.plusDays(1) -> "Tomorrow"
        else -> d.format(DateTimeFormatter.ofPattern(if (d.year == today.year) "EEE d MMM" else "d MMM yyyy"))
    }
}

internal fun openUrl(context: Context, url: String): Boolean =
    runCatching { context.startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(url))) }.isSuccess

/**
 * Opens the phone's mail app on a new email with [to], [subject] and [body] filled in. Only mail apps answer a
 * mailto: link; the member reads, edits and sends it there, so nothing leaves the phone without them. The fields go
 * both in the link and as extras, since mail apps differ in which they read.
 */
internal fun composeEmail(context: Context, to: String, subject: String, body: String): Boolean {
    val uri = Uri.parse("mailto:" + Uri.encode(to, "@+") + "?subject=" + Uri.encode(subject) + "&body=" + Uri.encode(body))
    val intent = Intent(Intent.ACTION_SENDTO, uri).apply {
        if (to.isNotBlank()) putExtra(Intent.EXTRA_EMAIL, arrayOf(to))
        putExtra(Intent.EXTRA_SUBJECT, subject)
        putExtra(Intent.EXTRA_TEXT, body)
    }
    return runCatching { context.startActivity(intent) }.isSuccess
}

/**
 * Opens the phone's calendar app on a new all-day event for [date] (YYYY-MM-DD). Nothing is written
 * until the member saves it there; no calendar permission or Google access is needed. [rrule] repeats it.
 */
internal fun addToCalendar(context: Context, title: String, date: String, note: String? = null, rrule: String? = null): Boolean {
    val day = runCatching { java.time.LocalDate.parse(date) }.getOrNull() ?: return false
    // All-day events are stored at UTC midnight.
    val start = day.atStartOfDay(java.time.ZoneOffset.UTC).toInstant().toEpochMilli()
    val intent = Intent(Intent.ACTION_INSERT, android.provider.CalendarContract.Events.CONTENT_URI)
        .putExtra(android.provider.CalendarContract.EXTRA_EVENT_BEGIN_TIME, start)
        .putExtra(android.provider.CalendarContract.EXTRA_EVENT_END_TIME, start + 86_400_000L)
        .putExtra(android.provider.CalendarContract.EXTRA_EVENT_ALL_DAY, true)
        .putExtra(android.provider.CalendarContract.Events.TITLE, title)
    if (!note.isNullOrBlank()) intent.putExtra(android.provider.CalendarContract.Events.DESCRIPTION, note)
    if (!rrule.isNullOrBlank()) intent.putExtra(android.provider.CalendarContract.Events.RRULE, rrule)
    return runCatching { context.startActivity(intent) }.isSuccess
}

/** The calendar repeat rule for a deadline's recurrence or a bill's cadence. */
internal fun repeatRule(every: String?): String? = when (every) {
    "monthly" -> "FREQ=MONTHLY"
    "bimonthly" -> "FREQ=MONTHLY;INTERVAL=2"
    "quarterly" -> "FREQ=MONTHLY;INTERVAL=3"
    "half_yearly" -> "FREQ=MONTHLY;INTERVAL=6"
    "yearly" -> "FREQ=YEARLY"
    else -> null
}

/** Icons the core icon set doesn't have (Material Icons paths, Apache 2.0). */
object HomeIcons {
    private fun icon(name: String, d: String) = ImageVector.Builder(name, 24.dp, 24.dp, 24f, 24f)
        .addPath(addPathNodes(d), fill = SolidColor(Color.Black)).build()

    val Mic = icon(
        "Mic",
        "M12,14c1.66,0 2.99,-1.34 2.99,-3L15,5c0,-1.66 -1.34,-3 -3,-3S9,3.34 9,5v6c0,1.66 1.34,3 3,3zM17.3,11c0,3 -2.54,5.1 -5.3,5.1S6.7,14 6.7,11L5,11c0,3.41 2.72,6.23 6,6.72L11,21h2v-3.28c3.28,-0.48 6,-3.3 6,-6.72h-1.7z",
    )
    val History = icon(
        "History",
        "M13,3c-4.97,0 -9,4.03 -9,9L1,12l3.89,3.89 0.07,0.14L9,12L6,12c0,-3.87 3.13,-7 7,-7s7,3.13 7,7 -3.13,7 -7,7c-1.93,0 -3.68,-0.79 -4.94,-2.06l-1.42,1.42C8.27,19.99 10.51,21 13,21c4.97,0 9,-4.03 9,-9s-4.03,-9 -9,-9zM12,8v5l4.28,2.54 0.72,-1.21 -3.5,-2.08L13.5,8L12,8z",
    )
    val Sparkle = icon(
        "Sparkle",
        "M19,9l1.25,-2.75L23,5l-2.75,-1.25L19,1l-1.25,2.75L15,5l2.75,1.25L19,9zM11.5,9.5L9,4L6.5,9.5L1,12l5.5,2.5L9,20l2.5,-5.5L17,12L11.5,9.5zM19,15l-1.25,2.75L15,19l2.75,1.25L19,23l1.25,-2.75L23,19l-2.75,-1.25L19,15z",
    )
    val Week = icon(
        "Week",
        "M9,11H7v2h2v-2zM13,11h-2v2h2v-2zM17,11h-2v2h2v-2zM19,4h-1V2h-2v2H8V2H6v2H5c-1.11,0 -1.99,0.9 -1.99,2L3,20c0,1.1 0.89,2 2,2h14c1.1,0 2,-0.9 2,-2V6c0,-1.1 -0.9,-2 -2,-2zM19,20H5V9h14v11z",
    )
    val Hourglass = icon(
        "Hourglass",
        "M6,2v6h0.01L6,8.01 10,12l-4,4 0.01,0.01H6V22h12v-5.99h-0.01L18,16l-4,-4 4,-3.99 -0.01,-0.01H18V2H6zM16,16.5V20H8v-3.5l4,-4 4,4zM12,11.5l-4,-4V4h8v3.5l-4,4z",
    )
}
