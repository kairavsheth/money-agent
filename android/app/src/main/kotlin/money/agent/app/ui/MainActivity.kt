package money.agent.app.ui

import android.Manifest
import android.annotation.SuppressLint
import android.app.TimePickerDialog
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.provider.Settings as AndroidSettings
import androidx.activity.ComponentActivity
import androidx.activity.compose.BackHandler
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.graphics.Color
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.compose.setContent
import androidx.activity.result.contract.ActivityResultContracts
import androidx.activity.viewModels
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.FilterChip
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.setValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.unit.dp
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.repeatOnLifecycle
import dagger.hilt.android.AndroidEntryPoint
import money.agent.app.capture.Health
import money.agent.app.data.CaptureRow
import money.agent.app.nudge.ChangeActivity
import money.agent.app.nudge.Nudger
import money.agent.app.update.Updater
import money.agent.core.Direction
import money.agent.core.Money
import money.agent.core.ParsedTxn
import money.agent.core.api.ApiJson
import money.agent.core.api.MoneyContext
import java.text.DateFormat
import java.time.LocalTime
import java.util.Date

@AndroidEntryPoint
class MainActivity : ComponentActivity() {
    private val vm: MainViewModel by viewModels()

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContent {
            MaterialTheme(colorScheme = AppColors) {
                Surface(Modifier.fillMaxSize().safeDrawingPadding(), color = HomeColors.Ground) { App(vm) }
            }
        }
    }
}

/** The app's colours: a warm ground, white cards, ink text and one blue accent. */
private val AppColors = lightColorScheme(
    primary = HomeColors.Accent,
    onPrimary = Color.White,
    secondaryContainer = HomeColors.AccentSoft,
    onSecondaryContainer = Color(0xFF1E3BA8),
    background = HomeColors.Ground,
    onBackground = HomeColors.Ink,
    surface = HomeColors.Ground,
    onSurface = HomeColors.Ink,
    onSurfaceVariant = HomeColors.Muted,
    surfaceContainerLow = Color.White,
    surfaceContainerHighest = Color(0xFFECEAE4),
    outline = HomeColors.Line,
)

@Composable
private fun App(vm: MainViewModel) {
    val reg by vm.settings.registration.collectAsStateWithLifecycle()
    val message by vm.message.collectAsStateWithLifecycle()
    Column(Modifier.fillMaxSize()) {
        if (reg == null || vm.settings.authFailed) {
            RegisterScreen(vm, reg?.serverUrl)
        } else {
            var page by rememberSaveable { mutableStateOf<Page?>(null) }
            val lifecycle = LocalLifecycleOwner.current.lifecycle
            LaunchedEffect(reg?.serverUrl) {
                lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) { vm.checkForUpdate() }
            }
            UpdateBar(vm)
            Box(Modifier.weight(1f).fillMaxWidth()) {
                val p = page
                var sourcesOf by remember { mutableStateOf<Pair<Long?, Long?>?>(null) }
                if (p == null) {
                    HomeScreen(vm, openPage = { page = it }, openTxn = { entry, proposal -> sourcesOf = entry to proposal })
                    sourcesOf?.let { (entry, proposal) -> TxnPageScreen(entry, proposal, vm, onClose = { sourcesOf = null }) }
                } else {
                    BackHandler { page = null }
                    PageFrame(p.title, onBack = { page = null }) {
                        when (p) {
                            Page.ACCOUNTS -> AccountsScreen(vm)
                            Page.PLANS -> PlansScreen(vm)
                            Page.AHEAD -> AheadScreen(vm)
                            Page.SUBSCRIPTIONS -> SubscriptionsScreen(vm)
                            Page.INVEST -> InvestScreen(vm)
                            Page.STAFF -> StaffScreen(vm)
                            Page.FAMILY -> FamilyInfoScreen(vm)
                            Page.PEOPLE -> PeopleScreen(vm)
                            Page.EMAIL -> EmailScreen(vm)
                            Page.CAPTURED -> CapturedScreen(vm) { page = Page.PLANS }
                            Page.SOURCES -> SourcesScreen(vm, openPage = { page = it })
                            Page.BACKFILL -> BackfillScreen(vm)
                            Page.DETAILS -> DetailsScreen(vm)
                            Page.SETUP -> SetupScreen(vm)
                        }
                    }
                }
            }
        }
        message?.let {
            Text(it, Modifier.fillMaxWidth().clickable { vm.message.value = null }.padding(12.dp), style = MaterialTheme.typography.bodySmall)
        }
    }
}

