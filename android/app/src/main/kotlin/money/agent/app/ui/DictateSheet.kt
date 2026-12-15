package money.agent.app.ui

import android.Manifest
import android.content.pm.PackageManager
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.unit.dp
import androidx.core.content.ContextCompat
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import kotlinx.coroutines.delay
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.longOrNull
import money.agent.app.dictation.OnDeviceSpeech
import money.agent.app.dictation.Recorder
import money.agent.app.nudge.Nudger
import money.agent.core.Money
import money.agent.core.api.DictationCard

/** Say (or type) a spend, a reminder or a question; the server reads it and answers with a card. */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun DictateSheet(vm: MainViewModel, onClose: () -> Unit) {
    androidx.compose.runtime.LaunchedEffect(Unit) { money.agent.app.telemetry.Telemetry.screen("dictate") }
    val state by vm.dictation.collectAsStateWithLifecycle()
    val sheet = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    ModalBottomSheet(onDismissRequest = { vm.clearDictation(); onClose() }, sheetState = sheet) {
        Column(Modifier.padding(horizontal = 20.dp).padding(bottom = 24.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            val card = state.card
            when {
                state.sending -> Row(verticalAlignment = Alignment.CenterVertically) {
                    CircularProgressIndicator(Modifier.size(24.dp))
                    Spacer(Modifier.size(12.dp))
                    Text("Reading it…")
                }
                card != null -> CardView(vm, card, onClose)
                else -> Capture(vm)
            }
            state.error?.let { Text(it, color = MaterialTheme.colorScheme.error) }
            if (state.retry != null && !state.sending) {
                Row {
                    Button(onClick = { vm.retryDictation() }) { Text("Try again") }
                    Spacer(Modifier.size(8.dp))
                    TextButton(onClick = { vm.clearDictation() }) { Text("Discard") }
                }
            }
        }
    }
}

@Composable
private fun ColumnScope.Capture(vm: MainViewModel) {
    val context = LocalContext.current
    val recorder = remember { Recorder(context.applicationContext) }
    val speech = remember { OnDeviceSpeech(context.applicationContext) }
    DisposableEffect(Unit) { onDispose { recorder.stopQuietly(); speech.cancel() } }

    var granted by remember {
        mutableStateOf(ContextCompat.checkSelfPermission(context, Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED)
    }
    val ask = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { granted = it }
    var recording by remember { mutableStateOf(false) }
    var seconds by remember { mutableIntStateOf(0) }
    var hint by remember { mutableStateOf<String?>(null) }
    var text by remember { mutableStateOf("") }
    var listening by remember { mutableStateOf(false) }
    val canSpeak = remember { speech.available() }

    LaunchedEffect(recording) {
        seconds = 0
        while (recording) { delay(1_000); seconds++ }
    }

    Text("Tell me about money", style = MaterialTheme.typography.titleMedium)
    Text(
        "\"auto ke 120 cash\" · \"gave Mom 5000 for the house\" · \"remind me if Zepto hasn't refunded 450 by 10th\" · " +
            "\"how much on food this month?\"",
        style = MaterialTheme.typography.bodySmall,
    )
    Box(Modifier.fillMaxWidth().padding(vertical = 8.dp), contentAlignment = Alignment.Center) {
        Box(
            Modifier.size(120.dp).clip(CircleShape)
                .background(if (recording) MaterialTheme.colorScheme.error else MaterialTheme.colorScheme.primary)
                .pointerInput(granted) {
                    detectTapGestures(onPress = {
                        if (!granted) { ask.launch(Manifest.permission.RECORD_AUDIO); return@detectTapGestures }
                        speech.cancel(); listening = false
                        if (!recorder.start()) { hint = "The microphone is busy"; return@detectTapGestures }
                        hint = null
                        recording = true
                        tryAwaitRelease()
                        recording = false
                        val f = recorder.stop()
                        if (f != null) vm.dictateAudio(f, text.takeIf { it.isNotBlank() }) else hint = "Hold the button while you speak"
                    })
                },
            contentAlignment = Alignment.Center,
        ) {
            Text(
                if (recording) "0:%02d".format(seconds) else "Hold\nto talk",
                color = if (recording) MaterialTheme.colorScheme.onError else MaterialTheme.colorScheme.onPrimary,
                style = MaterialTheme.typography.titleMedium,
            )
        }
    }
    Text(
        when {
            !granted -> "Tap the button to allow the microphone."
            recording -> "Recording. Let go to send (60 seconds at most)."
            else -> hint ?: "Hold while you speak, then let go."
        },
        style = MaterialTheme.typography.bodySmall,
        modifier = Modifier.align(Alignment.CenterHorizontally),
    )
    OutlinedTextField(text, { text = it }, label = { Text(if (listening) "Listening…" else "Or type it") }, modifier = Modifier.fillMaxWidth())
    Row(verticalAlignment = Alignment.CenterVertically) {
        Button(onClick = { vm.dictateText(text) }, enabled = text.isNotBlank()) { Text("Send") }
        Spacer(Modifier.size(8.dp))
        if (canSpeak) {
            OutlinedButton(onClick = {
                if (!granted) { ask.launch(Manifest.permission.RECORD_AUDIO); return@OutlinedButton }
                if (listening) { speech.stop(); return@OutlinedButton }
                listening = true
                speech.listen(onPartial = { text = it }) { said -> listening = false; said?.let { text = it } }
            }) { Text(if (listening) "Stop" else "Speak (on this phone)") }
        }
    }
}

@Composable
private fun CardView(vm: MainViewModel, card: DictationCard, onClose: () -> Unit) {
    val p = card.parsed
    fun str(k: String) = (p?.get(k) as? JsonPrimitive)?.contentOrNull?.takeIf { it.isNotBlank() }
    val res = card.result as? JsonObject
    // An expense says "message"; a question's reply is in "answer".
    val resultMsg = (res?.get("message") as? JsonPrimitive)?.contentOrNull ?: (res?.get("answer") as? JsonPrimitive)?.contentOrNull
    val reason = ((card.result as? JsonObject)?.get("reason") as? JsonPrimitive)?.contentOrNull

    if (card.transcript.isNotBlank()) Text("“${card.transcript}”", style = MaterialTheme.typography.titleMedium)
    when (card.status) {
        DictationCard.DONE -> Text(resultMsg ?: doneLabel(card.outcome), style = MaterialTheme.typography.bodyLarge)
        DictationCard.NEEDS_CONFIRM -> {
            Text("Check this before it's saved", style = MaterialTheme.typography.bodyLarge)
            p?.get("unsure")?.let { u ->
                val why = runCatching { (u as kotlinx.serialization.json.JsonArray).joinToString(", ") { it.jsonPrimitive.content } }.getOrNull()
                    ?: (u as? JsonPrimitive)?.contentOrNull
                why?.let { Text("Not sure about: $it", style = MaterialTheme.typography.bodySmall) }
            }
        }
        DictationCard.NOT_UNDERSTOOD -> Text("I couldn't read that. Try other words.", style = MaterialTheme.typography.bodyLarge)
        "rejected" -> Text("Dropped. Nothing was saved.")
        else -> Text(reason?.replaceFirstChar { it.uppercase() } ?: "That didn't work.", style = MaterialTheme.typography.bodyLarge)
    }
    val facts = listOfNotNull(
        str("intent")?.takeIf { it != "unknown" },
        (p?.get("amount_paise") as? JsonPrimitive)?.longOrNull?.let { Money.display(it) },
        str("what") ?: str("counterparty") ?: str("text"),
        str("person"),
        str("paid_with")?.let { "paid with $it" },
        str("category")?.let { Nudger.shortCategory(it) },
        str("due_on")?.let { "by $it" },
    )
    if (facts.isNotEmpty() && card.status != DictationCard.NOT_UNDERSTOOD) Text(facts.joinToString(" · "), style = MaterialTheme.typography.bodySmall)

    when (card.status) {
        DictationCard.NEEDS_CONFIRM -> ConfirmForm(vm, card)
        DictationCard.NOT_UNDERSTOOD -> {
            var text by remember(card.id) { mutableStateOf(card.transcript) }
            OutlinedTextField(text, { text = it }, label = { Text("What you meant") }, modifier = Modifier.fillMaxWidth())
            Row {
                Button(onClick = { vm.retype(card, text) }, enabled = text.isNotBlank()) { Text("Send") }
                Spacer(Modifier.size(8.dp))
                TextButton(onClick = { vm.rejectDictation(card) }) { Text("Drop it") }
            }
        }
        else -> Row {
            Button(onClick = { vm.clearDictation() }) { Text("Say another") }
            Spacer(Modifier.size(8.dp))
            TextButton(onClick = { vm.clearDictation(); onClose() }) { Text("Done") }
        }
    }
}

@Composable
private fun ConfirmForm(vm: MainViewModel, card: DictationCard) {
    val p = card.parsed ?: JsonObject(emptyMap())
    val intent = (p["intent"] as? JsonPrimitive)?.contentOrNull.orEmpty()
    val spend = intent == "expense" || intent == "split"
    var amount by remember(card.id) { mutableStateOf((p["amount_paise"] as? JsonPrimitive)?.longOrNull?.let { Money.format(it) } ?: "") }
    var what by remember(card.id) { mutableStateOf((p["what"] as? JsonPrimitive)?.contentOrNull.orEmpty()) }
    var category by remember(card.id) { mutableStateOf((p["category"] as? JsonPrimitive)?.contentOrNull.orEmpty()) }
    var picking by remember { mutableStateOf(false) }
    val options = remember { vm.settings.categories?.expense.orEmpty() }
    val amountPaise = Money.parseRupees(amount)

    OutlinedTextField(amount, { amount = it }, label = { Text("Amount (₹)") }, singleLine = true, isError = amount.isNotBlank() && amountPaise == null, modifier = Modifier.fillMaxWidth())
    if (spend) {
        OutlinedTextField(what, { what = it }, label = { Text("What for") }, singleLine = true, modifier = Modifier.fillMaxWidth())
        OutlinedTextField(
            category, { category = it; picking = true }, label = { Text("Category") }, singleLine = true,
            modifier = Modifier.fillMaxWidth(),
        )
        if (picking && options.isNotEmpty()) {
            val filtered = options.filter { category.isBlank() || it.contains(category.trim(), ignoreCase = true) }.take(30)
            LazyColumn(Modifier.heightIn(max = 180.dp)) {
                items(filtered) { c -> Text(Nudger.shortCategory(c), Modifier.fillMaxWidth().clickable { category = c; picking = false }.padding(vertical = 8.dp)) }
            }
        }
    }
    Row {
        Button(
            onClick = {
                val edits = JsonObject(
                    p + buildMap<String, kotlinx.serialization.json.JsonElement> {
                        amountPaise?.let { put("amount_paise", JsonPrimitive(it)) }
                        if (spend) {
                            put("what", JsonPrimitive(what.trim()))
                            if (category.isNotBlank()) put("category", JsonPrimitive(category.trim()))
                        }
                    },
                )
                vm.confirmDictation(card, edits)
            },
            enabled = amount.isBlank() || amountPaise != null,
        ) { Text("Save") }
        Spacer(Modifier.size(8.dp))
        TextButton(onClick = { vm.rejectDictation(card) }) { Text("Drop it") }
    }
}

private fun doneLabel(outcome: String?): String = when (outcome) {
    "proposal" -> "Added. It's in To answer if it needs a category."
    "linked_capture" -> "Added to the payment the bank already told us about."
    "float" -> "Cash handover recorded."
    "obligation" -> "I'll watch for that refund."
    "reminder" -> "Reminder set."
    "context_proposed" -> "Budget proposed. Confirm it on the Plans tab."
    "answer" -> "Done."
    else -> "Saved."
}
