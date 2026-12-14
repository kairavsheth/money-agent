package money.agent.app.ui

import android.content.Context
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowRight
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.lifecycle.repeatOnLifecycle
import money.agent.app.BuildConfig
import money.agent.app.capture.Health
import java.text.DateFormat
import java.util.Date

/**
 * The phone settings that catching payments on its own needs. Location is optional, so it isn't one
 * of them. Home shows "Finish setting up" while any is off.
 */
fun missingSetup(context: Context): List<String> = buildList {
    if (!Health.smsPermission(context)) add("Read bank SMS")
    if (!Health.listenerEnabled(context)) add("Read payment app alerts")
    if (!Health.notificationsAllowed(context)) add("Show nudges")
    if (!Health.batteryUnrestricted(context)) add("Battery saving")
}

/**
 * Settings: one list of everything set up once and then left alone. This phone (permissions, quiet
 * hours), what's being read (sources health), mailboxes, reading past history, my details, the raw
 * capture log, sync, and the version.
 */
@Composable
fun SettingsScreen(vm: MainViewModel, open: (Page) -> Unit) {
    val context = LocalContext.current
    val lifecycle = LocalLifecycleOwner.current.lifecycle
    var tick by remember { mutableIntStateOf(0) }
    LaunchedEffect(Unit) { lifecycle.repeatOnLifecycle(Lifecycle.State.RESUMED) { tick++; vm.refreshSourcesHealth() } }
    val health by vm.sourcesHealth.collectAsStateWithLifecycle()
    val busy by vm.busy.collectAsStateWithLifecycle()
    val pendingEvents by vm.pendingEvents.collectAsStateWithLifecycle()
    val reg by vm.settings.registration.collectAsStateWithLifecycle()
    val missing = remember(tick) { missingSetup(context) }

    LazyColumn(
        Modifier.fillMaxSize(),
        contentPadding = PaddingValues(start = 16.dp, end = 16.dp, top = 4.dp, bottom = 40.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        item {
            Group {
                SettingRow(Page.PHONE.title, if (missing.isEmpty()) "Everything needed is on" else "${missing.size} to turn on: ${missing.joinToString(", ")}",
                    warn = missing.isNotEmpty()) { open(Page.PHONE) }
                Divider()
                SettingRow(Page.SOURCES.title, when (health?.state) {
                    null -> "SMS, alerts, mailboxes and Splitwise for everyone"
                    "ok" -> "Everything is reading"
                    "quiet" -> "Reading; some sources have been quiet"
                    "stale" -> "Some sources haven't reported in a while"
                    else -> "Something needs fixing"
                }, warn = health?.state.let { it != null && it != "ok" && it != "quiet" }) { open(Page.SOURCES) }
                Divider()
                SettingRow(Page.EMAIL.title, "Link Gmail and choose which senders are read") { open(Page.EMAIL) }
            }
        }
        item {
            Group {
                SettingRow(Page.CATEGORIES.title, "The family's categories: add, rename, hide or merge them for everyone") { open(Page.CATEGORIES) }
                Divider()
                SettingRow(Page.DETAILS.title, "Name, date of birth, PAN and mobile, for opening locked statements") { open(Page.DETAILS) }
                Divider()
                SettingRow(Page.BACKFILL.title, "Read older messages, mail and Splitwise back to a date") { open(Page.BACKFILL) }
            }
        }
        item {
            Group {
                val last = vm.settings.lastSyncMillis
                SettingRow(
                    if (busy) "Syncing…" else "Sync now",
                    (if (last == 0L) "Never synced" else "Last synced ${DateFormat.getDateTimeInstance(DateFormat.SHORT, DateFormat.SHORT).format(Date(last))}") +
                        if (pendingEvents > 0) " · $pendingEvents waiting to send" else "",
                    chevron = false,
                ) { if (!busy) { vm.syncNow(); vm.refreshHome() } }
                Divider()
                SettingRow(Page.CAPTURED.title, "What this phone has read, for checking a missed payment") { open(Page.CAPTURED) }
            }
        }
        item {
            Text(
                "Money agent ${BuildConfig.VERSION_NAME} · this phone is device ${reg?.deviceId ?: "?"}, member ${reg?.memberId ?: "?"}",
                style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted, modifier = Modifier.padding(top = 4.dp, start = 4.dp),
            )
        }
    }
}

@Composable
private fun Group(content: @Composable () -> Unit) {
    Surface(shape = RoundedCornerShape(16.dp), color = Color.White, modifier = Modifier.fillMaxWidth()) {
        Column { content() }
    }
}

@Composable
private fun Divider() = HorizontalDivider(Modifier.padding(start = 16.dp), color = HomeColors.Line)

@Composable
private fun SettingRow(title: String, note: String, warn: Boolean = false, chevron: Boolean = true, onClick: () -> Unit) {
    androidx.compose.foundation.layout.Row(
        Modifier.fillMaxWidth().clickable(onClick = onClick).padding(horizontal = 16.dp, vertical = 14.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(2.dp)) {
            Text(title, style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.Medium)
            Text(note, style = MaterialTheme.typography.bodySmall, color = if (warn) MaterialTheme.colorScheme.error else HomeColors.Muted)
        }
        if (chevron) Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, contentDescription = null, tint = HomeColors.Muted)
    }
}