/** "Update available" across the top while a newer release is waiting; tap to download and install. */
@Composable
private fun UpdateBar(vm: MainViewModel) {
    val state by vm.updater.state.collectAsStateWithLifecycle()
    val context = LocalContext.current
    val (text, action) = when (val s = state) {
        is Updater.State.Idle -> return
        is Updater.State.Available -> "Update available: version ${s.release.versionName}" to "Update"
        is Updater.State.Downloading -> "Downloading update… ${s.percent}%" to null
        is Updater.State.Installing -> "Installing update…" to null
        is Updater.State.Failed -> "Update failed: ${s.reason}" to "Retry"
    }
    Surface(color = MaterialTheme.colorScheme.secondaryContainer, modifier = Modifier.fillMaxWidth()) {
        Row(Modifier.padding(horizontal = 16.dp, vertical = 6.dp), verticalAlignment = Alignment.CenterVertically) {
            Text(text, Modifier.weight(1f), style = MaterialTheme.typography.bodyMedium)
            if (action != null) {
                TextButton(onClick = {
                    val release = when (val s = state) {
                        is Updater.State.Available -> s.release
                        is Updater.State.Failed -> s.release
                        else -> return@TextButton
                    }
                    if (!vm.updater.canInstall()) {
                        // Android's "Install unknown apps" switch for this app; the user comes back and taps again.
                        context.startActivity(vm.updater.unknownSourcesIntent())
                    } else {
                        vm.installUpdate(release)
                    }
                }) { Text(action) }
            }
        }
    }
}

/** A page opened from the menu: a back arrow, its title, and the page under it. */
@Composable
private fun PageFrame(title: String, onBack: () -> Unit, content: @Composable () -> Unit) {
    Column(Modifier.fillMaxSize()) {
        Row(Modifier.fillMaxWidth().padding(horizontal = 4.dp, vertical = 8.dp), verticalAlignment = Alignment.CenterVertically) {
            IconButton(onClick = onBack) { Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = "Back") }
            Text(title, style = MaterialTheme.typography.titleLarge)
        }
        Box(Modifier.weight(1f).fillMaxWidth()) { content() }
    }
}

@Composable
private fun RegisterScreen(vm: MainViewModel, previousUrl: String?) {
    val busy by vm.busy.collectAsStateWithLifecycle()
    var url by remember { mutableStateOf(previousUrl ?: "https://") }
    var code by remember { mutableStateOf("") }
    var label by remember { mutableStateOf(Build.MODEL ?: "") }
    Column(Modifier.padding(20.dp), verticalArrangement = Arrangement.spacedBy(12.dp)) {
        Text("Join your household", style = MaterialTheme.typography.headlineSmall)
        if (vm.settings.authFailed) Text("The server stopped accepting this phone. Ask for a new invite code and register again.")
        Text("Ask the household admin for an invite code. This phone gets its own key, kept in its secure hardware.")
        OutlinedTextField(url, { url = it }, label = { Text("Server address") }, singleLine = true, modifier = Modifier.fillMaxWidth())
        OutlinedTextField(code, { code = it }, label = { Text("Invite code") }, singleLine = true, modifier = Modifier.fillMaxWidth())
        OutlinedTextField(label, { label = it }, label = { Text("Name for this phone") }, singleLine = true, modifier = Modifier.fillMaxWidth())
        Button(onClick = { vm.register(url, code, label) }, enabled = !busy && code.isNotBlank() && url.length > 8) {
            Text(if (busy) "Registering…" else "Register")
        }
    }
}

@Composable
private fun CapturedScreen(vm: MainViewModel, openPlans: () -> Unit) {
    val rows by vm.recent.collectAsStateWithLifecycle()
    val pendingEvents by vm.pendingEvents.collectAsStateWithLifecycle()
    val pendingAnswers by vm.pendingAnswers.collectAsStateWithLifecycle()
    val answerError by vm.answerError.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    val context = LocalContext.current
    Column(Modifier.padding(horizontal = 16.dp)) {
        Row(Modifier.fillMaxWidth().padding(vertical = 8.dp), verticalAlignment = Alignment.CenterVertically) {
            val last = vm.settings.lastSyncMillis
            Column(Modifier.weight(1f)) {
                Text("$pendingEvents to send, $pendingAnswers answers queued", style = MaterialTheme.typography.bodyMedium)
                Text(
                    if (last == 0L) "Never synced" else "Last sync ${DateFormat.getDateTimeInstance(DateFormat.SHORT, DateFormat.SHORT).format(Date(last))}",
                    style = MaterialTheme.typography.bodySmall,
                )
            }
            OutlinedButton(onClick = { vm.syncNow() }, enabled = !busy) { Text("Sync now") }
        }
        answerError?.let { Text("An answer is waiting: $it", style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error) }
        TripPicker(vm, openPlans)
        HorizontalDivider()
        if (rows.isEmpty()) Text("Nothing captured yet. Bank SMS and UPI app alerts show up here.", Modifier.padding(vertical = 16.dp))
        LazyColumn(contentPadding = PaddingValues(bottom = 88.dp)) {
            items(rows, key = { it.id }) { r ->
                CaptureItem(r) { context.startActivity(ChangeActivity.intent(context, r.id, r.proposalId)) }
                HorizontalDivider()
            }
        }
    }
}

