package money.agent.app.ui

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.provider.ContactsContract
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Card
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
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.longOrNull
import money.agent.core.Money
import money.agent.core.api.Contact
import money.agent.core.people.Upi

/** Balances between members, settle-ups with a UPI link, the inbox, and contacts to pay. */
@Composable
fun PeopleScreen(vm: MainViewModel) {
    val people by vm.people.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    val context = LocalContext.current
    val lifecycle = LocalLifecycleOwner.current.lifecycle
    LaunchedEffect(Unit) { lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) { vm.refreshPeople() } }

    var picked by remember { mutableStateOf<Pair<String, String>?>(null) }
    var paying by remember { mutableStateOf<PayTarget?>(null) }
    // A phone-number pick grants access to that one row; no contacts permission is needed.
    val pick = rememberLauncherForActivityResult(ActivityResultContracts.StartActivityForResult()) { res ->
        res.data?.data?.let { uri -> readPicked(context, uri)?.let { picked = it } }
    }

    LazyColumn(Modifier.padding(horizontal = 16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
        item {
            Row(Modifier.fillMaxWidth().padding(top = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                Text("Balances", style = MaterialTheme.typography.titleMedium, modifier = Modifier.weight(1f))
                TextButton(onClick = { vm.refreshPeople() }, enabled = !busy) { Text("Refresh") }
            }
        }
        val b = people.balances
        if (b == null || (b.balances.isEmpty() && b.allowances.isEmpty())) item { Text("All square.", style = MaterialTheme.typography.bodyMedium) }
        b?.balances?.let { list ->
            items(list) { x -> Text("${people.name(x.debtorMemberId)} owe${if (x.debtorMemberId == people.members?.me) "" else "s"} ${people.name(x.creditorMemberId)} ${Money.display(x.amountPaise)}") }
        }
        b?.allowances?.let { list ->
            items(list) { x -> Text("${people.name(x.giverMemberId)} supported ${people.name(x.receiverMemberId)} with ${Money.display(x.amountPaise)}", style = MaterialTheme.typography.bodySmall) }
        }
        if ((b?.unattributed ?: 0) > 0) item {
            Text("${b?.unattributed} payments still need \"who made this?\"", style = MaterialTheme.typography.bodySmall)
        }

        item { HorizontalDivider(); Text("Inbox", style = MaterialTheme.typography.titleMedium, modifier = Modifier.padding(top = 8.dp)) }
        if (people.inbox.isEmpty()) item { Text("Nothing waiting.", style = MaterialTheme.typography.bodyMedium) }
        items(people.inbox, key = { it.id }) { item ->
            Card(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(12.dp)) {
                    Text(item.title)
                    if (item.kind == "settle_up") {
                        val p = item.payload as? JsonObject
                        val vpa = p?.get("vpa")?.jsonPrimitive?.content.orEmpty()
                        val name = p?.get("creditor_name")?.jsonPrimitive?.content.orEmpty()
                        val amount = p?.get("amount_paise")?.jsonPrimitive?.longOrNull ?: 0
                        if (vpa.isNotEmpty() && Upi.validVpa(Upi.normalizeVpa(vpa))) {
                            OutlinedButton(onClick = { paying = PayTarget(vpa, name, amount, "Settle up") }) { Text("Pay ${Money.display(amount)}") }
                        } else {
                            Text("$name has no UPI ID on file yet.", style = MaterialTheme.typography.bodySmall)
                        }
                    }
                }
            }
        }

        item {
            HorizontalDivider()
            Row(Modifier.fillMaxWidth().padding(top = 8.dp), verticalAlignment = Alignment.CenterVertically) {
                Text("Contacts", style = MaterialTheme.typography.titleMedium, modifier = Modifier.weight(1f))
                TextButton(onClick = {
                    pick.launch(Intent(Intent.ACTION_PICK).setType(ContactsContract.CommonDataKinds.Phone.CONTENT_TYPE))
                }) { Text("Add") }
            }
            Text("Only a hash of the number is stored, never the number.", style = MaterialTheme.typography.bodySmall)
        }
        items(people.contacts, key = { it.phoneSha256 ?: it.name }) { c -> ContactRow(c, vm) { vpa -> paying = PayTarget(vpa, c.name, 0, "") } }
    }

    picked?.let { (name, number) ->
        AddContactDialog(name, onDismiss = { picked = null }) { vpa -> vm.addContact(name, number, vpa); picked = null }
    }
    paying?.let { t -> PayDialog(t, onDismiss = { paying = null }) }
}

