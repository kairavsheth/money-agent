package money.agent.app.ui

import android.app.DatePickerDialog
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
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
import money.agent.core.api.DetailField
import money.agent.core.api.DetailsUpdate
import java.time.LocalDate

/**
 * "My details": the name, date of birth, PAN and mobile number banks build statement passwords
 * from. Write-only: the server never sends a value back, so this screen only shows whether each
 * is saved (with the last two characters of the PAN and mobile). Typed values are wiped after saving.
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
    val clear = remember { mutableStateOf(setOf<String>()) }
    fun wipe() {
        name = ""; dob = null; pan = ""; mobile = ""; clear.value = emptySet()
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

        val changed = name.isNotBlank() || dob != null || pan.isNotBlank() || mobile.isNotBlank() || clear.value.isNotEmpty()
        Button(
            enabled = changed && !busy,
            onClick = {
                vm.saveDetails(
                    DetailsUpdate(legalName = name.trim(), dob = dob?.toString().orEmpty(), pan = pan, mobile = mobile, clear = clear.value.toList()),
                ) { ok -> if (ok) wipe() }
            },
        ) { Text("Save") }
        Text(
            "Saving tries any locked statements again within 15 minutes.",
            style = MaterialTheme.typography.bodySmall,
            modifier = Modifier.padding(bottom = 24.dp),
        )
    }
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