/** Which budget (a trip, an event, a project) new payments are tagged to; the server tags each capture's entry to it. */
@Composable
private fun TripPicker(vm: MainViewModel, openPlans: () -> Unit) {
    val active by vm.settings.activeContext.collectAsStateWithLifecycle()
    val plans by vm.plans.collectAsStateWithLifecycle()
    var open by remember { mutableStateOf(false) }
    Row(Modifier.fillMaxWidth().padding(bottom = 6.dp), verticalAlignment = Alignment.CenterVertically) {
        FilterChip(
            selected = active != null,
            onClick = { open = true; vm.refreshPlans() },
            label = { Text(active?.let { "Budget: ${it.name}" } ?: "Tag to a budget?") },
        )
        if (active != null) TextButton(onClick = { vm.useForCaptures(null) }) { Text("Stop tagging") }
    }
    if (open) {
        val trips = plans.contexts.filter { it.status == MoneyContext.ACTIVE }
        AlertDialog(
            onDismissRequest = { open = false },
            title = { Text("Tag new payments to") },
            text = {
                Column {
                    if (plans.loaded && trips.isEmpty()) Text("No budget is running. Add a trip, event, wedding or project on the Plans tab, or confirm one suggested there.")
                    trips.forEach { c ->
                        Text(
                            c.name + (c.endsOn?.let { " (until $it)" } ?: ""),
                            Modifier.fillMaxWidth().clickable { vm.useForCaptures(c); open = false }.padding(vertical = 10.dp),
                        )
                    }
                    Text("None", Modifier.fillMaxWidth().clickable { vm.useForCaptures(null); open = false }.padding(vertical = 10.dp))
                }
            },
            confirmButton = { TextButton(onClick = { open = false; openPlans() }) { Text("Plans") } },
            dismissButton = { TextButton(onClick = { open = false }) { Text("Close") } },
        )
    }
}

@Composable
private fun CaptureItem(r: CaptureRow, onOpen: () -> Unit) {
    val p = remember(r.parsedJson) { r.parsedJson?.let { runCatching { ApiJson.decodeFromString(ParsedTxn.serializer(), it) }.getOrNull() } }
    val canAnswer = !r.answered && p != null && r.duplicateOf == null && r.resultStatus in setOf(null, "new")
    Column(Modifier.fillMaxWidth().clickable(enabled = canAnswer, onClick = onOpen).padding(vertical = 10.dp)) {
        Row {
            Text(
                p?.let { (if (it.direction == Direction.DEBIT) "−" else "+") + Money.display(it.amountPaise) } ?: "Not read",
                style = MaterialTheme.typography.titleSmall,
                modifier = Modifier.weight(1f),
            )
            Text(status(r), style = MaterialTheme.typography.labelSmall)
        }
        Text(p?.counterparty ?: p?.vpa ?: r.sender, style = MaterialTheme.typography.bodyMedium)
        r.suggested?.let { Text(Nudger.shortCategory(it), style = MaterialTheme.typography.bodySmall) }
        if (p == null) Text(r.textRedacted, style = MaterialTheme.typography.bodySmall, maxLines = 3)
    }
}

private fun status(r: CaptureRow): String = when {
    r.state == CaptureRow.STATE_REFUSED -> "refused: ${r.lastError.orEmpty().take(40)}"
    r.state == CaptureRow.STATE_PENDING -> if (r.attempts > 0) "waiting (${r.attempts} tries)" else "waiting"
    r.duplicateOf != null || r.resultStatus == "duplicate" -> "duplicate"
    r.answered -> "answered"
    else -> r.resultStatus?.removeSuffix("_checked") ?: "sent"
}

