package money.agent.app.ui

import android.content.Intent
import android.net.Uri
import android.provider.Settings as AndroidSettings
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import money.agent.core.api.GmailLinkRequest
import money.agent.core.api.SourceFeed

/**
 * Sources: for each member, whether their phone, SMS, notifications, mailboxes and Splitwise are
 * reading, when each was last seen, and the last error, with the one tap that fixes it where there
 * is one (sign in again, link, open this phone's permissions).
 */
@Composable
fun SourcesScreen(vm: MainViewModel, openPage: (Page) -> Unit) {
    val health by vm.sourcesHealth.collectAsStateWithLifecycle()
    val reg by vm.settings.registration.collectAsStateWithLifecycle()
    val context = LocalContext.current
    LaunchedEffect(Unit) { vm.refreshSourcesHealth() }

    fun fix(f: SourceFeed, member: Long?) {
        when (f.fix) {
            "relink_gmail" -> vm.linkGmail(GmailLinkRequest(connectionId = f.id)) { url -> openUrl(context, url) }
            "link_gmail" -> vm.linkGmail(GmailLinkRequest(memberId = member)) { url -> openUrl(context, url) }
            "relink_splitwise", "link_splitwise" -> vm.linkSplitwise { url -> openUrl(context, url) }
            "phone_permissions", "open_app" -> openPage(Page.PHONE)
            else -> context.startActivity(
                Intent(AndroidSettings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:${context.packageName}")),
            )
        }
    }

    LazyColumn(
        Modifier.padding(horizontal = 16.dp),
        verticalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        val h = health
        item {
            Text(
                when (h?.state) {
                    null -> "Checking…"
                    "ok" -> "Everything is reading."
                    "quiet" -> "Reading. Some sources have been quiet for a while."
                    "stale" -> "Some sources haven't reported in a while."
                    else -> "Something needs fixing below."
                },
                style = MaterialTheme.typography.titleMedium,
            )
            if (h != null && h.backlog > 0) {
                Text("${h.backlog} new messages waiting to be read (within 15 minutes).", style = MaterialTheme.typography.bodySmall)
            }
            TextButton(onClick = { vm.refreshSourcesHealth() }) { Text("Check again") }
        }
        h?.members?.forEach { m ->
            item {
                HorizontalDivider()
                Text(m.name, Modifier.padding(top = 8.dp), style = MaterialTheme.typography.titleMedium)
            }
            val mine = m.memberId == reg?.memberId
            m.sources.forEach { f ->
                // Splitwise and this phone's permissions can only be fixed by the member themselves.
                val canFix = mine || f.fix == "link_gmail" || f.fix == "relink_gmail"
                item { FeedRow(f, onFix = if (canFix) ({ fix(f, m.memberId) }) else null) }
            }
        }
        if (!h?.shared.isNullOrEmpty()) {
            item {
                HorizontalDivider()
                Text("Household mailboxes", Modifier.padding(top = 8.dp), style = MaterialTheme.typography.titleMedium)
            }
            h!!.shared.forEach { f -> item { FeedRow(f, onFix = { fix(f, null) }) } }
        }
        item { Spacer(Modifier.padding(24.dp)) }
    }
}

private val kindNames = mapOf(
    "phone" to "Phone", "sms" to "SMS", "notification" to "Notifications", "gmail" to "Email", "splitwise" to "Splitwise",
)

@Composable
private fun FeedRow(f: SourceFeed, onFix: (() -> Unit)?) {
    Row(verticalAlignment = Alignment.Top, modifier = Modifier.fillMaxWidth()) {
        Box(
            Modifier.padding(top = 6.dp, end = 10.dp).size(10.dp)
                .background(stateColor(f.state), CircleShape),
        )
        Column(Modifier.weight(1f)) {
            val title = if (f.kind == "gmail" || f.kind == "phone") f.label else kindNames[f.kind] ?: f.label
            Text(title, style = MaterialTheme.typography.bodyLarge)
            if (f.detail.isNotBlank()) Text(f.detail, style = MaterialTheme.typography.bodySmall)
            if (f.kind == "gmail" && f.backfill == "reading") {
                Text("Still reading older mail", style = MaterialTheme.typography.bodySmall)
            }
            f.error?.takeIf { it.isNotBlank() }?.let {
                Text(it.take(160), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
            }
        }
        val fx = f.fix
        if (fx != null && onFix != null) {
            TextButton(onClick = onFix) {
                Text(
                    when (fx) {
                        "relink_gmail", "relink_splitwise" -> "Sign in again"
                        "link_gmail", "link_splitwise" -> "Link"
                        "phone_permissions" -> "Permissions"
                        else -> "Settings"
                    },
                )
            }
        }
    }
}

@Composable
private fun stateColor(state: String): Color = when (state) {
    "ok" -> Color(0xFF2E7D32)
    "quiet" -> Color(0xFF9E9E9E)
    "stale" -> Color(0xFFF9A825)
    "off" -> MaterialTheme.colorScheme.outlineVariant
    else -> MaterialTheme.colorScheme.error
}
