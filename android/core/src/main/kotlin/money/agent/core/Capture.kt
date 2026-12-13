package money.agent.core

import money.agent.core.sms.RuleEngine
import money.agent.core.templates.SenderIds
import money.agent.core.templates.ServedTemplateSet
import money.agent.core.templates.TemplateRegistry
import java.time.OffsetDateTime
import java.time.format.DateTimeFormatter

/** What the phone keeps for one captured alert. [rawText] never leaves the device. */
data class Captured(
    val event: CaptureEvent,
    val rawText: String,
    val receivedAt: OffsetDateTime,
    /** A card statement, payment due or reward points notice: sent up unparsed, never nudged. */
    val notice: Boolean = false,
)

/**
 * Decides which alerts are captured and turns them into events. Every alert that looks financial is
 * kept, parsed or not ("never drop an event"); everything else (personal SMS, chat apps, OTPs) is
 * ignored and never stored.
 */
class CapturePolicy(
    private val registry: TemplateRegistry = TemplateRegistry.DEFAULT,
    /**
     * txnTracker's SMS rule engine, tried first for SMS; null: the app's templates only. Lazy: its
     * rules take a moment to load, so they load on the first SMS, off the main thread.
     */
    private val engine: Lazy<RuleEngine?> = lazyOf(null),
) {
    private val ruleEngine: RuleEngine? get() = engine.value

    /** The backend's learned templates (GET /templates), tried when no bundled template matches. */
    @Volatile var served: ServedTemplateSet = ServedTemplateSet.EMPTY

    private val money = Regex("""(?:rs\.?|inr|₹)\s*\d""", RegexOption.IGNORE_CASE)
    private val txnWord = Regex(
        """\b(debited|credited|spent|paid|sent|received|withdrawn|deposited|txn|transaction|purchase|refund(?:ed)?|transferred|charged|auto-?debit|mandate)\b""",
        RegexOption.IGNORE_CASE,
    )
    /**
     * A credit card's statement, payment due or reward points notice ("Total Amt Due Rs X, Min Amt Due
     * Rs Y, pay by ...", "1,250 reward points expire on ..."). Not a payment, but the backend reads the
     * card's dues and points from it, so it goes up unparsed instead of being dropped.
     */
    private val cardWord = Regex("""\bcredit\s*card\b|\bcard\s+(?:ending|no\.?|xx)|\bcard\s*(?:xx|\*{2,})\d{4}""", RegexOption.IGNORE_CASE)
    private val dueWord = Regex(
        """\b(?:total\s+(?:amt\.?|amount)?\s*(?:due|dues|outstanding|payable)|min(?:imum|\.)?\s+(?:amt\.?\s+|amount\s+)?due|is\s+due\s+on|due\s+date)\b""",
        RegexOption.IGNORE_CASE,
    )
    private val pointsExpiring = Regex(
        """\b(?:reward\s+)?points?\b[^.\n]{0,80}?\b(?:expir\w*|lapse\w*)\b""",
        RegexOption.IGNORE_CASE,
    )

    private val spendWord = Regex("""\b(?:spent|debited|used\s+for|txn\s+of|transaction\s+of|received)\b""", RegexOption.IGNORE_CASE)

    fun isCardNotice(text: String): Boolean =
        cardWord.containsMatchIn(text) && !spendWord.containsMatchIn(text) &&
            (dueWord.containsMatchIn(text) || pointsExpiring.containsMatchIn(text))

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
                isCardNotice(text) -> true
                registry.knowsSender(source, sender) -> true
                ruleEngine?.knowsSender(sender) == true -> true
                // An unknown business header (a bank we have no template for yet) that reads like a
                // transaction: captured unparsed so the backend's fallback can read it. A biller's
                // or insurer's due notice goes up unparsed too (H1).
                else -> looksLikeTxn(text) || looksLikeNotice(text) || looksLikeClaim(text)
            }
        }
    }

    private fun looksLikeTxn(text: String) = money.containsMatchIn(text) && txnWord.containsMatchIn(text)

    // H1: a bill or deadline notice (electricity bill due, premium due, policy renewal, FD maturity,
    // property tax, PUC, fee last date, upcoming SIP). Sent up unparsed; the backend's package found
    // reads it. Card dues are left to the card-notice rule.
    private val noticeWhat = Regex(
        """\b(bill|premium|renewal|renew|polic(?:y|ies)|matur\w*|fixed deposit|property tax|puc|pollution under control|fees?|sip|maintenance|rent)\b""",
        RegexOption.IGNORE_CASE,
    )
    private val noticeWhen = Regex(
        """\b(due|payable|pay by|pay before|last date|renew\w*|expir\w*|matur\w*|valid (?:till|upto|up to)|lapse|will be (?:debited|presented))\b""",
        RegexOption.IGNORE_CASE,
    )
    private val creditCard = Regex("""\bcredit ?card\b|\bcard (?:ending|no|xx)""", RegexOption.IGNORE_CASE)

    private val claimWord = Regex("""\bclaim\b|pre-?auth|cashless""", RegexOption.IGNORE_CASE)
    private val claimHealth = Regex("""health|medi ?claim|hospital|patient|\btpa\b|insur""", RegexOption.IGNORE_CASE)
    private val claimPromo = Regex("""claim (?:your|now|free|the offer|reward|cashback|voucher|coupon|bonus)""", RegexOption.IGNORE_CASE)

    /** A health-insurance claim update from an insurer or TPA (L1): registered, query, approved, settled, rejected. */
    fun looksLikeClaim(text: String): Boolean =
        claimWord.containsMatchIn(text) && claimHealth.containsMatchIn(text) && !claimPromo.containsMatchIn(text)

    /** A bill or deadline notice worth sending up even though it is no transaction. */
    fun looksLikeNotice(text: String): Boolean =
        noticeWhat.containsMatchIn(text) && noticeWhen.containsMatchIn(text) && !creditCard.containsMatchIn(text) &&
            (money.containsMatchIn(text) || Regex("""\d{1,2}[-/. ]\w{2,9}[-/. ]\d{2,4}""").containsMatchIn(text))

    fun capture(
        source: Source,
        sender: String,
        text: String,
        receivedAt: OffsetDateTime,
        clientId: String,
        contextId: Long? = null,
    ): Captured? {
        if (!shouldCapture(source, sender, text)) return null
        // A payment the rule engine reads stays a payment, whatever else it mentions.
        if (source == Source.SMS && isCardNotice(text) &&
            ruleEngine?.read(sender, text, receivedAt) !is RuleEngine.Reading.Txn
        ) {
            val event = CaptureEvent(
                clientId = clientId,
                source = source,
                sender = sender.trim(),
                textRedacted = Redactor.redact(text),
                receivedAt = receivedAt.format(DateTimeFormatter.ISO_OFFSET_DATE_TIME),
                placeId = null,
                parsed = null,
                contextId = null,
            )
            return Captured(event, text, receivedAt, notice = true)
        }
        val reading = if (source == Source.SMS) ruleEngine?.read(sender, text, receivedAt) else null
        when (reading) {
            // An OTP, or a balance or statement message: nothing to record.
            // Not a transaction: still sent up when it is a bill or deadline notice (H1). OTPs never
            // get here (shouldCapture).
            RuleEngine.Reading.Ignore, RuleEngine.Reading.NotTxn -> if (!looksLikeNotice(text)) return null
            else -> Unit
        }
        val redacted = Redactor.redact(text)
        val parsed = (reading as? RuleEngine.Reading.Txn)?.parsed
            ?: registry.parse(source, sender, text, receivedAt)
            ?: served.parse(sender, redacted)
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

    /**
     * Reads an SMS captured unparsed again (the rules have grown since): the parse, or null when it is
     * still unknown or is not a transaction.
     */
    fun reread(sender: String, text: String, receivedAt: OffsetDateTime): ParsedTxn? =
        when (val r = ruleEngine?.read(sender, text, receivedAt)) {
            is RuleEngine.Reading.Txn -> r.parsed
            RuleEngine.Reading.Ignore, RuleEngine.Reading.NotTxn -> null
            else -> registry.parse(Source.SMS, sender, text, receivedAt) ?: served.parse(sender, Redactor.redact(text))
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