@SuppressLint("BatteryLife")
@Composable
private fun SetupScreen(vm: MainViewModel) {
    val context = LocalContext.current
    var tick by remember { mutableIntStateOf(0) }
    val lifecycle = LocalLifecycleOwner.current.lifecycle
    LaunchedEffect(Unit) { lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) { tick++ } }
    val perms = rememberLauncherForActivityResult(ActivityResultContracts.RequestMultiplePermissions()) { tick++ }
    val quiet by vm.settings.quietHours.collectAsStateWithLifecycle()
    val reg by vm.settings.registration.collectAsStateWithLifecycle()
    val locations = remember { (context.applicationContext as money.agent.app.MoneyApp).locations }

    LazyColumn(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
        item { Text("Capture needs all of these", style = MaterialTheme.typography.titleMedium) }
        item {
            Check("Read incoming bank SMS", tick.let { Health.smsPermission(context) }) {
                perms.launch(arrayOf(Manifest.permission.RECEIVE_SMS))
            }
        }
        item {
            Check("Find people in your contacts for splits", tick.let { money.agent.app.people.ContactBook.permitted(context) }) {
                perms.launch(arrayOf(Manifest.permission.READ_CONTACTS))
            }
        }
        item {
            Check("Show nudges", tick.let { Health.notificationsAllowed(context) }) {
                if (Build.VERSION.SDK_INT >= 33) perms.launch(arrayOf(Manifest.permission.POST_NOTIFICATIONS))
            }
        }
        item {
            Check("Read bank and UPI app notifications", tick.let { Health.listenerEnabled(context) }) {
                context.startActivity(Intent(AndroidSettings.ACTION_NOTIFICATION_LISTENER_SETTINGS))
            }
        }
        item {
            Check("Know where payments happen", tick.let { locations.permitted() }) {
                perms.launch(arrayOf(Manifest.permission.ACCESS_FINE_LOCATION, Manifest.permission.ACCESS_COARSE_LOCATION))
            }
            if (tick.let { locations.permitted() }) {
                Check("…also when the app is closed (Allow all the time)", tick.let { locations.backgroundPermitted() }) {
                    perms.launch(arrayOf(Manifest.permission.ACCESS_BACKGROUND_LOCATION))
                }
            }
            Text(
                "Wi-Fi and cell location only, no GPS. Places each payment (area and city) and spots trips.",
                style = MaterialTheme.typography.bodySmall,
            )
        }
        item {
            Check("Not stopped by battery saving", tick.let { Health.batteryUnrestricted(context) }) {
                context.startActivity(
                    Intent(AndroidSettings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, Uri.parse("package:${context.packageName}")),
                )
            }
        }
        item {
            Text(
                "On Android 13 and later, a sideloaded app must first be allowed: App info → ⋮ → Allow restricted settings. " +
                    "Then grant SMS and notification access. On phones that close background apps, also turn on autostart.",
                style = MaterialTheme.typography.bodySmall,
            )
            TextButton(onClick = {
                context.startActivity(Intent(AndroidSettings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:${context.packageName}")))
            }) { Text("Open App info") }
        }
        item { HorizontalDivider() }
        item {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text("Quiet hours", Modifier.weight(1f), style = MaterialTheme.typography.titleMedium)
                Switch(quiet.enabled, { vm.saveQuietHours(quiet.copy(enabled = it)) })
            }
            Text("Nudges still arrive, without sound or a pop-up.", style = MaterialTheme.typography.bodySmall)
        }
        item {
            Row {
                TimeButton("From", quiet.start) { vm.saveQuietHours(quiet.copy(start = it)) }
                Spacer(Modifier.padding(8.dp))
                TimeButton("Until", quiet.end) { vm.saveQuietHours(quiet.copy(end = it)) }
            }
        }
        item {
            Text(
                "Device ${reg?.deviceId} · member ${reg?.memberId} · ${reg?.serverUrl}",
                style = MaterialTheme.typography.bodySmall,
            )
        }
    }
}

@Composable
private fun Check(label: String, ok: Boolean, fix: () -> Unit) {
    Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
        Text((if (ok) "✓  " else "✗  ") + label, Modifier.weight(1f))
        if (!ok) TextButton(onClick = fix) { Text("Fix") }
    }
}

@Composable
private fun TimeButton(label: String, t: LocalTime, onPick: (LocalTime) -> Unit) {
    val context = LocalContext.current
    OutlinedButton(onClick = {
        TimePickerDialog(context, { _, h, m -> onPick(LocalTime.of(h, m)) }, t.hour, t.minute, true).show()
    }) { Text("$label %02d:%02d".format(t.hour, t.minute)) }
}

