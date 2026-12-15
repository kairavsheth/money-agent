package money.agent.app.ui

import android.app.DatePickerDialog
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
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
import androidx.compose.ui.text.input.KeyboardCapitalization
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import money.agent.core.api.CustomerId
import money.agent.core.api.DetailField
import money.agent.core.api.DetailsUpdate
import money.agent.core.api.HolderUpdate
import money.agent.core.api.HolderView
import java.time.LocalDate

/**
 * "My details": the name, date of birth, PAN, mobile number and bank customer IDs banks build
 * statement passwords from. Write-only: the server never sends a value back, so this screen only
 * shows whether each is saved (with the last two characters of the PAN, mobile and IDs). Typed
 * values are wiped after saving. Below: remembered statement passwords (forget one), and for the
 * admin the account holders who don't use the app (an HUF).
 */
@Composable
fun DetailsScreen(vm: MainViewModel) {
    val view by vm.details.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    val context = LocalContext.current
    LaunchedEffect(Unit) { vm.refreshDetails() }

    var name by remember { mutableStateOf("") }
    var dob by remember { mutableStateOf<LocalDate?>(null) }
    var pan by remember { mutableStateOf("") }
    var mobile by remember { mutableStateOf("") }
    var bank by remember { mutableStateOf("") }
    var customerId by remember { mutableStateOf("") }
    val clear = remember { mutableStateOf(setOf<String>()) }
    fun wipe() {
        name = ""; dob = null; pan = ""; mobile = ""; bank = ""; customerId = ""; clear.value = emptySet()
    }
    val noLearn = KeyboardOptions(autoCorrectEnabled = false)

    Column(
        Modifier.padding(horizontal = 16.dp).verticalScroll(rememberScrollState()),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        Text(
            "Banks and brokers lock emailed statements with a password made from these. Saved details " +
                "are encrypted on the server and never shown again, here or anywhere in the app. " +
                "Type only what you want to add or change.",
            style = MaterialTheme.typography.bodyMedium,
        )
        val v = view
        if (v != null && !v.configured) {
            Text("The server can't store details yet.", color = MaterialTheme.colorScheme.error)
        }

        Field("Legal name, as the bank prints it", v?.legalName, "legal_name", clear) {
            OutlinedTextField(
                name, { name = it }, singleLine = true, modifier = Modifier.fillMaxWidth(),
                label = { Text("New name") },
                keyboardOptions = noLearn.copy(capitalization = KeyboardCapitalization.Characters),
            )
        }
        Field("Date of birth", v?.dob, "dob", clear) {
            OutlinedButton(onClick = {
                val d = dob ?: LocalDate.now().minusYears(25)
                DatePickerDialog(context, { _, y, m, day -> dob = LocalDate.of(y, m + 1, day) }, d.year, d.monthValue - 1, d.dayOfMonth)
                    .apply { datePicker.maxDate = System.currentTimeMillis() }
                    .show()
            }) { Text(dob?.toString() ?: "Pick a date") }
        }
        Field("PAN", v?.pan, "pan", clear) {
            OutlinedTextField(
                pan, { pan = it.uppercase().filter(Char::isLetterOrDigit).take(10) }, singleLine = true,
                modifier = Modifier.fillMaxWidth(), label = { Text("New PAN") },
                keyboardOptions = noLearn.copy(capitalization = KeyboardCapitalization.Characters),
            )
        }
        Field("Registered mobile number", v?.mobile, "mobile", clear) {
            OutlinedTextField(
                mobile, { mobile = it.filter(Char::isDigit).takeLast(10) }, singleLine = true,
                modifier = Modifier.fillMaxWidth(), label = { Text("New number") },
                keyboardOptions = noLearn.copy(keyboardType = KeyboardType.Phone),
            )
        }

        Text("Bank customer IDs", style = MaterialTheme.typography.titleSmall)
        Text(
            "Some banks lock statements with your customer ID (HDFC uses it for account statements). One per bank.",
            style = MaterialTheme.typography.bodySmall,
        )
        v?.customerIds?.forEach { c ->
            val key = "customer_id:" + c.bank
            val removing = key in clear.value
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                Text(
                    c.bank + if (removing) " · will be removed" else (c.hint?.let { " · $it" } ?: " · saved"),
                    style = MaterialTheme.typography.bodyMedium, modifier = Modifier.weight(1f),
                )
                TextButton(onClick = { clear.value = if (removing) clear.value - key else clear.value + key }) {
                    Text(if (removing) "Keep" else "Remove")
                }
            }
        }
        CustomerIdInput(bank, { bank = it }, customerId, { customerId = it })

        val newId = bank.isNotBlank() && customerId.isNotBlank()
        val changed = name.isNotBlank() || dob != null || pan.isNotBlank() || mobile.isNotBlank() || clear.value.isNotEmpty() || newId
        Button(
            enabled = changed && !busy && (customerId.isBlank() || bank.isNotBlank()),
            onClick = {
                vm.saveDetails(
                    DetailsUpdate(
                        legalName = name.trim(), dob = dob?.toString().orEmpty(), pan = pan, mobile = mobile,
                        customerIds = if (newId) listOf(CustomerId(bank.trim(), customerId)) else emptyList(),
                        clear = clear.value.toList(),
                    ),
                ) { ok -> if (ok) wipe() }
            },
        ) { Text("Save") }
        Text(
            "Saving tries any locked statements again within 15 minutes.",
            style = MaterialTheme.typography.bodySmall,
        )

        if (v != null && v.remembered.isNotEmpty()) {
            Text("Remembered statement passwords", style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(top = 12.dp))
            Text(
                "Passwords you typed into a locked statement and asked to remember. They are encrypted and never shown.",
                style = MaterialTheme.typography.bodySmall,
            )
            v.remembered.forEach { p ->
                Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                    Column(Modifier.weight(1f)) {
                        Text(p.account?.takeIf { it.isNotBlank() } ?: p.sender, style = MaterialTheme.typography.bodyMedium)
                        if (!p.account.isNullOrBlank()) Text("From " + p.sender, style = MaterialTheme.typography.bodySmall)
                    }
                    TextButton(enabled = !busy, onClick = { vm.forgetPassword(p.id) }) { Text("Forget") }
                }
            }
        }

        if (v != null && v.canManageHolders) {
            Holders(vm, v.holders, busy)
        }
        Spacer(Modifier.height(24.dp))
    }
}

