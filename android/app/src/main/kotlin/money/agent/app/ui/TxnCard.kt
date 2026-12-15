package money.agent.app.ui

import android.Manifest
import android.content.pm.PackageManager
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.Checkbox
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilterChip
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.core.content.ContextCompat
import money.agent.app.dictation.OnDeviceSpeech
import money.agent.core.api.Answer
import money.agent.core.api.CardTxn

/**
 * A payment as a question with one-tap answers, the way a chat asks: the category is already
 * filled in when the server is sure, so the options answer the one thing left ("Who was it for?").
 * Tapping an option files it. When no option fits, the member answers in their own words, typed or
 * spoken, in the reply box.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
fun TxnCardView(
    tag: String,
    at: String?,
    txn: CardTxn,
    busy: Boolean,
    question: String?,
    allCategories: List<String>,
    onFile: (Answer, String) -> Unit,
    onReply: (String) -> Unit,
    onReject: (() -> Unit)?,
    onOpenTxn: (() -> Unit)?,
    /** Words on top of what was tapped, answered with the next question (cards the server describes). */
    onReplyFills: ((String, Map<String, String>?, (money.agent.core.api.CardReply) -> Unit) -> Unit)? = null,
    /** The card's ⋮ menu (Why?, Not useful, snooze), when it is a Home card. */
    menu: (@Composable () -> Unit)? = null,
) {
    val ask = txn.ask
    if (ask != null && onReplyFills != null) {
        AskCardView(tag, at, txn, ask, busy, allCategories, onFile, onReplyFills, onReject, onOpenTxn, menu)
        return
    }
    var category by remember(txn) { mutableStateOf(txn.category) }
    var categoryLabel by remember(txn) { mutableStateOf(txn.categoryLabel) }
    var picking by remember(txn) { mutableStateOf(txn.category == null) }
    var plan by remember(txn) { mutableStateOf(txn.contextId) }
    // "Split with who?": asked once the member says it was split.
    var splitting by remember(txn) { mutableStateOf(false) }
    var group by remember(txn) { mutableStateOf(txn.splitGroupId) }
    var people by remember(txn) { mutableStateOf(txn.splitWith.toSet()) }

    fun planLabel() = txn.contexts.firstOrNull { it.key == plan?.toString() }?.label
    fun file(forKey: String?, forLabel: String?) {
        val done = listOfNotNull("Filed as " + (categoryLabel ?: "it"), forLabel, planLabel()).joinToString(" · ")
        onFile(txn.answer(category, forKey, plan), done)
    }
    fun fileSplit() {
        val groupName = txn.splitOptions.firstOrNull { it.key == "group:$group" }?.label?.substringBefore(" (")
        val with = listOfNotNull(groupName?.let { "in $it" }, people.takeIf { it.isNotEmpty() }?.joinToString(", ")).joinToString(", ")
        val done = listOfNotNull("Filed as " + (categoryLabel ?: "it"), "split" + if (with.isNotEmpty()) " $with" else "", planLabel()).joinToString(" · ")
        onFile(txn.answer(category, "shared", plan, splitWith = people.toList(), splitGroupId = group ?: if (txn.splitGroupId != null) 0L else null), done)
    }

    Card(shape = RoundedCornerShape(20.dp), colors = CardDefaults.cardColors(containerColor = Color.White), modifier = Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Text(tag.uppercase(), style = MaterialTheme.typography.labelSmall, color = HomeColors.Accent, fontWeight = FontWeight.SemiBold, modifier = Modifier.weight(1f))
                ago(at ?: txn.at)?.let { Text(it, style = MaterialTheme.typography.labelSmall, color = HomeColors.Muted) }
                menu?.invoke()
            }
            TxnHeader(txn, onOpenTxn)

            // What it is: filled in, tap to change.
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Surface(
                    shape = RoundedCornerShape(12.dp),
                    color = HomeColors.AccentSoft,
                    modifier = Modifier.clickable(enabled = !busy) { picking = !picking },
                ) {
                    val text = when {
                        categoryLabel == null -> "Pick what it was"
                        txn.guessed && category == txn.category -> "Looks like $categoryLabel"
                        else -> categoryLabel!!
                    }
                    Text("$text  ▾", Modifier.padding(horizontal = 10.dp, vertical = 6.dp), style = MaterialTheme.typography.labelLarge, color = HomeColors.Ink)
                }
                txn.contexts.forEach { c ->
                    val id = c.key.toLongOrNull()
                    FilterChip(selected = plan == id, onClick = { plan = if (plan == id) null else id }, label = { Text(c.label) })
                }
            }

            val ask = question ?: when {
                picking && txn.isSpend -> "What was it?"
                picking -> "What was this money?"
                splitting -> "Split with who?"
                else -> txn.question
            }
            Text(ask, style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.SemiBold)

            FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                when {
                    picking -> {
                        val shown = txn.categoryOptions.ifEmpty { allCategories.take(8).map { money.agent.core.api.CardOption(it, shortCategory(it)) } }
                        shown.forEach { o ->
                            OptionButton(o.label, primary = o.key == category, enabled = !busy) {
                                category = o.key; categoryLabel = o.label; picking = false
                                // A spend still needs who it was for; money in is filed now.
                                if (!txn.isSpend) file(null, null)
                            }
                        }
                    }
                    splitting -> {
                        txn.splitOptions.forEach { o ->
                            val g = o.key.removePrefix("group:").toLongOrNull()?.takeIf { o.key.startsWith("group:") }
                            val name = o.key.removePrefix("person:").takeIf { o.key.startsWith("person:") }
                            val on = (g != null && g == group) || (name != null && name in people)
                            FilterChip(selected = on, enabled = !busy, onClick = {
                                when {
                                    g != null -> group = if (on) null else g
                                    name != null -> people = if (on) people - name else people + name
                                }
                            }, label = { Text(if (g != null) "Group: ${o.label}" else o.label) })
                        }
                        if (txn.splitOptions.isEmpty()) {
                            Text("Say who in the box below, or link Splitwise on the People page to pick a group.", style = MaterialTheme.typography.bodySmall, color = HomeColors.Muted)
                        }
                    }
                    txn.isSpend -> txn.forOptions.forEach { o ->
                        OptionButton(o.label, primary = o.key == (txn.`for` ?: "me"), enabled = !busy && category != null) {
                            if (o.key == "shared") splitting = true else file(o.key, o.label.takeIf { o.key != "me" })
                        }
                    }
                    else -> OptionButton("Looks right", primary = true, enabled = !busy && category != null) { file(null, null) }
                }
                if (busy) CircularProgressIndicator(Modifier.size(20.dp), strokeWidth = 2.dp)
            }
            if (picking) CategorySearch(allCategories, txn.isSpend) { name ->
                category = name; categoryLabel = shortCategory(name); picking = false
                if (!txn.isSpend) file(null, null)
            }

            if (splitting) {
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    OptionButton(if (group != null || people.isNotEmpty()) "Split" else "Split, I'll say who later", primary = true, enabled = !busy && category != null) { fileSplit() }
                    TextButton(onClick = { splitting = false }, enabled = !busy) { Text("Back") }
                }
            } else if (txn.`for` == "shared" && (txn.splitGroup != null || txn.splitWith.isNotEmpty())) {
                Text(
                    "Split" + (txn.splitGroup?.let { " in $it" } ?: "") + (txn.splitWith.takeIf { it.isNotEmpty() }?.let { " with " + it.joinToString(", ") } ?: ""),
                    style = MaterialTheme.typography.bodySmall,
                    color = HomeColors.Muted,
                    modifier = Modifier.clickable(enabled = !busy) { splitting = true },
                )
            }
            ReplyBox(
                hint = when {
                    splitting -> "Or say who: “Rohan and Priya”"
                    txn.isSpend -> "Or say it: “groceries, split with Rohan”"
                    else -> "Or say what it was"
                },
                enabled = !busy,
                onSend = { said -> onReply(if (splitting && !said.contains("split", ignoreCase = true)) "split with $said" else said) },
            )
            // Where it came from is the small icons by the account line (TxnMeta), not a button.
            if (onReject != null) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    TextButton(onClick = onReject, enabled = !busy) { Text("Not a payment", color = HomeColors.Muted) }
                }
            }
        }
    }
}

