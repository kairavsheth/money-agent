package money.agent.app.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilterChip
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.SnackbarDuration
import androidx.compose.material3.SnackbarHost
import androidx.compose.material3.SnackbarHostState
import androidx.compose.material3.SnackbarResult
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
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
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import money.agent.core.api.AccountKinds
import money.agent.core.api.AccountPatch
import money.agent.core.api.NewAccount
import money.agent.core.api.RegistryAccount

/** The household's accounts and cards: what each is called, whose it is, who uses it. */
@Composable
fun AccountsScreen(vm: MainViewModel) {
    val ui by vm.accounts.collectAsStateWithLifecycle()
    var editing by remember { mutableStateOf<Long?>(null) }
    LaunchedEffect(Unit) { vm.refreshAccounts() }
    val undo by vm.undo.collectAsStateWithLifecycle()
    val snackbar = remember { SnackbarHostState() }
    LaunchedEffect(undo) {
        val u = undo ?: return@LaunchedEffect
        val id = u.restoreAccountId ?: return@LaunchedEffect
        val r = snackbar.showSnackbar(u.message, actionLabel = "Undo", duration = SnackbarDuration.Long)
        if (r == SnackbarResult.ActionPerformed) vm.restoreAccount(id)
        vm.undo.value = null
    }
    Box(Modifier.fillMaxSize()) {
    LazyColumn(
        Modifier.fillMaxSize(),
        contentPadding = PaddingValues(start = 20.dp, end = 20.dp, top = 8.dp, bottom = 32.dp),
        verticalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        item {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(
                    "Payments are matched to these by their last 4 digits. Tap one to rename it, or to set its primary holder, joint holders and who manages it.",
                    style = MaterialTheme.typography.bodyMedium,
                    color = HomeColors.Muted,
                    modifier = Modifier.weight(1f),
                )
            }
            Button(
                onClick = { editing = 0L },
                colors = ButtonDefaults.buttonColors(containerColor = HomeColors.Ink),
                modifier = Modifier.padding(top = 8.dp),
            ) { Text("Add an account or card") }
        }
        ui.error?.let { e -> item { Text(e, color = MaterialTheme.colorScheme.error) } }
        if (!ui.loaded) item { CircularProgressIndicator(Modifier.padding(16.dp)) }
        if (ui.loaded && ui.list.isEmpty() && ui.error == null) {
            item { Text("No accounts yet. They're added when a bank message names one, or add yours here.", color = HomeColors.Muted) }
        }
        val needCheck = ui.list.filter { !it.verified }
        if (needCheck.isNotEmpty()) {
            item { Text("To check", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted, modifier = Modifier.padding(top = 12.dp)) }
            items(needCheck, key = { "c${it.id}" }) { a -> AccountRow(vm, a) { editing = a.id } }
        }
        val rest = ui.list.filter { it.verified }
        if (rest.isNotEmpty()) {
            item { Text("Accounts", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted, modifier = Modifier.padding(top = 12.dp)) }
            items(rest, key = { "a${it.id}" }) { a -> AccountRow(vm, a) { editing = a.id } }
        }
    }
    SnackbarHost(snackbar, Modifier.align(Alignment.BottomCenter))
    }
    editing?.let { id -> AccountEditor(vm, id.takeIf { it > 0 }) { editing = null } }
}

@Composable
private fun AccountRow(vm: MainViewModel, a: RegistryAccount, onOpen: () -> Unit) {
    Surface(onClick = onOpen, shape = RoundedCornerShape(14.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(horizontal = 14.dp, vertical = 12.dp)) {
            Text(a.label.ifBlank { a.institution }, style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.Medium)
            val kind = AccountKinds.ALL.firstOrNull { it.first == a.kind }?.second ?: a.kind
            val users = a.users.map { vm.memberName(it) }
            val meta = listOfNotNull(
                kind,
                if (users.isEmpty()) "${vm.memberName(a.ownerId)}’s" else "${vm.memberName(a.ownerId)}’s, joint with " + users.joinToString(", "),
                a.managerId.takeIf { it != a.ownerId }?.let { "${vm.memberName(it)} manages it" },
                if (!a.verified) "needs a check" else null,
            )
            Text(meta.joinToString(" · "), style = MaterialTheme.typography.labelMedium, color = HomeColors.Muted)
        }
    }
}

/**
 * Add an account (id null) or change one: its name, kind, bank, last 4 digits, whose it is and who
 * else uses it. Remove is "not ours": its new payments are ignored and its history stays.
 */
