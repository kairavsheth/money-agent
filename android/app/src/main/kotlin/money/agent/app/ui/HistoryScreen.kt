package money.agent.app.ui

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyRow
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.BasicTextField
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Person
import androidx.compose.material.icons.filled.Search
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.derivedStateOf
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import money.agent.core.api.MoneyContext
import money.agent.core.api.TimelineRow
import money.agent.core.looksLikeQuestion

/**
 * History as a full page (Kairav, 2026-12-10): one list, so no sheet fights the scroll. Search is a
 * pill in the header that opens with its full hint; filters are one row of small chips and run on
 * the server; each day says what was spent (the member's share); older pages load as the list
 * nears its end.
 */
@OptIn(ExperimentalFoundationApi::class)
@Composable
fun HistoryScreen(
    vm: MainViewModel,
    focusSearch: Boolean,
    contextId: Long?,
    contexts: List<MoneyContext>,
    openTxn: (Long?, Long?) -> Unit,
    onAsk: (String) -> Unit,
    onClose: () -> Unit,
) {
    val h by vm.history.collectAsStateWithLifecycle()
    var text by rememberSaveable { mutableStateOf("") }
    var searching by rememberSaveable { mutableStateOf(focusSearch) }
    var ctx by rememberSaveable { mutableStateOf(contextId) }
    var kind by rememberSaveable { mutableStateOf<String?>(null) }
    // Family: everyone's payments (the family is open), off by default so History stays yours.
    var family by rememberSaveable { mutableStateOf(false) }
    val focus = remember { FocusRequester() }
    val list = rememberLazyListState()
    BackHandler(onBack = { if (searching && text.isEmpty()) searching = false else onClose() })
    LaunchedEffect(Unit) { vm.search("", ctx, kind, family) }
    LaunchedEffect(searching) { if (searching) runCatching { focus.requestFocus() } }
    fun reload() = vm.search(text, ctx, kind, family)

    // Older pages load as the end comes into view.
    val nearEnd by remember { derivedStateOf { list.layoutInfo.visibleItemsInfo.lastOrNull()?.index?.let { it >= list.layoutInfo.totalItemsCount - 6 } ?: false } }
    LaunchedEffect(nearEnd, h.nextCursor, h.loading) { if (nearEnd && h.nextCursor != null && !h.loading) vm.loadOlder() }

    Column(Modifier.fillMaxSize().background(HomeColors.Ground).imePadding()) {
        Row(Modifier.fillMaxWidth().padding(start = 4.dp, end = 16.dp, top = 8.dp, bottom = 4.dp), verticalAlignment = Alignment.CenterVertically) {
            IconButton(onClick = onClose) { Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = "Back") }
            if (!searching) {
                Text("History", style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
                Spacer(Modifier.weight(1f))
                SearchPill(Modifier.width(132.dp)) { searching = true }
            } else {
                SearchField(
                    text = text,
                    onText = { text = it },
                    onSearch = { if (looksLikeQuestion(text)) onAsk(text.trim()) else reload() },
                    onClear = { text = ""; searching = false; vm.search("", ctx, kind, family) },
                    modifier = Modifier.weight(1f).focusRequester(focus),
                )
            }
        }
        LazyRow(horizontalArrangement = Arrangement.spacedBy(6.dp), contentPadding = PaddingValues(horizontal = 16.dp), modifier = Modifier.padding(bottom = 4.dp)) {
            item { SmallChip("All", kind == null && ctx == null) { kind = null; ctx = null; reload() } }
            item { SmallChip("Spent", kind == "spend") { kind = if (kind == "spend") null else "spend"; reload() } }
            item { SmallChip("In", kind == "income") { kind = if (kind == "income") null else "income"; reload() } }
            item { SmallChip("Split", kind == "split") { kind = if (kind == "split") null else "split"; reload() } }
            item { SmallChip("Family", family) { family = !family; reload() } }
            items(contexts.filter { it.status == MoneyContext.ACTIVE }, key = { it.id }) { c ->
                SmallChip(c.name, ctx == c.id) { ctx = if (ctx == c.id) null else c.id; reload() }
            }
        }
        LazyColumn(
            Modifier.fillMaxSize(),
            state = list,
            contentPadding = PaddingValues(start = 16.dp, end = 16.dp, bottom = 32.dp),
            verticalArrangement = Arrangement.spacedBy(6.dp),
        ) {
            h.asOf?.let { t -> item(key = "asof") { Text("Saved copy · as of ${asOfLabel(t)}", style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted, modifier = Modifier.padding(vertical = 4.dp)) } }
            h.error?.let { e -> item(key = "error") { Text(e, color = MaterialTheme.colorScheme.error, modifier = Modifier.padding(vertical = 8.dp)) } }
            if (h.loading && h.rows.isEmpty()) item(key = "loading") { CircularProgressIndicator(Modifier.padding(16.dp)) }
            if (!h.loading && h.rows.isEmpty() && h.error == null) {
                item(key = "empty") {
                    Text(if (h.query.isEmpty()) "Nothing here yet." else "Nothing matches “${h.query}”.", color = HomeColors.Muted, modifier = Modifier.padding(vertical = 12.dp))
                }
            }
            h.rows.groupBy { it.date }.forEach { (date, rows) ->
                stickyHeader(key = "d$date") { DayHeader(date, h.days[date]) }
                items(rows, key = { it.key }) { r ->
                    TxnRow(r, onSources = { openTxn(r.entryId, null) }) { openTxn(r.entryId, r.proposalId) }
                }
            }
            if (h.loading && h.rows.isNotEmpty()) {
                item(key = "more") { Box(Modifier.fillMaxWidth().padding(12.dp), contentAlignment = Alignment.Center) { CircularProgressIndicator(Modifier.size(20.dp), strokeWidth = 2.dp) } }
            }
        }
    }
}

