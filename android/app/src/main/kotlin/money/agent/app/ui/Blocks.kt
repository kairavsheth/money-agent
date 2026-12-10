package money.agent.app.ui

import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import money.agent.core.api.Block
import money.agent.core.api.BlockItem
import java.time.LocalDate

private val Warn = Color(0xFFB3261E)
private val Good = Color(0xFF1E7A3C)

private fun toneColor(tone: String?, fallback: Color): Color = when (tone) {
    "warn" -> Warn
    "good" -> Good
    "muted", "expected" -> HomeColors.Muted
    else -> fallback
}

/**
 * The one renderer for display blocks, on Home, the transaction page and Ask. Editor blocks
 * ([Block.EDITORS] without items) are drawn by [editor]; a type this app doesn't know draws as a
 * "This needs a newer app" strip with Update, and the rest of the card still shows.
 */
@Composable
fun BlockList(
    blocks: List<Block>,
    onUpdate: () -> Unit,
    onOpenEntry: ((Long) -> Unit)? = null,
    editor: (@Composable (Block) -> Unit)? = null,
) {
    var needsUpdate = false
    Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
        for (b in blocks) {
            when {
                b.type == Block.PAYMENT -> editor?.invoke(b)
                b.type in Block.DISPLAY && (b.items.isNotEmpty() || b.type !in Block.EDITORS) -> BlockView(b, onOpenEntry)
                b.type in Block.EDITORS -> editor?.invoke(b)
                else -> needsUpdate = true
            }
        }
        if (needsUpdate) NeedsUpdate(onUpdate)
    }
}

@Composable
fun NeedsUpdate(onUpdate: () -> Unit) {
    Surface(color = HomeColors.AccentSoft, shape = RoundedCornerShape(10.dp), modifier = Modifier.fillMaxWidth()) {
        Row(Modifier.padding(start = 12.dp, end = 4.dp), verticalAlignment = Alignment.CenterVertically) {
            Text("Part of this needs a newer app", Modifier.weight(1f), style = MaterialTheme.typography.bodySmall, color = HomeColors.Ink)
            TextButton(onClick = onUpdate) { Text("Update") }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
fun BlockView(b: Block, onOpenEntry: ((Long) -> Unit)? = null) {
    val small = MaterialTheme.typography.bodySmall
    when (b.type) {
        Block.TEXT -> Text(b.text.orEmpty(), style = MaterialTheme.typography.bodyMedium, color = toneColor(b.tone, HomeColors.Muted))
        Block.BULLETS -> Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
            b.items.forEach { Text("•  " + it.label, style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted) }
        }
        Block.AMOUNTS -> Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
            b.items.forEach { i ->
                Row(Modifier.fillMaxWidth()) {
                    Text(i.label, Modifier.weight(1f), style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted)
                    Text(figure(i), style = MaterialTheme.typography.bodyMedium, fontWeight = FontWeight.SemiBold, color = toneColor(i.tone, HomeColors.Ink))
                }
            }
        }
        Block.FACTS -> Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
            b.items.forEach { i ->
                Row(Modifier.fillMaxWidth()) {
                    Text(i.label, Modifier.width(110.dp), style = small, color = HomeColors.Muted)
                    Text(i.value ?: figure(i), Modifier.weight(1f), style = MaterialTheme.typography.bodyMedium, color = toneColor(i.tone, HomeColors.Ink),
                        maxLines = 2, overflow = TextOverflow.Ellipsis)
                }
            }
        }
        Block.SHARE_BAR -> ShareBar(b)
        Block.PROGRESS -> Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(Modifier.fillMaxWidth()) {
                Text(b.label ?: "", Modifier.weight(1f), style = small, color = HomeColors.Muted)
                Text("${rupees(b.valuePaise)} of ${rupees(b.totalPaise)}", style = small, fontWeight = FontWeight.SemiBold)
            }
            LinearProgressIndicator(
                progress = { if (b.totalPaise > 0) (b.valuePaise.toFloat() / b.totalPaise).coerceIn(0f, 1f) else 0f },
                modifier = Modifier.fillMaxWidth().height(6.dp),
                color = HomeColors.Accent, trackColor = HomeColors.AccentSoft, drawStopIndicator = {},
            )
        }
        Block.COMPARE -> {
            val max = b.items.maxOfOrNull { kotlin.math.abs(it.paise ?: 0) }?.takeIf { it > 0 } ?: 1L
            Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                b.items.forEach { i ->
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Text(i.label, Modifier.width(84.dp), style = small, color = HomeColors.Muted, maxLines = 1)
                        Box(Modifier.weight(1f).height(10.dp)) {
                            Box(Modifier.fillMaxWidth(kotlin.math.abs(i.paise ?: 0).toFloat() / max).fillMaxHeight().clip(RoundedCornerShape(5.dp))
                                .background(toneColor(i.tone, HomeColors.Accent)))
                        }
                        Text(figure(i), Modifier.padding(start = 8.dp), style = small, fontWeight = FontWeight.SemiBold)
                    }
                }
            }
        }
        Block.COUNTDOWN -> {
            val left = b.date?.let { Block.countdown(it, LocalDate.now()) }
            val late = b.date?.let { runCatching { LocalDate.parse(it).isBefore(LocalDate.now()) }.getOrDefault(false) } == true
            Surface(color = if (late) Warn.copy(alpha = 0.08f) else HomeColors.AccentSoft, shape = RoundedCornerShape(8.dp)) {
                Text(
                    listOfNotNull(b.label, b.date?.let { dayLabel(it) }, left).joinToString(" · "),
                    Modifier.padding(horizontal = 10.dp, vertical = 4.dp),
                    style = MaterialTheme.typography.labelMedium, color = if (late) Warn else HomeColors.Accent, fontWeight = FontWeight.SemiBold,
                )
            }
        }
        Block.ROWS -> Column {
            b.items.forEach { i ->
                Row(
                    Modifier.fillMaxWidth().clickable(enabled = i.entryId != null && onOpenEntry != null) { i.entryId?.let { onOpenEntry?.invoke(it) } }
                        .padding(vertical = 4.dp),
                ) {
                    Column(Modifier.weight(1f)) {
                        Text(i.label, style = MaterialTheme.typography.bodyMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                        i.date?.let { Text(dayLabel(it), style = small, color = HomeColors.Muted) }
                    }
                    Text(figure(i), style = MaterialTheme.typography.bodyMedium, fontWeight = FontWeight.SemiBold, color = toneColor(i.tone, HomeColors.Ink))
                }
            }
        }
        Block.SPARKLINE -> Sparkline(b.points)
        Block.PEOPLE -> FlowRow(horizontalArrangement = Arrangement.spacedBy(6.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            b.items.forEach { i ->
                Surface(color = HomeColors.AccentSoft, shape = RoundedCornerShape(50)) {
                    Text(i.label, Modifier.padding(horizontal = 10.dp, vertical = 4.dp), style = MaterialTheme.typography.labelMedium)
                }
            }
        }
    }
}

