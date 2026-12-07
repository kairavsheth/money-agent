package money.agent.app.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Edit
import androidx.compose.material.icons.filled.Email
import androidx.compose.material.icons.filled.Notifications
import androidx.compose.material.icons.filled.Place
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.graphics.vector.addPathNodes
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import money.agent.core.api.SourceKind

/**
 * The glanceable trail of a transaction: one tiny muted icon per kind of source (SMS, app
 * notification, email, statement, Splitwise, voice, location) and the place's short name. Tapping
 * opens the sources sheet. Draws nothing when there is nothing to show.
 */
@Composable
fun SourceIcons(sources: List<String>, place: String?, modifier: Modifier = Modifier, onClick: (() -> Unit)? = null) {
    val kinds = sources.filter { it != SourceKind.LOCATION || place != null }.ifEmpty { if (place != null) listOf(SourceKind.LOCATION) else emptyList() }
    if (kinds.isEmpty()) return
    val tint = MaterialTheme.colorScheme.onSurfaceVariant.copy(alpha = 0.7f)
    val described = kinds.joinToString(", ") { SourceKind.label(it) } + (place?.let { ", at $it" } ?: "")
    Row(
        modifier
            .then(if (onClick != null) Modifier.clickable(onClick = onClick) else Modifier)
            .padding(vertical = 2.dp)
            .semantics { contentDescription = "From $described" },
        horizontalArrangement = Arrangement.spacedBy(3.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        for (k in kinds) Icon(sourceIcon(k), contentDescription = null, tint = tint, modifier = Modifier.size(12.dp))
        place?.let {
            Text(
                shortPlace(it),
                style = MaterialTheme.typography.labelSmall,
                color = tint,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
        }
    }
}

/** "Koregaon Park, Pune" reads as "Pune" in a row; the sheet shows it whole. */
fun shortPlace(label: String): String = label.substringAfterLast(", ").ifBlank { label }

@Composable
fun SourceIcon(kind: String, size: Dp = 16.dp, tint: Color = MaterialTheme.colorScheme.onSurfaceVariant) {
    Icon(sourceIcon(kind), contentDescription = SourceKind.label(kind), tint = tint, modifier = Modifier.size(size))
}

fun sourceIcon(kind: String): ImageVector = when (kind) {
    SourceKind.SMS -> SmsIcon
    SourceKind.NOTIFICATION -> Icons.Default.Notifications
    SourceKind.EMAIL -> Icons.Default.Email
    SourceKind.STATEMENT -> StatementIcon
    SourceKind.SPLITWISE -> GroupIcon
    SourceKind.DICTATION -> MicIcon
    SourceKind.INVESTMENTS -> TrendIcon
    SourceKind.LOCATION -> Icons.Default.Place
    "you" -> PersonIcon
    "auto", "pattern", "agent" -> SparkIcon
    else -> Icons.Default.Edit
}

// Material icon paths (Apache 2.0), kept here so the app needs no extended icon library.
private fun icon(name: String, path: String) = ImageVector.Builder(name, 24.dp, 24.dp, 24f, 24f)
    .addPath(addPathNodes(path), fill = SolidColor(Color.Black)).build()

private val SmsIcon = icon("Sms", "M20,2H4c-1.1,0 -1.99,0.9 -1.99,2L2,22l4,-4h14c1.1,0 2,-0.9 2,-2V4c0,-1.1 -0.9,-2 -2,-2zM9,11H7V9h2v2zM13,11h-2V9h2v2zM17,11h-2V9h2v2z")
private val StatementIcon = icon("Statement", "M14,2H6c-1.1,0 -1.99,0.9 -1.99,2L4,20c0,1.1 0.89,2 1.99,2H18c1.1,0 2,-0.9 2,-2V8l-6,-6zM16,18H8v-2h8v2zM16,14H8v-2h8v2zM13,9V3.5L18.5,9H13z")
private val GroupIcon = icon("Group", "M16,11c1.66,0 2.99,-1.34 2.99,-3S17.66,5 16,5c-1.66,0 -3,1.34 -3,3s1.34,3 3,3zM8,11c1.66,0 2.99,-1.34 2.99,-3S9.66,5 8,5C6.34,5 5,6.34 5,8s1.34,3 3,3zM8,13c-2.33,0 -7,1.17 -7,3.5V19h14v-2.5c0,-2.33 -4.67,-3.5 -7,-3.5zM16,13c-0.29,0 -0.62,0.02 -0.97,0.05 1.16,0.84 1.97,1.97 1.97,3.45V19h6v-2.5c0,-2.33 -4.67,-3.5 -7,-3.5z")
private val MicIcon = icon("Mic", "M12,14c1.66,0 2.99,-1.34 2.99,-3L15,5c0,-1.66 -1.34,-3 -3,-3S9,3.34 9,5v6c0,1.66 1.34,3 3,3zM17.3,11c0,3 -2.54,5.1 -5.3,5.1S6.7,14 6.7,11H5c0,3.41 2.72,6.23 6,6.72V21h2v-3.28c3.28,-0.48 6,-3.3 6,-6.72h-1.7z")
private val TrendIcon = icon("Trend", "M16,6l2.29,2.29 -4.88,4.88 -4,-4L2,16.59 3.41,18l6,-6 4,4 6.3,-6.29L22,12V6z")
private val PersonIcon = icon("Person", "M12,12c2.21,0 4,-1.79 4,-4s-1.79,-4 -4,-4 -4,1.79 -4,4 1.79,4 4,4zM12,14c-2.67,0 -8,1.34 -8,4v2h16v-2c0,-2.66 -5.33,-4 -8,-4z")
private val SparkIcon = icon("Spark", "M19,9l1.25,-2.75L23,5l-2.75,-1.25L19,1l-1.25,2.75L15,5l2.75,1.25L19,9zM11.5,9.5L9,4L6.5,9.5L1,12l5.5,2.5L9,20l2.5,-5.5L17,12L11.5,9.5zM19,15l-1.25,2.75L15,19l2.75,1.25L19,23l1.25,-2.75L23,19l-2.75,-1.25L19,15z")