/** Amount, payee, and which account it moved in. */
@Composable
fun TxnHeader(txn: CardTxn, onOpen: (() -> Unit)?) {
    Row(verticalAlignment = Alignment.CenterVertically) {
        Column(Modifier.weight(1f)) {
            Text(txn.merchant, style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.SemiBold, maxLines = 1, overflow = TextOverflow.Ellipsis)
            TxnMeta(txn, onOpen)
        }
        val income = !txn.isSpend && !txn.transfer
        Text(
            (if (income) "+" else "") + rupees(txn.amountPaise),
            style = MaterialTheme.typography.headlineSmall,
            fontWeight = FontWeight.Bold,
            color = if (income) Color(0xFF1B6B3A) else HomeColors.Ink,
        )
    }
}

/**
 * "HDFC card ··4250 · SMS from JX-HDFCBK-S", then the small source icons and place: where the money
 * moved and how we know. Tapping opens where it came from.
 */
@Composable
fun TxnMeta(txn: CardTxn, onOpen: (() -> Unit)?) {
    val line = listOf(txn.account, txn.via).filter { it.isNotBlank() }.joinToString(" · ")
    Row(
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(6.dp),
        modifier = if (onOpen != null) Modifier.clickable(onClick = onOpen) else Modifier,
    ) {
        Text(
            line,
            style = MaterialTheme.typography.labelMedium,
            color = HomeColors.Muted,
            maxLines = 1,
            overflow = TextOverflow.Ellipsis,
            modifier = Modifier.weight(1f, fill = false),
        )
        SourceIcons(txn.sources, txn.place)
    }
}

