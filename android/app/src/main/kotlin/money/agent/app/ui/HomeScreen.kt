package money.agent.app.ui

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.net.Uri
import androidx.compose.foundation.clickable
import androidx.compose.foundation.verticalScroll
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
import androidx.compose.material.icons.filled.Favorite
import androidx.compose.material.icons.filled.Settings
import androidx.compose.material.icons.filled.MoreVert
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material.icons.filled.Search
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

/**
 * Pages opened over the home screen; null is home. The menu lists those without a [parent]; the
 * rest open from Settings and go back to it. A page with [tabs] shows them as chips under its title.
 */
enum class Page(val title: String, val parent: Page? = null, val tabs: List<String> = emptyList()) {
    COMING_UP("Coming up", tabs = listOf("Next 30 days", "Bills and dues", "Subscriptions")),
    BUDGETS("Budgets and goals", tabs = listOf("Budgets", "Goals")),
    PEOPLE("People", tabs = listOf("Friends and family", "Staff", "Household cash")),
    ACCOUNTS("Accounts and cards"),
    INVEST("Investments"),
    FAMILY("Family info"),
    SETTINGS("Settings"),
    PHONE("This phone", SETTINGS),
    SOURCES("What's being read", SETTINGS),
    EMAIL("Mailboxes", SETTINGS),
    BACKFILL("Read past history", SETTINGS),
    DETAILS("My details", SETTINGS),
    CATEGORIES("Categories", SETTINGS),
    CAPTURED("Captured messages", SETTINGS),
}

/** What each menu entry says under its name. */
private val Page.note: String
    get() = when (this) {
        Page.COMING_UP -> "Bills, dues, subscriptions, next 30 days"
        Page.BUDGETS -> "Trips, events, savings goals"
        Page.PEOPLE -> "Who owes whom, loans, staff, pocket money"
        Page.ACCOUNTS -> "Banks, cards and wallets"
        Page.INVEST -> "Holdings, SIPs, dividends, AIS"
        Page.FAMILY -> "Who is who, claims, policies, nominees, papers"
        else -> ""
    }

