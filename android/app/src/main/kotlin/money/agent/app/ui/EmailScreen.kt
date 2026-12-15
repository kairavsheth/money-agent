package money.agent.app.ui

import android.content.Context
import android.content.Intent
import android.net.Uri
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Card
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.unit.dp
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.repeatOnLifecycle
import money.agent.core.api.GmailLinkRequest
import money.agent.core.api.MailAlias
import money.agent.core.api.Mailbox
import money.agent.core.api.MailboxUpdate

/**
 * The household's Gmail mailboxes: anyone can link one (theirs, someone else's, or a shared one),
 * relabel it, say whose mail it is, map its aliases to members, or remove it. Below them, the senders
 * the household always or never wants read.
 */
@Composable
fun EmailScreen(vm: MainViewModel) {
    val email by vm.email.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    val context = LocalContext.current
    val lifecycle = LocalLifecycleOwner.current.lifecycle
    LaunchedEffect(Unit) { lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) { vm.refreshEmail() } }

    var linking by remember { mutableStateOf(false) }
    var editing by remember { mutableStateOf<Mailbox?>(null) }
    var removing by remember { mutableStateOf<Mailbox?>(null) }
    var pattern by remember { mutableStateOf("") }
    val open = { url: String -> openBrowser(context, url) }

    LazyColumn(Modifier.padding(horizontal = 16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
        item {
            Text(
                "Only money mail is read: alerts, statements, orders, bookings, bills, subscriptions and refunds. " +
                    "Everything else is skipped and nothing of it is kept.",
                style = MaterialTheme.typography.bodySmall,
            )
        }
        if (!email.configured) {
            item { Text("Email linking isn't set up on the server yet.", style = MaterialTheme.typography.bodyMedium) }
        }
        val shown = email.mailboxes.filter { it.status != "revoked" }
        if (email.configured && shown.isEmpty()) item { Text("No mailbox linked yet.", style = MaterialTheme.typography.bodyMedium) }
        items(shown, key = { it.id }) { m ->
            Card(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(12.dp)) {
                    Text(m.label.ifBlank { m.address }, style = MaterialTheme.typography.titleSmall)
                    if (m.label.isNotBlank() && m.label != m.address) Text(m.address, style = MaterialTheme.typography.bodySmall)
                    Text(
                        (if (m.shared && m.memberId == null) "Household's mail" else "${email.name(m.memberId)}'s mail") +
                            when (m.status) {
                                "expired" -> " · stopped: sign in again"
                                else -> (m.lastSyncedAt?.let { " · last read ${it.take(16).replace('T', ' ')}" } ?: " · waiting for the first read") +
                                    (m.reason?.takeIf { it.isNotBlank() }?.let { "\nCouldn't read it last time: ${it.take(160)}" } ?: "")
                            },
                        style = MaterialTheme.typography.bodySmall,
                    )
                    m.aliases.forEach { a -> Text("${a.address} → ${if (a.skip) "not read" else email.name(a.memberId)}", style = MaterialTheme.typography.bodySmall) }
                    Row {
                        if (m.status != "active") {
                            TextButton(onClick = { vm.linkGmail(GmailLinkRequest(connectionId = m.id), open) }, enabled = !busy) { Text("Sign in again") }
                        }
                        TextButton(onClick = { editing = m }, enabled = !busy) { Text("Edit") }
                        TextButton(onClick = { removing = m }, enabled = !busy) { Text("Remove") }
                    }
                }
            }
        }
        if (email.configured) {
            item { OutlinedButton(onClick = { linking = true }, enabled = !busy) { Text("Link a mailbox") } }
        }

        item { HorizontalDivider(); Text("Senders", style = MaterialTheme.typography.titleMedium, modifier = Modifier.padding(top = 8.dp)) }
        item {
            Text("An address (alerts@bank.com) or a domain (bank.com). Always: read even if it doesn't look like money mail. Never: always skip.",
                style = MaterialTheme.typography.bodySmall)
            OutlinedTextField(pattern, { pattern = it }, label = { Text("Sender") }, singleLine = true, modifier = Modifier.fillMaxWidth())
            Row {
                TextButton(onClick = { vm.putSenderRule(pattern.trim(), "always"); pattern = "" }, enabled = !busy && pattern.isNotBlank()) { Text("Always read") }
                TextButton(onClick = { vm.putSenderRule(pattern.trim(), "never"); pattern = "" }, enabled = !busy && pattern.isNotBlank()) { Text("Never read") }
            }
        }
        items(email.senders, key = { "s" + it.id }) { r ->
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text("${if (r.action == "always") "Always" else "Never"}: ${r.pattern}", Modifier.weight(1f), style = MaterialTheme.typography.bodyMedium)
                TextButton(onClick = { vm.deleteSenderRule(r.id) }, enabled = !busy) { Text("Remove") }
            }
        }
    }

    if (linking) {
        LinkMailboxDialog(email, onDismiss = { linking = false }) { req ->
            linking = false
            vm.linkGmail(req, open)
        }
    }
    editing?.let { m ->
        EditMailboxDialog(m, email, onDismiss = { editing = null }) { u ->
            editing = null
            vm.updateMailbox(m.id, u)
        }
    }
    removing?.let { m ->
        AlertDialog(
            onDismissRequest = { removing = null },
            title = { Text("Remove ${m.address}?") },
            text = { Text("Its mail stops being read and Google's access is withdrawn. What was already read stays.") },
            confirmButton = { TextButton(onClick = { removing = null; vm.removeMailbox(m.id) }) { Text("Remove") } },
            dismissButton = { TextButton(onClick = { removing = null }) { Text("Cancel") } },
        )
    }
}

