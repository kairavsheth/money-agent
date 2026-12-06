package money.agent.app.ui

import android.Manifest
import android.app.DatePickerDialog
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.material3.Button
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.unit.dp
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.repeatOnLifecycle
import kotlinx.coroutines.delay
import money.agent.app.sync.BackfillProgress
import java.time.LocalDate

/**
 * "Read past history": pick a date and every source is read back to it (the household's mailboxes,
 * everyone's Splitwise, and each phone's SMS inbox), with how far each has got.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun BackfillScreen(vm: MainViewModel) {
    val status by vm.backfill.collectAsStateWithLifecycle()
    val mine by BackfillProgress.state.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    val context = LocalContext.current
    val lifecycle = LocalLifecycleOwner.current.lifecycle
    LaunchedEffect(Unit) {
        lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) {
            while (true) {
                vm.refreshBackfill()
                delay(30_000)
            }
        }
    }

    val today = remember { LocalDate.now() }
    var picked by remember { mutableStateOf<LocalDate?>(null) }
    var pending by remember { mutableStateOf<LocalDate?>(null) }
    // SMS permission is asked when a backfill starts; without it the rest still runs.
    val ask = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) {
        val d = pending
        if (d != null) vm.startBackfill(d) else vm.refreshBackfill() // picks this phone's part up again
        pending = null
    }
    fun start(d: LocalDate) {
        if (BackfillProgress.canReadSms(context)) vm.startBackfill(d) else { pending = d; ask.launch(Manifest.permission.READ_SMS) }
    }
    val fyStart = LocalDate.of(if (today.monthValue >= 4) today.year else today.year - 1, 4, 1)
    val presets = listOf(
        "3 months" to today.minusMonths(3),
        "6 months" to today.minusMonths(6),
        "Since 1 April" to fyStart,
        "Last FY too" to fyStart.minusYears(1),
        "1 year" to today.minusYears(1),
    )

    LazyColumn(Modifier.padding(horizontal = 16.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
        item {
            Text(
                "Read your bank SMS, money mail and Splitwise back to a date. Nothing is added twice, " +
                    "and only money messages are kept.",
                style = MaterialTheme.typography.bodyMedium,
            )
        }
        item {
            FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                presets.forEach { (label, d) ->
                    FilterChip(selected = picked == d, onClick = { picked = d }, label = { Text(label) })
                }
                FilterChip(
                    selected = picked != null && presets.none { it.second == picked },
                    onClick = {
                        val d = picked ?: today.minusMonths(6)
                        DatePickerDialog(context, { _, y, m, day -> picked = LocalDate.of(y, m + 1, day) }, d.year, d.monthValue - 1, d.dayOfMonth)
                            .apply { datePicker.maxDate = System.currentTimeMillis() }
                            .show()
                    },
                    label = { Text(picked?.takeIf { p -> presets.none { it.second == p } }?.toString() ?: "Pick a date") },
                )
            }
        }
        item {
            Button(onClick = { picked?.let(::start) }, enabled = !busy && picked != null) {
                Text(picked?.let { "Read back to $it" } ?: "Pick how far back")
            }
        }
        val st = status
        val run = st?.run
        if (run == null) {
            item { Text("No backfill yet.", style = MaterialTheme.typography.bodySmall) }
            return@LazyColumn
        }
        item { HorizontalDivider() }
        item {
            Text(
                "Reading back to ${run.since}" + if (st.done) " · mail and Splitwise done" else "",
                style = MaterialTheme.typography.titleMedium,
            )
        }
        if (st.mailboxes.isNotEmpty()) item { Text("Email", style = MaterialTheme.typography.titleSmall) }
        st.mailboxes.forEach { m ->
            item {
                Line(
                    m.address,
                    when (m.state) {
                        "done" -> "done"
                        "reading" -> "reading: ${m.listed} found" + if (m.queued > 0) ", ${m.queued} to check" else ""
                        else -> m.note ?: m.state
                    },
                )
            }
        }
        if (st.splitwise.isNotEmpty()) item { Text("Splitwise", style = MaterialTheme.typography.titleSmall) }
        st.splitwise.forEach { s ->
            item { Line(s.member, if (s.state == "waiting") "at the next sync" else s.note ?: s.state) }
        }
        item { Text("Phones (SMS)", style = MaterialTheme.typography.titleSmall) }
        val me = vm.settings.registration.value?.deviceId
        st.phones.forEach { p ->
            val local = mine?.takeIf { p.deviceId == me && it.runId == run.id }
            val scanned = local?.scanned ?: p.scanned
            val captured = local?.captured ?: p.captured
            val note = local?.note ?: p.note
            val state = when {
                local?.done == true || p.state == "done" -> "done: $scanned SMS read, $captured bank messages added"
                local != null || p.state == "reading" -> "reading: $scanned SMS read, $captured added"
                else -> "when the phone next syncs (open the app on it)"
            }
            item { Line(p.label.ifBlank { "Phone ${p.deviceId}" } + " · " + p.member, state + (note?.let { "\n$it" } ?: "")) }
        }
        if (me != null && !BackfillProgress.canReadSms(context)) {
            item {
                OutlinedButton(onClick = { pending = null; ask.launch(Manifest.permission.READ_SMS) }) {
                    Text("Allow SMS reading on this phone")
                }
            }
        }
        item {
            Text(
                "Bank and UPI app notifications can't be read back: Android keeps no history of them. " +
                    "Old payments wait on the pending list instead of buzzing your phone.",
                style = MaterialTheme.typography.bodySmall,
                modifier = Modifier.padding(bottom = 24.dp),
            )
        }
    }
}

@Composable
private fun Line(what: String, state: String) {
    Row(Modifier.fillMaxWidth()) {
        Text(what, Modifier.weight(1f).padding(end = 8.dp), style = MaterialTheme.typography.bodyMedium)
        Text(state, Modifier.weight(1f), style = MaterialTheme.typography.bodySmall)
    }
}
