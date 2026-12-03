package money.agent.core

import money.agent.core.templates.SenderIds
import money.agent.core.templates.ServedTemplateSet
import money.agent.core.templates.TemplateRegistry
import java.time.OffsetDateTime
import java.time.format.DateTimeFormatter

/** What the phone keeps for one captured alert. [rawText] never leaves the device. */
data class Captured(val event: CaptureEvent, val rawText: String, val receivedAt: OffsetDateTime)

/**
 * Decides which alerts are captured and turns them into events. Every alert that looks financial is
 * kept, parsed or not ("never drop an event"); everything else (personal SMS, chat apps, OTPs) is
 * ignored and never stored.
 */
class CapturePolicy(private val registry: TemplateRegistry = TemplateRegistry.DEFAULT) {
    /** The backend's learned templates (GET /templates), tried when no bundled template matches. */
    @Volatile var served: ServedTemplateSet = ServedTemplateSet.EMPTY

    private val money = Regex("""(?:rs\.?|inr|₹)\s*\d""", RegexOption.IGNORE_CASE)
    private val txnWord = Regex(
        """\b(debited|credited|spent|paid|sent|received|withdrawn|deposited|txn|transaction|purchase|refund(?:ed)?|transferred|charged|auto-?debit|mandate)\b""",
        RegexOption.IGNORE_CASE,
    )
    private val otpOnly = Regex("""\b(otp|one[- ]time password|verification code)\b""", RegexOption.IGNORE_CASE)

    fun shouldCapture(source: Source, sender: String, text: String): Boolean {
        if (text.isBlank()) return false
        if (otpOnly.containsMatchIn(text)) return false // an OTP is not a transaction, and must not be stored
        return when (source) {
            // Only apps we have templates for (a chat app's notification may mention money and is
            // private), and only what reads like a transaction: payment apps also push offers.
            Source.NOTIFICATION -> registry.knowsSender(source, sender) && looksLikeTxn(text)
            Source.SMS -> when {
                SenderIds.isPersonal(sender) -> false
                registry.knowsSender(source, sender) -> true
                // An unknown business header (a bank we have no template for yet) that reads like a
                // transaction: captured unparsed so the backend's fallback can read it.
                else -> looksLikeTxn(text)
            }
        }
    }

    private fun looksLikeTxn(text: String) = money.containsMatchIn(text) && txnWord.containsMatchIn(text)

    fun capture(
        source: Source,
        sender: String,
        text: String,
        receivedAt: OffsetDateTime,
        clientId: String,
        contextId: Long? = null,
    ): Captured? {
        if (!shouldCapture(source, sender, text)) return null
        val redacted = Redactor.redact(text)
        val parsed = registry.parse(source, sender, text, receivedAt) ?: served.parse(sender, redacted)
        val event = CaptureEvent(
            clientId = clientId,
            source = source,
            sender = sender.trim(),
            textRedacted = redacted,
            receivedAt = receivedAt.format(DateTimeFormatter.ISO_OFFSET_DATE_TIME),
            placeId = null,
            parsed = parsed,
            contextId = contextId,
        )
        return Captured(event, text, receivedAt)
    }

    companion object {
        /** Stable per device: the source, when it arrived, and a hash of who sent what. */
        fun clientId(source: Source, sender: String, text: String, receivedAtMillis: Long): String {
            val h = (sender + "\u0000" + text).hashCode().toUInt().toString(16)
            val prefix = if (source == Source.SMS) "sms" else "ntf"
            return "$prefix-$receivedAtMillis-$h"
        }
    }
}