/** A bank name and its customer ID, typed together. */
@Composable
private fun CustomerIdInput(bank: String, onBank: (String) -> Unit, id: String, onId: (String) -> Unit) {
    val noLearn = KeyboardOptions(autoCorrectEnabled = false)
    Row(horizontalArrangement = Arrangement.spacedBy(8.dp), modifier = Modifier.fillMaxWidth()) {
        OutlinedTextField(
            bank, onBank, singleLine = true, modifier = Modifier.weight(1f), label = { Text("Bank") },
            placeholder = { Text("HDFC Bank") }, keyboardOptions = noLearn.copy(capitalization = KeyboardCapitalization.Words),
        )
        OutlinedTextField(
            id, { onId(it.filterNot(Char::isWhitespace).take(40)) }, singleLine = true, modifier = Modifier.weight(1f),
            label = { Text("Customer ID") }, keyboardOptions = noLearn,
        )
    }
}

/**
 * The admin's list of account holders who don't use the app (an HUF, a grandparent): their
 * statements open with these details too. Write-only like the member's own.
 */
@Composable
private fun Holders(vm: MainViewModel, holders: List<HolderView>, busy: Boolean) {
    var editing by remember { mutableStateOf<HolderView?>(null) }
    var adding by remember { mutableStateOf(false) }
    Text("Account holders who don't use the app", style = MaterialTheme.typography.titleSmall, modifier = Modifier.padding(top = 12.dp))
    Text(
        "For statements of someone like an HUF: add their PAN, date of birth (or formation) and bank customer IDs. Only you, the admin, see this list.",
        style = MaterialTheme.typography.bodySmall,
    )
    holders.forEach { h ->
        Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(h.name, style = MaterialTheme.typography.bodyMedium)
                val saved = listOfNotNull(
                    "name".takeIf { h.legalName.set }, "date".takeIf { h.dob.set },
                    h.pan.takeIf { it.set }?.let { "PAN " + (it.hint ?: "") }, h.mobile.takeIf { it.set }?.let { "mobile " + (it.hint ?: "") },
                ) + h.customerIds.map { it.bank + " " + (it.hint ?: "") }
                Text(if (saved.isEmpty()) "Nothing saved yet" else "Saved: " + saved.joinToString(", ") { it.trim() }, style = MaterialTheme.typography.bodySmall)
            }
            TextButton(enabled = !busy, onClick = { editing = h }) { Text("Edit") }
        }
    }
    OutlinedButton(enabled = !busy, onClick = { adding = true }) { Text("Add an account holder") }
    if (adding || editing != null) {
        HolderDialog(vm, editing, busy) { adding = false; editing = null }
    }
}