/** Full screens drawn over home: Ask, the weekly review and History (opened on search or not). */
private enum class Overlay { ASK, REVIEW, HISTORY, SEARCH }

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun HomeScreen(vm: MainViewModel, openPage: (Page, Int?) -> Unit, openTxn: (entryId: Long?, proposalId: Long?) -> Unit = { _, _ -> }) {
    val ui by vm.home.collectAsStateWithLifecycle()
    val plans by vm.plans.collectAsStateWithLifecycle()
    val toast by vm.toast.collectAsStateWithLifecycle()
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val drawer = rememberDrawerState(DrawerValue.Closed)
    val snackbar = remember { SnackbarHostState() }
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
    var fundsOpen by remember { mutableStateOf<Long?>(null) }
    val undo by vm.undo.collectAsStateWithLifecycle()
    val questions by vm.cardQuestions.collectAsStateWithLifecycle()

    val lifecycle = LocalLifecycleOwner.current.lifecycle
    var setupMissing by remember { mutableStateOf(emptyList<String>()) }
    LaunchedEffect(Unit) {
        lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) { setupMissing = missingSetup(context); vm.refreshHome(); vm.refreshReview() }
    }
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
                "invest" -> openPage(Page.INVEST, null)
                "ahead" -> openPage(Page.COMING_UP, 0)
                "goals" -> openPage(Page.BUDGETS, 1)
                "details" -> openPage(Page.DETAILS, null)
                "family" -> openPage(Page.FAMILY, null)
                "people" -> openPage(Page.PEOPLE, 0)
                "sources" -> openPage(Page.SOURCES, null)
                "accounts" -> openPage(Page.ACCOUNTS, null)
                "spending" -> overlay = Overlay.REVIEW
                "funds" -> a.accountId?.let { fundsOpen = it }
                "payment" -> a.proposalId?.let { openTxn(null, it) }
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
            ModalDrawerSheet(drawerContainerColor = HomeColors.Ground) {
              Column(Modifier.verticalScroll(androidx.compose.foundation.rememberScrollState()).padding(bottom = 16.dp)) {
                MenuHeader(vm) { scope.launch { drawer.close() }; vm.syncNow(); vm.refreshHome() }
                // Spending first: the weekly review now, and where spend analytics land.
                MenuItem("Spending", "Your week, where money went, what changed", HomeIcons.Pie) {
                    scope.launch { drawer.close() }; overlay = Overlay.REVIEW
                }
                Page.entries.filter { it.parent == null && it != Page.SETTINGS }.forEach { p ->
                    MenuItem(p.title, p.note, p.icon) { scope.launch { drawer.close() }; openPage(p, null) }
                }
                HorizontalDivider(Modifier.padding(vertical = 8.dp, horizontal = 24.dp), color = HomeColors.Line)
                MenuItem(Page.SETTINGS.title, null, Icons.Default.Settings) { scope.launch { drawer.close() }; openPage(Page.SETTINGS, null) }
              }
            }
        },
    ) {
        Box(Modifier.fillMaxSize()) {
            Column(Modifier.fillMaxSize()) {
                TopBar(
                    onMenu = { scope.launch { drawer.open() } },
                    onSearch = { historyContext = null; overlay = Overlay.SEARCH },
                    onAsk = { askSeed = null; overlay = Overlay.ASK },
                    onHistory = { historyContext = null; overlay = Overlay.HISTORY },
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
                                    "people" -> openPage(Page.PEOPLE, 0)
                                    "context" -> { historyContext = g.contextId; overlay = Overlay.HISTORY }
                                    else -> { historyContext = null; overlay = Overlay.HISTORY }
                                }
                            }
                        }
                        val cards = ui.cards
                        if (setupMissing.isNotEmpty()) item { SetupStrip(setupMissing) { openPage(Page.PHONE, null) } }
                        review.review?.let { w -> item { WeekStrip(w) { overlay = Overlay.REVIEW } } }
                        item {
                            Row(Modifier.fillMaxWidth().padding(top = 4.dp), verticalAlignment = Alignment.CenterVertically) {
                                Text("Needs you", style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
                                if (ui.home != null) Text("  ·  ${cards.size}", style = MaterialTheme.typography.titleSmall, color = HomeColors.Muted)
                                Spacer(Modifier.weight(1f))
                                ui.asOf?.let { Text("Saved copy · as of ${asOfLabel(it)}", style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted) }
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
                                    menu = { CardMenu(c, vm) },
                                )
                            } else {
                                HomeCardView(c, ui.running, questions[c.id], menu = { CardMenu(c, vm) }, onUpdate = vm::updateNow, onReply = { text, remember ->
                                    if (c.reply != null) vm.replyTo(c, text, remember) else { askSeed = "About “${c.title}”: $text"; overlay = Overlay.ASK }
                                }) { a -> act(c, a) }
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
                    openBills = { overlay = null; openPage(Page.COMING_UP, 1) },
                )
                Overlay.HISTORY, Overlay.SEARCH -> HistoryScreen(vm, focusSearch = overlay == Overlay.SEARCH, contextId = historyContext, contexts = plans.contexts,
                    openTxn = openTxn, onAsk = { q -> askSeed = q; overlay = Overlay.ASK }) { overlay = null }
                null -> {}
            }
        }
    }

    if (dictating) DictateSheet(vm) { dictating = false; vm.refreshHome() }
    paying?.let { t -> PayDialog(t, onDismiss = { paying = null }) }
    editingAccount?.let { id -> AccountEditor(vm, id.takeIf { it > 0 }) { editingAccount = null } }
    fundsOpen?.let { id -> FundsSheet(vm, id, openTxn = { e -> openTxn(e, null) }) { fundsOpen = null } }
}

/** ☰, one "Search or ask" bar (a question typed there goes to Ask), Ask, and History. */
@Composable
private fun TopBar(onMenu: () -> Unit, onSearch: () -> Unit, onAsk: () -> Unit, onHistory: () -> Unit) {
    Row(Modifier.fillMaxWidth().padding(start = 8.dp, end = 8.dp, top = 8.dp, bottom = 8.dp), verticalAlignment = Alignment.CenterVertically) {
        IconButton(onClick = onMenu) { Icon(Icons.Default.Menu, contentDescription = "Menu") }
        Surface(
            onClick = onSearch,
            shape = RoundedCornerShape(24.dp),
            color = Color.White,
            modifier = Modifier.weight(1f).height(44.dp),
        ) {
            Row(Modifier.padding(start = 14.dp, end = 4.dp), verticalAlignment = Alignment.CenterVertically) {
                Icon(Icons.Default.Search, contentDescription = null, tint = HomeColors.Muted, modifier = Modifier.size(20.dp))
                Text("Search or ask", Modifier.padding(start = 10.dp).weight(1f), color = HomeColors.Muted, style = MaterialTheme.typography.bodyLarge)
                IconButton(onClick = onAsk, modifier = Modifier.size(36.dp)) {
                    Icon(HomeIcons.Sparkle, contentDescription = "Ask", tint = HomeColors.Accent, modifier = Modifier.size(20.dp))
                }
            }
        }
        IconButton(onClick = onHistory) { Icon(HomeIcons.History, contentDescription = "History") }
    }
}

