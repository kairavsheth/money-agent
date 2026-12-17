package money.agent.app.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.rememberModalBottomSheetState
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
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import money.agent.core.api.FundsLine
import money.agent.core.api.FundsView
import java.time.LocalDate
import java.time.format.DateTimeFormatter

private val GapRed = Color(0xFFB4441F)
private val InGreen = Color(0xFF1B6B3A)
private val dayFormat = DateTimeFormatter.ofPattern("d MMM yyyy")

private fun day(iso: String): String = runCatching { LocalDate.parse(iso).format(dayFormat) }.getOrDefault(iso)

/**
 * A broker funds account line by line (a funds card's "See the lines"): what the broker reported
 * on each date next to the books that day, then every line, newest first, with the balance after
 * it. Tapping a line opens its payment page.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun FundsSheet(vm: MainViewModel, registryId: Long, openTxn: (Long) -> Unit, onClose: () -> Unit) {
    var view by remember(registryId) { mutableStateOf<FundsView?>(null) }
    var failed by remember(registryId) { mutableStateOf<String?>(null) }
    LaunchedEffect(registryId) {
        money.agent.app.telemetry.Telemetry.screen("funds_view")
        vm.fundsView(registryId).onSuccess { view = it }.onFailure { failed = it.message ?: "Couldn't load it" }
    }
    ModalBottomSheet(onDismissRequest = onClose, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true), containerColor = HomeColors.Ground) {
        val v = view
        LazyColumn(Modifier.fillMaxWidth(), contentPadding = PaddingValues(start = 20.dp, end = 20.dp, bottom = 32.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            when {
                failed != null -> item { Text(failed!!, color = HomeColors.Muted) }
                v == null -> item { Box(Modifier.fillMaxWidth().padding(24.dp), contentAlignment = Alignment.Center) { CircularProgressIndicator() } }
                else -> {
                    item {
                        Column {
                            Text(v.title, style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
                            Text("The books say ${rupees(v.balancePaise)} today", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
                        }
                    }
                    if (v.reports.isNotEmpty()) {
                        item { Text("What the broker reported", style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(top = 6.dp)) }
                        item {
                            Card {
                                Row(Modifier.fillMaxWidth()) {
                                    Label("Date", Modifier.weight(1.2f))
                                    Label("Broker", Modifier.weight(1f))
                                    Label("Books", Modifier.weight(1f))
                                    Label("Gap", Modifier.weight(0.9f))
                                }
                                v.reports.forEach { r ->
                                    Row(Modifier.fillMaxWidth()) {
                                        Cell(day(r.date), Modifier.weight(1.2f))
                                        Cell(rupees(r.brokerPaise), Modifier.weight(1f))
                                        Cell(rupees(r.booksPaise), Modifier.weight(1f))
                                        Cell(if (r.gapPaise == 0L) "—" else rupees(r.gapPaise), Modifier.weight(0.9f),
                                            if (r.gapPaise == 0L) HomeColors.Muted else GapRed)
                                    }
                                }
                            }
                        }
                    }
                    item { Text("Every line, newest first", style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(top = 6.dp)) }
                    if (v.lines.isEmpty()) item { Text("Nothing has moved through this account yet.", color = HomeColors.Muted) }
                    items(v.lines, key = { it.entryId }) { l -> LineRow(l) { openTxn(l.entryId) } }
                }
            }
        }
    }
}

@Composable
private fun LineRow(l: FundsLine, onClick: () -> Unit) {
    Surface(shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth().clickable(onClick = onClick)) {
        Column(Modifier.padding(horizontal = 14.dp, vertical = 10.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(l.text, style = MaterialTheme.typography.bodyMedium, maxLines = 2, overflow = TextOverflow.Ellipsis, modifier = Modifier.weight(1f))
                Text((if (l.amountPaise > 0) "+" else "") + rupees(l.amountPaise), style = MaterialTheme.typography.bodyMedium,
                    fontWeight = FontWeight.SemiBold, color = if (l.amountPaise > 0) InGreen else HomeColors.Ink,
                    modifier = Modifier.padding(start = 8.dp))
            }
            Row {
                Text(day(l.date), style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted, modifier = Modifier.weight(1f))
                Text("Balance ${rupees(l.balancePaise)}", style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted)
            }
        }
    }
}

@Composable
private fun Card(content: @Composable () -> Unit) {
    Surface(shape = RoundedCornerShape(20.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) { content() }
    }
}

@Composable
private fun Label(text: String, modifier: Modifier) {
    Text(text, style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted, modifier = modifier)
}

@Composable
private fun Cell(text: String, modifier: Modifier, color: Color = HomeColors.Ink) {
    Text(text, style = MaterialTheme.typography.bodySmall, color = color, modifier = modifier)
}