@Composable
private fun ContactRow(c: Contact, vm: MainViewModel, onPay: (String) -> Unit) {
    Column(Modifier.fillMaxWidth().padding(vertical = 6.dp)) {
        Text(c.name, style = MaterialTheme.typography.titleSmall)
        c.vpas.forEach { v ->
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(v.vpa + if (v.confirmed) "" else " (seen in a ${v.learnedFrom ?: "payment"})", Modifier.weight(1f), style = MaterialTheme.typography.bodySmall)
                if (v.confirmed) TextButton(onClick = { onPay(v.vpa) }) { Text("Pay") }
                else TextButton(onClick = { vm.confirmVpa(c, v.vpa) }) { Text("Accept") }
            }
        }
    }
}

@Composable
private fun AddContactDialog(name: String, onDismiss: () -> Unit, onSave: (String) -> Unit) {
    var vpa by remember { mutableStateOf("") }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("Add $name") },
        text = { OutlinedTextField(vpa, { vpa = it }, label = { Text("UPI ID (optional)") }, singleLine = true) },
        confirmButton = { TextButton(onClick = { onSave(vpa) }) { Text("Save") } },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Cancel") } },
    )
}

data class PayTarget(val vpa: String, val name: String, val amountPaise: Long, val note: String)

/**
 * Builds the upi:// link and hands it to the member's UPI app through the system chooser. The app
 * never learns whether the payment went through: the debit SMS or notification confirms it.
 */
@Composable
private fun PayDialog(t: PayTarget, onDismiss: () -> Unit) {
    val context = LocalContext.current
    var amount by remember { mutableStateOf(if (t.amountPaise > 0) Money.format(t.amountPaise) else "") }
    var note by remember { mutableStateOf(t.note) }
    var opened by remember { mutableStateOf(false) }
    val paise = Money.parseRupees(amount)
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text("Pay ${t.name.ifBlank { t.vpa }}") },
        text = {
            Column {
                Text(t.vpa, style = MaterialTheme.typography.bodySmall)
                OutlinedTextField(amount, { amount = it }, label = { Text("Amount (₹)") }, singleLine = true)
                OutlinedTextField(note, { note = it }, label = { Text("Note") }, singleLine = true)
                if (opened) {
                    Text("If your UPI app refused the amount, open it without one; the amount is copied.", style = MaterialTheme.typography.bodySmall)
                    TextButton(onClick = {
                        paise?.let { copy(context, Money.format(it)) }
                        openUpi(context, Upi.link(t.vpa, t.name, 0, note))
                    }) { Text("Open without amount") }
                }
            }
        },
        confirmButton = {
            TextButton(enabled = paise != null && paise > 0, onClick = {
                opened = openUpi(context, Upi.link(t.vpa, t.name, paise ?: 0, note))
            }) { Text("Open UPI app") }
        },
        dismissButton = { TextButton(onClick = onDismiss) { Text("Close") } },
    )
}

private fun openUpi(context: Context, link: String): Boolean {
    if (link.isEmpty()) return false
    val i = Intent(Intent.ACTION_VIEW, Uri.parse(link))
    return runCatching { context.startActivity(Intent.createChooser(i, "Pay with")) }.isSuccess
}

private fun copy(context: Context, text: String) {
    context.getSystemService(ClipboardManager::class.java).setPrimaryClip(ClipData.newPlainText("amount", text))
}

private fun readPicked(context: Context, uri: Uri): Pair<String, String>? {
    val cols = arrayOf(ContactsContract.CommonDataKinds.Phone.DISPLAY_NAME, ContactsContract.CommonDataKinds.Phone.NUMBER)
    return context.contentResolver.query(uri, cols, null, null, null)?.use { c ->
        if (!c.moveToFirst()) null else (c.getString(0) ?: "") to (c.getString(1) ?: "")
    }?.takeIf { it.second.isNotBlank() }
}