@Composable
private fun DayHeader(date: String, spent: Long?) {
    Row(Modifier.fillMaxWidth().background(HomeColors.Ground).padding(top = 10.dp, bottom = 4.dp, start = 2.dp, end = 2.dp), verticalAlignment = Alignment.CenterVertically) {
        Text(dayLabel(date), style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted, fontWeight = FontWeight.SemiBold)
        Spacer(Modifier.weight(1f))
        if (spent != null && spent != 0L) {
            Text("spent " + rupees(spent), style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
        }
    }
}

/** Search folded into the header: the size of a chip. */
@Composable
internal fun SearchPill(modifier: Modifier = Modifier, onClick: () -> Unit) {
    Row(
        modifier.height(34.dp).background(Color.White, RoundedCornerShape(17.dp)).border(1.dp, HomeColors.Line, RoundedCornerShape(17.dp))
            .clickable(onClick = onClick).padding(horizontal = 10.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Icon(Icons.Default.Search, contentDescription = null, tint = HomeColors.Muted, modifier = Modifier.size(18.dp))
        Spacer(Modifier.width(6.dp))
        Text("Search", style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted)
    }
}

/** The opened pill: one line, with the full hint that questions work too. */
@Composable
private fun SearchField(text: String, onText: (String) -> Unit, onSearch: () -> Unit, onClear: () -> Unit, modifier: Modifier = Modifier) {
    Row(
        modifier.height(40.dp).background(Color.White, RoundedCornerShape(20.dp)).border(1.dp, HomeColors.Line, RoundedCornerShape(20.dp)).padding(start = 12.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Icon(Icons.Default.Search, contentDescription = null, tint = HomeColors.Muted, modifier = Modifier.size(18.dp))
        Spacer(Modifier.width(8.dp))
        Box(Modifier.weight(1f)) {
            if (text.isEmpty()) {
                Text("Swiggy, Goa trip, ₹2,199, or “food this month?”", style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted,
                    maxLines = 1, overflow = TextOverflow.Ellipsis)
            }
            BasicTextField(
                value = text,
                onValueChange = onText,
                singleLine = true,
                textStyle = TextStyle(fontSize = 15.sp, color = HomeColors.Ink),
                cursorBrush = SolidColor(HomeColors.Accent),
                keyboardOptions = KeyboardOptions(imeAction = ImeAction.Search),
                keyboardActions = KeyboardActions(onSearch = { onSearch() }),
                modifier = Modifier.fillMaxWidth(),
            )
        }
        IconButton(onClick = onClear, modifier = Modifier.size(40.dp)) { Icon(Icons.Default.Close, contentDescription = "Close search", modifier = Modifier.size(18.dp)) }
    }
}

@Composable
private fun SmallChip(label: String, selected: Boolean, onClick: () -> Unit) {
    Surface(
        onClick = onClick,
        shape = RoundedCornerShape(15.dp),
        color = if (selected) HomeColors.AccentSoft else Color.Transparent,
        border = if (selected) null else androidx.compose.foundation.BorderStroke(1.dp, HomeColors.Line),
        modifier = Modifier.height(30.dp),
    ) {
        Box(Modifier.padding(horizontal = 12.dp), contentAlignment = Alignment.Center) {
            Text(label, style = MaterialTheme.typography.labelLarge, color = if (selected) HomeColors.Accent else HomeColors.Ink, maxLines = 1)
        }
    }
}

private val TileColors = listOf(0xFFE2622B, 0xFF2B8A4B, 0xFF6A4BC2, 0xFF2B50D6, 0xFFB8442E, 0xFF1F7A8C, 0xFF8A5A00, 0xFF9B3B78)

/** A first-letter tile in a colour fixed by the category (or the name), so a list scans quickly. */
@Composable
private fun LetterTile(r: TimelineRow, size: Int) {
    val color = when {
        r.kind == "income" || r.relation == "refund" -> Color(0xFF1B6B3A)
        r.kind == "transfer" -> Color(0xFF8A8F99)
        else -> Color(TileColors[Math.floorMod((r.category.ifEmpty { r.title }).hashCode(), TileColors.size)])
    }
    Box(Modifier.size(size.dp).background(color, RoundedCornerShape(8.dp)), contentAlignment = Alignment.Center) {
        Text(r.title.trim().firstOrNull { it.isLetterOrDigit() }?.uppercase() ?: "₹", color = Color.White, fontWeight = FontWeight.Bold, fontSize = (size * 0.45).sp)
    }
}

/**
 * One transaction at a glance: what left the account on top, the member's share beneath it, and
 * line two never longer than category and account (or who paid). Both figures come from the
 * server. [compact] sits inside another card (Ask's citations, the weekly review).
 */
@Composable
internal fun TxnRow(r: TimelineRow, onSources: () -> Unit, compact: Boolean = false, onOpen: () -> Unit) {
    val f = r.figures
    Surface(shape = RoundedCornerShape(12.dp), color = if (compact) Color.Transparent else Color.White, modifier = Modifier.fillMaxWidth(), onClick = onOpen) {
        Row(Modifier.padding(horizontal = if (compact) 10.dp else 12.dp, vertical = if (compact) 8.dp else 10.dp), verticalAlignment = Alignment.CenterVertically) {
            LetterTile(r, if (compact) 26 else 30)
            Spacer(Modifier.width(10.dp))
            Column(Modifier.weight(1f)) {
                Text(r.title, style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.Medium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                Row(verticalAlignment = Alignment.CenterVertically) {
                    if (r.payer?.kind == "person" || r.relation == "settle_up") {
                        Icon(Icons.Default.Person, contentDescription = null, tint = HomeColors.Muted, modifier = Modifier.size(13.dp))
                        Spacer(Modifier.width(3.dp))
                    }
                    val second = f.line ?: listOfNotNull(
                        if (compact) dayLabel(r.date) else null,
                        r.category.ifEmpty { if (r.kind == "transfer") "Transfer" else "" }.ifBlank { null },
                        r.account.ifBlank { null },
                    ).joinToString(" · ")
                    Text(second, style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted, maxLines = 1, overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f, fill = false))
                    if (r.comments > 0 || r.sources.isNotEmpty()) {
                        // One small dot: the row's tap already opens its sources and comments.
                        Spacer(Modifier.width(6.dp))
                        Box(Modifier.size(5.dp).background(if (r.comments > 0) HomeColors.Accent else HomeColors.Line, CircleShape).clickable(onClick = onSources))
                    }
                }
            }
            Spacer(Modifier.width(8.dp))
            Column(horizontalAlignment = Alignment.End) {
                Text(
                    f.sign + rupees(f.main),
                    style = MaterialTheme.typography.bodyLarge,
                    fontWeight = FontWeight.SemiBold,
                    maxLines = 1,
                    color = when (f.tone) { "income" -> Color(0xFF1B6B3A); "neutral" -> HomeColors.Muted; else -> HomeColors.Ink },
                )
                f.under?.let {
                    Text(it, style = MaterialTheme.typography.labelMedium, maxLines = 1,
                        color = if (f.tone == "neutral") HomeColors.Muted else HomeColors.Accent)
                }
            }
        }
    }
}