@OptIn(ExperimentalMaterial3Api::class, ExperimentalLayoutApi::class)
@Composable
fun AccountEditor(vm: MainViewModel, id: Long?, onClose: () -> Unit) {
    val ui by vm.accounts.collectAsStateWithLifecycle()
    LaunchedEffect(Unit) { if (!ui.loaded) vm.refreshAccounts() }
    val acct = id?.let { i -> ui.list.firstOrNull { it.id == i } }
    val members = vm.settings.members
    val me = members?.me
    var nickname by remember(acct) { mutableStateOf(acct?.nickname.orEmpty()) }
    var kind by remember(acct) { mutableStateOf(acct?.kind ?: "bank") }
    var institution by remember(acct) { mutableStateOf(acct?.institution.orEmpty()) }
    var last4 by remember(acct) { mutableStateOf(acct?.last4.orEmpty()) }
    var owner by remember(acct) { mutableStateOf(acct?.ownerId ?: me) }
    var users by remember(acct) { mutableStateOf(acct?.users?.toSet() ?: emptySet()) }
    var manager by remember(acct) { mutableStateOf(acct?.managerId ?: me) }
    var error by remember { mutableStateOf<String?>(null) }

    ModalBottomSheet(onDismissRequest = onClose, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true), containerColor = HomeColors.Ground) {
        Column(
            Modifier.fillMaxWidth().verticalScroll(rememberScrollState()).padding(start = 20.dp, end = 20.dp, bottom = 32.dp),
            verticalArrangement = Arrangement.spacedBy(10.dp),
        ) {
            Text(if (id == null) "Add an account" else "Edit account", style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
            if (id != null && acct == null) {
                if (!ui.loaded) CircularProgressIndicator() else Text("This account isn't on your list any more.", color = HomeColors.Muted)
                return@Column
            }
            if (acct != null && !acct.verified) {
                Text("Added from a message. Check it's right, and say whose it is.", color = HomeColors.Muted, style = MaterialTheme.typography.bodyMedium)
            }
            OutlinedTextField(nickname, { nickname = it }, label = { Text("Name (optional)") }, placeholder = { Text("Salary account, Travel card…") },
                singleLine = true, modifier = Modifier.fillMaxWidth())
            Text("Kind", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
            FlowRow(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                AccountKinds.ALL.forEach { (k, label) -> FilterChip(selected = kind == k, onClick = { kind = k }, label = { Text(label) }) }
            }
            if (kind != "cash") {
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    OutlinedTextField(institution, { institution = it }, label = { Text("Bank or issuer") }, singleLine = true, modifier = Modifier.weight(1f))
                    OutlinedTextField(last4, { if (it.length <= 4 && it.all(Char::isDigit)) last4 = it }, label = { Text("Last 4") }, singleLine = true,
                        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number), modifier = Modifier.weight(0.6f))
                }
            }
            val list = members?.members.orEmpty()
            if (list.size > 1) {
                Text("Primary holder", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
                Text("Its payments are booked under them.", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
                FlowRow(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                    list.forEach { m ->
                        FilterChip(selected = owner == m.id, onClick = {
                            if (manager == owner) manager = m.id
                            users = users - m.id
                            owner = m.id
                        }, label = { Text(if (m.id == me) "Me" else m.displayName) })
                    }
                }
                Text("Joint holders and others who use it", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
                FlowRow(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                    list.filter { it.id != owner }.forEach { m ->
                        FilterChip(selected = m.id in users, onClick = {
                            users = if (m.id in users) users - m.id else users + m.id
                            if (m.id !in users && manager == m.id) manager = owner
                        }, label = { Text(if (m.id == me) "Me" else m.displayName) })
                    }
                }
                Text("Who manages it?", style = MaterialTheme.typography.labelLarge, color = HomeColors.Muted)
                Text("They get its questions. Everyone on it can see its payments.", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
                FlowRow(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                    list.filter { it.id == owner || it.id in users }.forEach { m ->
                        FilterChip(selected = manager == m.id, onClick = { manager = m.id }, label = { Text(if (m.id == me) "Me" else m.displayName) })
                    }
                }
            }
            error?.let { Text(it, color = MaterialTheme.colorScheme.error) }
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(
                    enabled = !ui.saving && (kind == "cash" || institution.isNotBlank()) && (last4.isEmpty() || last4.length == 4),
                    colors = ButtonDefaults.buttonColors(containerColor = HomeColors.Ink),
                    onClick = {
                        val u = users.filter { it != owner }
                        val mgr = listOfNotNull(manager?.takeIf { it != owner && it in u })
                        if (acct == null) {
                            vm.saveAccount(
                                null,
                                NewAccount(kind, institution.trim(), last4.ifBlank { null }, owner),
                                AccountPatch(nickname = nickname.trim().ifBlank { null }, users = u.ifEmpty { null }, managers = mgr.ifEmpty { null }),
                            ) { e -> if (e == null) onClose() else error = e }
                        } else {
                            vm.saveAccount(
                                acct.id,
                                null,
                                AccountPatch(
                                    nickname = nickname.trim(),
                                    kind = kind.takeIf { it != acct.kind },
                                    institution = institution.trim().takeIf { it != acct.institution },
                                    last4 = last4.takeIf { it != acct.last4.orEmpty() },
                                    ownerId = owner?.takeIf { it != acct.ownerId },
                                    users = u,
                                    managers = mgr,
                                    verified = true,
                                ),
                            ) { e -> if (e == null) onClose() else error = e }
                        }
                    },
                ) { Text(if (acct == null) "Add" else if (!acct.verified) "Looks right, save" else "Save") }
                TextButton(onClick = onClose) { Text("Cancel") }
            }
            if (acct != null) {
                OutlinedButton(onClick = { vm.removeAccount(acct.id) { e -> if (e == null) onClose() else error = e } }) {
                    Text("Not ours: remove it and ignore its payments", color = MaterialTheme.colorScheme.error)
                }
            }
        }
    }
}