/** The menu's top: the app's name and when this phone last synced; tap to sync now. */
@Composable
private fun MenuHeader(vm: MainViewModel, onSync: () -> Unit) {
    val busy by vm.busy.collectAsStateWithLifecycle()
    val waiting by vm.pendingEvents.collectAsStateWithLifecycle()
    Column(Modifier.fillMaxWidth().clickable(enabled = !busy, onClick = onSync).padding(start = 28.dp, end = 20.dp, top = 24.dp, bottom = 16.dp)) {
        Text("Money agent", style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
        val last = vm.settings.lastSyncMillis
        val ago = if (last == 0L) "Not synced yet" else "Synced ${asOfLabel(last)}"
        Text(
            if (busy) "Syncing…" else ago + (if (waiting > 0) " · $waiting to send" else "") + " · tap to sync",
            style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted,
        )
    }
}

@Composable
private fun MenuItem(title: String, note: String?, icon: ImageVector, onClick: () -> Unit) {
    NavigationDrawerItem(
        label = {
            Column(Modifier.padding(vertical = 4.dp)) {
                Text(title, style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.Medium)
                if (!note.isNullOrBlank()) Text(note, style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted, maxLines = 1, overflow = TextOverflow.Ellipsis)
            }
        },
        icon = { Icon(icon, contentDescription = null, tint = HomeColors.Ink) },
        selected = false,
        onClick = onClick,
        modifier = Modifier.padding(horizontal = 12.dp).height(if (note.isNullOrBlank()) 52.dp else 64.dp),
    )
}

/** First run, and whenever this phone loses a permission: what's still off, one tap to fix. */
@Composable
private fun SetupStrip(missing: List<String>, onOpen: () -> Unit) {
    Surface(onClick = onOpen, shape = RoundedCornerShape(16.dp), color = HomeColors.AccentSoft, modifier = Modifier.fillMaxWidth()) {
        Row(Modifier.padding(horizontal = 16.dp, vertical = 12.dp), verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text("Finish setting up this phone", style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold, color = HomeColors.Ink)
                Text("${missing.size} left: ${missing.joinToString(", ")}", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
            }
            Text("Fix", color = HomeColors.Accent, fontWeight = FontWeight.SemiBold)
        }
    }
}

private val Page.icon: ImageVector
    get() = when (this) {
        Page.COMING_UP -> HomeIcons.Week
        Page.BUDGETS -> HomeIcons.Wallet
        Page.PEOPLE -> HomeIcons.Group
        Page.ACCOUNTS -> HomeIcons.Bank
        Page.INVEST -> HomeIcons.Trend
        Page.FAMILY -> Icons.Default.Favorite
        else -> Icons.Default.Settings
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
private fun HomeCardView(c: HomeCard, running: String?, question: String?, menu: @Composable () -> Unit, onUpdate: () -> Unit, onReply: (String, Boolean) -> Unit, onAction: (CardAction) -> Unit) {
    Card(shape = RoundedCornerShape(20.dp), colors = CardDefaults.cardColors(containerColor = Color.White), modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(c.tag.uppercase(), style = MaterialTheme.typography.labelSmall, color = HomeColors.Accent, fontWeight = FontWeight.SemiBold, modifier = Modifier.weight(1f))
                ago(c.at)?.let { Text(it, style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted) }
                menu()
            }
            val t = c.txn
            if (t != null) {
                TxnHeader(t, null)
                Text(t.question, style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)
            } else {
                Text(c.title, style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold)
            }
            BlockList(c.blocks, onUpdate = onUpdate)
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
            // Every card takes words: to its own reply target, else to Ask about this card.
            ReplyBox(
                hint = c.reply?.placeholder ?: "Ask about this", enabled = running == null, onSend = { onReply(it, false) },
                secret = c.reply?.secret == true, rememberLabel = c.reply?.remember, onSendRemember = onReply,
            )
        }
    }
}

/**
 * A card's ⋮ menu: why it is where it is, and "Not useful" (fewer like it). A safety or deadline card
 * ([HomeCard.fixed]) and a payment can't be muted, only snoozed to a day.
 */