@Composable
private fun OptionButton(label: String, primary: Boolean, enabled: Boolean, onClick: () -> Unit) {
    if (primary) {
        Button(onClick = onClick, enabled = enabled, colors = ButtonDefaults.buttonColors(containerColor = HomeColors.Ink)) { Text(label) }
    } else {
        OutlinedButton(onClick = onClick, enabled = enabled, border = BorderStroke(1.dp, HomeColors.Line)) { Text(label, color = HomeColors.Ink) }
    }
}

/** Every category, for when the offered ones don't fit. */
@Composable
private fun CategorySearch(all: List<String>, spend: Boolean, onPick: (String) -> Unit) {
    var q by remember { mutableStateOf("") }
    OutlinedTextField(
        value = q,
        onValueChange = { q = it },
        singleLine = true,
        placeholder = { Text("Search all categories") },
        modifier = Modifier.fillMaxWidth(),
    )
    if (q.isNotBlank()) {
        val root = if (spend) "Expenses:" else "Income:"
        val hits = all.filter { it.contains(q.trim(), ignoreCase = true) || shortCategory(it).contains(q.trim(), ignoreCase = true) }.take(6)
        Column(Modifier.heightIn(max = 240.dp)) {
            hits.forEach { c ->
                Text(shortCategory(c), Modifier.fillMaxWidth().clickable { onPick(c) }.padding(vertical = 10.dp), style = MaterialTheme.typography.bodyLarge)
            }
            val typed = money.agent.app.nudge.ChangeActivity.normalise(q, if (spend) money.agent.core.Direction.DEBIT else money.agent.core.Direction.CREDIT)
            if (typed != null && typed.startsWith(root) && typed !in all) {
                Text("New for the family: ${shortCategory(typed)}", Modifier.fillMaxWidth().clickable { onPick(typed) }.padding(vertical = 10.dp), color = HomeColors.Accent)
            }
        }
    }
}

/**
 * Answer in your own words: type, or tap the mic and speak (the phone's on-device recogniser; with
 * none, the keyboard's own mic works in the same box). A spoken answer is sent as soon as it ends.
 */
