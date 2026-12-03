package money.agent.app.capture

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.provider.Telephony
import dagger.hilt.android.AndroidEntryPoint
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
import money.agent.app.di.AppScope
import money.agent.core.Source
import javax.inject.Inject

/** Live bank SMS. Multi-part messages are joined per sender before parsing. */
@AndroidEntryPoint
class SmsReceiver : BroadcastReceiver() {
    @Inject lateinit var processor: CaptureProcessor
    @Inject @AppScope lateinit var scope: CoroutineScope

    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != Telephony.Sms.Intents.SMS_RECEIVED_ACTION) return
        val parts = Telephony.Sms.Intents.getMessagesFromIntent(intent) ?: return
        val messages = parts.filterNotNull()
            .groupBy { it.originatingAddress.orEmpty() }
            .map { (sender, ps) -> Triple(sender, ps.joinToString("") { it.messageBody.orEmpty() }, ps.minOf { it.timestampMillis }) }
            .filter { it.first.isNotEmpty() }
        if (messages.isEmpty()) return
        val pending = goAsync()
        scope.launch {
            try {
                // A receiver has about 10 seconds; the row is stored long before that. If the
                // network is slow the nudge falls back to the local one inside process().
                withTimeoutOrNull(9_000) {
                    for ((sender, body, at) in messages) processor.process(Source.SMS, sender, body, at)
                }
            } finally {
                pending.finish()
            }
        }
    }
}