@Composable
private fun CardMenu(c: HomeCard, vm: MainViewModel) {
    var open by remember { mutableStateOf(false) }
    var why by remember { mutableStateOf(false) }
    Box {
        IconButton(onClick = { open = true }, modifier = Modifier.size(28.dp)) {
            Icon(Icons.Default.MoreVert, contentDescription = "More", tint = HomeColors.Muted, modifier = Modifier.size(18.dp))
        }
        DropdownMenu(expanded = open, onDismissRequest = { open = false }) {
            DropdownMenuItem(text = { Text("Why this card?") }, onClick = { open = false; why = true })
            if (!c.fixed && c.txn == null) {
                DropdownMenuItem(text = { Text("Not useful") }, onClick = { open = false; vm.notUseful(c) })
            }
            DropdownMenuItem(text = { Text("Remind me tomorrow") }, onClick = { open = false; vm.snoozeCard(c, 1) })
            DropdownMenuItem(text = { Text("Remind me in 3 days") }, onClick = { open = false; vm.snoozeCard(c, 3) })
            DropdownMenuItem(text = { Text("Remind me next week") }, onClick = { open = false; vm.snoozeCard(c, 7) })
        }
    }
    if (why) {
        androidx.compose.material3.AlertDialog(
            onDismissRequest = { why = false },
            confirmButton = { TextButton(onClick = { why = false }) { Text("OK") } },
            title = { Text("Why this card?") },
            text = {
                Text(
                    (c.why?.takeIf { it.isNotBlank() } ?: "It needs you.") +
                        if (c.fixed) ".\n\nCards like this can't be turned off, only snoozed to a day." else ".",
                )
            },
        )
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

/** "2:30 PM" today, else "9 Dec, 2:30 PM": when a saved copy of a screen was sent. */
internal fun asOfLabel(millis: Long): String {
    val t = java.time.Instant.ofEpochMilli(millis).atZone(java.time.ZoneId.systemDefault())
    val same = t.toLocalDate() == java.time.LocalDate.now()
    return t.format(java.time.format.DateTimeFormatter.ofPattern(if (same) "h:mm a" else "d MMM, h:mm a", java.util.Locale.ENGLISH))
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
    val Pie = icon(
        "Pie",
        "M11,2v20c-5.07,-0.5 -9,-4.79 -9,-10s3.93,-9.5 9,-10zM13.03,2v8.99L22,10.99c-0.47,-4.74 -4.24,-8.52 -8.97,-8.99zM13.03,13.01L13.03,22c4.74,-0.47 8.5,-4.25 8.97,-8.99h-8.97z",
    )
    val Group = icon(
        "Group",
        "M16,11c1.66,0 2.99,-1.34 2.99,-3S17.66,5 16,5c-1.66,0 -3,1.34 -3,3s1.34,3 3,3zM8,11c1.66,0 2.99,-1.34 2.99,-3S9.66,5 8,5C6.34,5 5,6.34 5,8s1.34,3 3,3zM8,13c-2.33,0 -7,1.17 -7,3.5V19h14v-2.5c0,-2.33 -4.67,-3.5 -7,-3.5zM16,13c-0.29,0 -0.62,0.02 -0.97,0.05 1.16,0.84 1.97,1.97 1.97,3.45V19h6v-2.5c0,-2.33 -4.67,-3.5 -7,-3.5z",
    )
    val Bank = icon(
        "Bank",
        "M4,10v7h3v-7L4,10zM10,10v7h3v-7h-3zM2,22h19v-3L2,19v3zM16,10v7h3v-7h-3zM11.5,1L2,6v2h19L21,6l-9.5,-5z",
    )
    val Trend = icon("Trend", "M16,6l2.29,2.29 -4.88,4.88 -4,-4L2,16.59 3.41,18l6,-6 4,4 6.3,-6.29L22,12V6z")
    val Wallet = icon(
        "Wallet",
        "M21,18v1c0,1.1 -0.9,2 -2,2H5c-1.11,0 -2,-0.9 -2,-2V5c0,-1.1 0.89,-2 2,-2h14c1.1,0 2,0.9 2,2v1h-9c-1.11,0 -2,0.9 -2,2v8c0,1.1 0.89,2 2,2h9zM12,16h10V8H12v8zM16,13.5c-0.83,0 -1.5,-0.67 -1.5,-1.5s0.67,-1.5 1.5,-1.5 1.5,0.67 1.5,1.5 -0.67,1.5 -1.5,1.5z",
    )
}