@Composable
fun ReplyBox(
    hint: String,
    enabled: Boolean,
    onSend: (String) -> Unit,
    /** A password: hidden as typed, no voice input. */
    secret: Boolean = false,
    /** Shows an unticked box under the reply; with it, [onSendRemember] gets whether it was ticked. */
    rememberLabel: String? = null,
    onSendRemember: ((String, Boolean) -> Unit)? = null,
) {
    val context = LocalContext.current
    var text by remember { mutableStateOf("") }
    var keep by remember { mutableStateOf(false) }
    fun deliver(s: String) {
        if (rememberLabel != null && onSendRemember != null) onSendRemember(s, keep) else onSend(s)
    }
    var listening by remember { mutableStateOf(false) }
    val speech = remember { OnDeviceSpeech(context.applicationContext) }
    DisposableEffect(Unit) { onDispose { speech.cancel() } }
    var granted by remember {
        mutableStateOf(ContextCompat.checkSelfPermission(context, Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED)
    }
    val canSpeak = remember { speech.available() } && !secret
    fun listen() {
        listening = true
        speech.listen(onPartial = { text = it }) { said ->
            listening = false
            val s = said?.trim().orEmpty()
            if (s.isNotEmpty()) { text = ""; deliver(s) }
        }
    }
    val ask = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { ok -> granted = ok; if (ok) listen() }
    fun send() {
        val s = text.trim()
        if (s.isNotEmpty()) { text = ""; deliver(s) }
    }
    OutlinedTextField(
        value = text,
        onValueChange = { text = it },
        enabled = enabled,
        placeholder = { Text(if (listening) "Listening…" else hint, maxLines = 1, overflow = TextOverflow.Ellipsis) },
        singleLine = true,
        shape = RoundedCornerShape(24.dp),
        trailingIcon = {
            Row {
                if (canSpeak && text.isBlank()) {
                    IconButton(onClick = {
                        when {
                            listening -> { speech.stop() }
                            !granted -> ask.launch(Manifest.permission.RECORD_AUDIO)
                            else -> listen()
                        }
                    }, enabled = enabled) {
                        Icon(HomeIcons.Mic, contentDescription = if (listening) "Stop" else "Speak", tint = if (listening) HomeColors.Accent else HomeColors.Muted)
                    }
                }
                if (text.isNotBlank()) {
                    IconButton(onClick = { send() }, enabled = enabled) {
                        Icon(Icons.AutoMirrored.Filled.Send, contentDescription = "Send", tint = HomeColors.Accent)
                    }
                }
            }
        },
        keyboardOptions = if (secret) KeyboardOptions(imeAction = ImeAction.Send, keyboardType = KeyboardType.Password, autoCorrectEnabled = false)
        else KeyboardOptions(imeAction = ImeAction.Send),
        visualTransformation = if (secret) PasswordVisualTransformation() else VisualTransformation.None,
        keyboardActions = KeyboardActions(onSend = { send() }),
        modifier = Modifier.fillMaxWidth(),
    )
    if (rememberLabel != null) {
        Row(verticalAlignment = Alignment.CenterVertically, modifier = Modifier.clickable(enabled = enabled) { keep = !keep }) {
            Checkbox(keep, { keep = it }, enabled = enabled)
            Text(rememberLabel, style = MaterialTheme.typography.bodySmall)
        }
    }
}

/** "Expenses:Food:Dining" → "Food · Dining". */
fun shortCategory(name: String): String {
    val parts = name.split(':').let {
        when {
            name.startsWith("Assets:Investing:") -> listOf("Investments") + it.drop(2)
            it.size > 1 && (it[0] == "Expenses" || it[0] == "Income") -> it.drop(1)
            else -> it
        }
    }
    return parts.takeLast(2).joinToString(" · ") { categoryWords(it) }
}

/** One part of a category for people: "PocketMoney" → "Pocket Money", "Mobile-Internet" → "Mobile / Internet". */
fun categoryWords(part: String): String =
    part.replace(Regex("(?<=[a-z])(?=[A-Z])"), " ").replace("-", " / ")