/** Whose mail a mailbox is: one member, or the household's (null). */
@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun OwnerChips(email: MainViewModel.Email, owner: Long?, onPick: (Long?) -> Unit) {
    FlowRow(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
        email.members?.members?.forEach { mem ->
            FilterChip(selected = owner == mem.id, onClick = { onPick(mem.id) }, label = { Text(email.name(mem.id)) })
        }
        FilterChip(selected = owner == null, onClick = { onPick(null) }, label = { Text("Household (shared)") })
    }
}

@Composable
private fun LinkMailboxDialog(email: MainViewModel.Email, onDismiss: () -> Unit, onLink: (GmailLinkRequest) -> Unit) {
    var label by remember { mutableStateOf("") }
    var owner by remember { mutableStateOf(email.members?.me) }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("Link a mailbox") },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedTextField(label, { label = it }, label = { Text("Name (optional)") }, singleLine = true)
                Text("Whose mail is it?", style = MaterialTheme.typography.bodyMedium)
                OwnerChips(email, owner) { owner = it }
                Text("Google will warn that the app isn't verified: choose Advanced, then continue.", style = MaterialTheme.typography.bodySmall)
            }
        },
        confirmButton = {
            TextButton(onClick = { onLink(GmailLinkRequest(memberId = owner, shared = owner == null, label = label.trim().ifBlank { null })) }) {
                Text("Sign in with Google")
            }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun EditMailboxDialog(m: Mailbox, email: MainViewModel.Email, onDismiss: () -> Unit, onSave: (MailboxUpdate) -> Unit) {
    var label by remember { mutableStateOf(m.label) }
    var owner by remember { mutableStateOf(if (m.shared && m.memberId == null) null else m.memberId) }
    var aliases by remember { mutableStateOf(m.aliases) }
    var newAlias by remember { mutableStateOf("") }
    var aliasOwner by remember { mutableStateOf(email.members?.me) }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(m.address) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState()), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedTextField(label, { label = it }, label = { Text("Name") }, singleLine = true)
                Text("Whose mail is it by default?", style = MaterialTheme.typography.bodyMedium)
                OwnerChips(email, owner) { owner = it }
                Text("Aliases: mail sent to these addresses belongs to that member, or isn't read at all.", style = MaterialTheme.typography.bodyMedium)
                aliases.forEach { a ->
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Text("${a.address} → ${if (a.skip) "not read" else email.name(a.memberId)}", Modifier.weight(1f), style = MaterialTheme.typography.bodySmall)
                        TextButton(onClick = { aliases = aliases - a }) { Text("Remove") }
                    }
                }
                OutlinedTextField(newAlias, { newAlias = it }, label = { Text("Alias address") }, singleLine = true)
                FlowRow(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                    email.members?.members?.forEach { mem ->
                        FilterChip(selected = aliasOwner == mem.id, onClick = { aliasOwner = mem.id }, label = { Text(email.name(mem.id)) })
                    }
                    FilterChip(selected = aliasOwner == SKIP_ALIAS, onClick = { aliasOwner = SKIP_ALIAS }, label = { Text("Don't read") })
                }
                TextButton(
                    onClick = {
                        val who = aliasOwner ?: return@TextButton
                        aliases = aliases.filter { it.address != newAlias.trim().lowercase() } + (if (who == SKIP_ALIAS) MailAlias(newAlias.trim().lowercase(), skip = true) else MailAlias(newAlias.trim().lowercase(), who))
                        newAlias = ""
                    },
                    enabled = newAlias.contains('@') && aliasOwner != null,
                ) { Text("Add alias") }
            }
        },
        confirmButton = {
            TextButton(onClick = {
                onSave(MailboxUpdate(label = label.trim(), memberId = owner, shared = owner == null, aliases = aliases))
            }) { Text("Save") }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

private fun openBrowser(context: Context, url: String): Boolean =
    runCatching { context.startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(url))) }.isSuccess

/** The alias owner chip that means "don't read mail sent to this address". */
private const val SKIP_ALIAS = -1L