private fun figure(i: BlockItem): String = i.value ?: i.paise?.let { if (it < 0) "−" + rupees(-it) else rupees(it) } ?: ""

/** Who carries what of a payment: one bar, the member's part first, with the figures under it. */
@Composable
private fun ShareBar(b: Block) {
    val total = b.totalPaise.takeIf { it != 0L } ?: b.items.sumOf { it.paise ?: 0 }
    val expected = b.tone == "expected"
    val colors = listOf(HomeColors.Accent, Color(0xFFB9C4EE), Color(0xFFD9D7D0), Color(0xFFE6E2D8))
    Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
        Row(Modifier.fillMaxWidth()) {
            Text(b.label ?: "Paid", Modifier.weight(1f), style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
            Text(rupees(total), style = MaterialTheme.typography.bodySmall, fontWeight = FontWeight.SemiBold)
        }
        Row(Modifier.fillMaxWidth().height(10.dp).clip(RoundedCornerShape(5.dp))) {
            b.items.forEachIndexed { k, i ->
                val w = if (total > 0) ((i.paise ?: 0).toFloat() / total).coerceIn(0f, 1f) else 0f
                if (w > 0f) Box(Modifier.weight(w).fillMaxHeight().background(colors[k % colors.size].copy(alpha = if (expected) 0.55f else 1f)))
            }
        }
        Row(horizontalArrangement = Arrangement.spacedBy(14.dp)) {
            b.items.forEach { i ->
                Text(
                    (if (expected && i.label == "You") "≈ " else "") + i.label + " " + figure(i),
                    style = MaterialTheme.typography.labelMedium,
                    color = if (i.label == "You") HomeColors.Ink else HomeColors.Muted,
                    fontWeight = if (i.label == "You") FontWeight.SemiBold else FontWeight.Normal,
                )
            }
        }
    }
}

@Composable
private fun Sparkline(points: List<Long>) {
    if (points.size < 2) return
    val min = points.min()
    val max = points.max().takeIf { it > min } ?: (min + 1)
    Canvas(Modifier.fillMaxWidth().height(36.dp)) {
        val step = size.width / (points.size - 1)
        fun y(v: Long) = size.height - (v - min).toFloat() / (max - min) * size.height
        for (k in 1 until points.size) {
            drawLine(HomeColors.Accent, Offset((k - 1) * step, y(points[k - 1])), Offset(k * step, y(points[k])), strokeWidth = 4f)
        }
    }
}