@Composable
private fun HolderDialog(vm: MainViewModel, holder: HolderView?, busy: Boolean, close: () -> Unit) {
    val context = LocalContext.current
    var name by remember { mutableStateOf(holder?.name.orEmpty()) }
    var pan by remember { mutableStateOf("") }
    var dob by remember { mutableStateOf<LocalDate?>(null) }
    var bank by remember { mutableStateOf("") }
    var customerId by remember { mutableStateOf("") }
    var clear by remember { mutableStateOf(setOf<String>()) }
    val noLearn = KeyboardOptions(autoCorrectEnabled = false)
    AlertDialog(
        onDismissRequest = close,
        title = { Text(if (holder == null) "Add an account holder" else holder.name) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState()), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                OutlinedTextField(
                    name, { name = it }, singleLine = true, modifier = Modifier.fillMaxWidth(), label = { Text("Name, e.g. Nitin HUF") },
                    keyboardOptions = noLearn.copy(capitalization = KeyboardCapitalization.Words),
                )
                OutlinedTextField(
                    pan, { pan = it.uppercase().filter(Char::isLetterOrDigit).take(10) }, singleLine = true, modifier = Modifier.fillMaxWidth(),
                    label = { Text(if (holder?.pan?.set == true) "New PAN (saved ${holder.pan.hint.orEmpty()})" else "PAN") },
                    keyboardOptions = noLearn.copy(capitalization = KeyboardCapitalization.Characters),
                )
                OutlinedButton(onClick = {
                    val d = dob ?: LocalDate.now().minusYears(25)
                    DatePickerDialog(context, { _, y, m, day -> dob = LocalDate.of(y, m + 1, day) }, d.year, d.monthValue - 1, d.dayOfMonth)
                        .apply { datePicker.maxDate = System.currentTimeMillis() }
                        .show()
                }) { Text(dob?.toString() ?: if (holder?.dob?.set == true) "Date of birth or formation: saved" else "Date of birth or formation") }
                holder?.customerIds?.forEach { c ->
                    val key = "customer_id:" + c.bank
                    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                        Text(c.bank + (if (key in clear) " · will be removed" else " · " + (c.hint ?: "saved")), Modifier.weight(1f), style = MaterialTheme.typography.bodyMedium)
                        TextButton(onClick = { clear = if (key in clear) clear - key else clear + key }) { Text(if (key in clear) "Keep" else "Remove") }
                    }
                }
                CustomerIdInput(bank, { bank = it }, customerId, { customerId = it })
                if (holder != null) {
                    TextButton(enabled = !busy, onClick = { vm.deleteHolder(holder.id); close() }) {
                        Text("Remove ${holder.name} and their details", color = MaterialTheme.colorScheme.error)
                    }
                }
            }
        },
        confirmButton = {
            TextButton(
                enabled = !busy && name.isNotBlank() && (customerId.isBlank() || bank.isNotBlank()),
                onClick = {
                    val ids = if (bank.isNotBlank() && customerId.isNotBlank()) listOf(CustomerId(bank.trim(), customerId)) else emptyList()
                    vm.saveHolder(
                        holder?.id,
                        HolderUpdate(name = name.trim(), pan = pan, dob = dob?.toString().orEmpty(), customerIds = ids, clear = clear.toList()),
                    ) { ok -> if (ok) close() }
                },
            ) { Text("Save") }
        },
        dismissButton = { TextButton(onClick = close) { Text("Cancel") } },
    )
}

/** One detail: whether it is saved, a way to remove it, and the input for a new value. */
@Composable
private fun Field(title: String, state: DetailField?, key: String, clear: androidx.compose.runtime.MutableState<Set<String>>, input: @Composable () -> Unit) {
    val removing = key in clear.value
    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
        Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
            Column(Modifier.weight(1f)) {
                Text(title, style = MaterialTheme.typography.titleSmall)
                Text(
                    when {
                        removing -> "Will be removed"
                        state?.set == true -> "Saved" + (state.hint?.let { " · $it" } ?: "")
                        else -> "Not added"
                    },
                    style = MaterialTheme.typography.bodySmall,
                )
            }
            if (state?.set == true) {
                TextButton(onClick = { clear.value = if (removing) clear.value - key else clear.value + key }) {
                    Text(if (removing) "Keep" else "Remove")
                }
            }
        }
        if (!removing) input()
    }
}
