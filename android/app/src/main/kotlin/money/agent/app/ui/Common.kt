package money.agent.app.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyRow
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Add
import androidx.compose.material3.AssistChip
import androidx.compose.material3.AssistChipDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilterChip
import androidx.compose.material3.FilterChipDefaults
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp

/*
 * Shared pieces every page uses, so pages look and behave alike: the page frame with its back arrow and
 * tabs, section headers with one "Add", and the same loading, empty and error states everywhere.
 */

/** A page opened from the menu: a back arrow, its title, optional tabs, and the page under it. */
@Composable
fun PageFrame(title: String, onBack: () -> Unit, tabs: List<String> = emptyList(), tab: Int = 0, onTab: (Int) -> Unit = {}, content: @Composable () -> Unit) {
    Column(Modifier.fillMaxSize()) {
        Row(Modifier.fillMaxWidth().padding(start = 4.dp, end = 16.dp, top = 8.dp, bottom = 4.dp), verticalAlignment = Alignment.CenterVertically) {
            IconButton(onClick = onBack) { Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = "Back") }
            Text(title, style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
        }
        if (tabs.size > 1) TabChips(tabs, tab, onTab)
        Box(Modifier.weight(1f).fillMaxWidth()) { content() }
    }
}

/** Tabs drawn as a row of chips, the selected one filled. */
@Composable
fun TabChips(tabs: List<String>, selected: Int, onSelect: (Int) -> Unit) {
    LazyRow(
        Modifier.fillMaxWidth().padding(bottom = 6.dp),
        contentPadding = androidx.compose.foundation.layout.PaddingValues(horizontal = 16.dp),
        horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        itemsIndexed(tabs) { i, t ->
            FilterChip(
                selected = i == selected,
                onClick = { onSelect(i) },
                label = { Text(t) },
                shape = RoundedCornerShape(20.dp),
                colors = FilterChipDefaults.filterChipColors(
                    containerColor = Color.White,
                    selectedContainerColor = HomeColors.Ink,
                    selectedLabelColor = Color.White,
                ),
                border = null,
            )
        }
    }
}

/** A section's title with one text button on the right (usually "Add"). */
@Composable
fun SectionHeader(title: String, action: String? = null, onAction: () -> Unit = {}) {
    Row(Modifier.fillMaxWidth().padding(top = 12.dp), verticalAlignment = Alignment.CenterVertically) {
        Text(title, style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold, modifier = Modifier.weight(1f))
        if (action != null) TextButton(onClick = onAction) { Text(action) }
    }
}

/** Nothing here yet: what will show up, and the one thing to do about it. */
@Composable
fun EmptyState(title: String, body: String, action: String? = null, onAction: () -> Unit = {}) {
    Surface(shape = RoundedCornerShape(16.dp), color = Color.White, modifier = Modifier.fillMaxWidth().padding(top = 8.dp)) {
        Column(Modifier.padding(horizontal = 18.dp, vertical = 22.dp), horizontalAlignment = Alignment.CenterHorizontally, verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Text(title, style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold, textAlign = TextAlign.Center)
            Text(body, style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted, textAlign = TextAlign.Center)
            if (action != null) {
                Spacer(Modifier.height(4.dp))
                OutlinedButton(onClick = onAction) { Text(action) }
            }
        }
    }
}

/** Empty sections folded into one row of "+ Bill", "+ Deadline"… chips. */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun AddRow(title: String?, adds: List<Pair<String, () -> Unit>>, hint: String? = null) {
    Column(Modifier.fillMaxWidth().padding(top = 12.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
        title?.let { Text(it, style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted) }
        hint?.let { Text(it, style = MaterialTheme.typography.bodyMedium, color = HomeColors.Muted) }
        FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            adds.forEach { (label, go) ->
                AssistChip(
                    onClick = go,
                    label = { Text(label) },
                    leadingIcon = { Icon(Icons.Default.Add, contentDescription = null, modifier = Modifier.size(AssistChipDefaults.IconSize)) },
                    colors = AssistChipDefaults.assistChipColors(containerColor = Color.White),
                )
            }
        }
    }
}

/** A small spinner with a word, for a page's first load. */
@Composable
fun LoadingLine(text: String = "Loading…") {
    Row(Modifier.fillMaxWidth().padding(vertical = 24.dp), horizontalArrangement = Arrangement.Center, verticalAlignment = Alignment.CenterVertically) {
        CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp)
        Text("  $text", color = HomeColors.Muted)
    }
}

/** Something failed to load, with Try again. */
@Composable
fun ErrorLine(text: String, onRetry: (() -> Unit)? = null) {
    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
        Text(text, Modifier.weight(1f), color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall)
        if (onRetry != null) TextButton(onClick = onRetry) { Text("Try again") }
    }
}
