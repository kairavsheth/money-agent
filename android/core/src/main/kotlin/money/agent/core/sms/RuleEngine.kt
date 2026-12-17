package money.agent.core.sms

import com.expenseengine.sms.ExpenseSmsEngine
import com.expenseengine.sms.InMemoryRuleStore
import com.expenseengine.sms.host.Amounts
import com.expenseengine.sms.host.DirectionTable
import com.expenseengine.sms.host.SmsDates
import com.expenseengine.sms.model.ParsedExpenseMessage
import com.expenseengine.sms.model.SmsParseResult
import money.agent.core.AccountKind
import money.agent.core.Direction
import money.agent.core.ParsedTxn
import java.time.OffsetDateTime
import java.time.format.DateTimeFormatter
import java.util.Date
import com.expenseengine.sms.host.Direction as EngineDirection

/**
 * Bank SMS read by the rule engine from kairavsheth/txnTracker (module :smsengine, Kairav's choice
 * on 2026-12-07): thousands of sender rules, tried before this app's own templates. It reads the
 * unredacted text on the phone; only the fields below leave the device.
 */
class RuleEngine(private val engine: ExpenseSmsEngine) {
    sealed interface Reading {
        data class Txn(val parsed: ParsedTxn) : Reading

        /** A balance, statement or rule-deleted message: about money, but not a transaction. */
        data object NotTxn : Reading

        /** An OTP or a blacklisted text: never stored. */
        data object Ignore : Reading

        /** No rule fits (or nothing usable came out): the app's templates and the backend try next. */
        data object Unknown : Reading
    }

    fun knowsSender(sender: String): Boolean = runCatching { engine.isKnownSender(sender) }.getOrDefault(false)

    fun read(sender: String, text: String, receivedAt: OffsetDateTime): Reading {
        val result = try {
            engine.parse(sender, text, Date.from(receivedAt.toInstant()))
        } catch (_: Exception) {
            return Reading.Unknown
        }
        return when (result.status) {
            SmsParseResult.Status.BLACKLISTED_OR_OTP -> Reading.Ignore
            SmsParseResult.Status.PARSED -> convert(result.messages.first(), text, receivedAt)
            else -> Reading.Unknown
        }
    }

    private fun convert(m: ParsedExpenseMessage, text: String, receivedAt: OffsetDateTime): Reading {
        val dir = DirectionTable.of(m, text)
        if (dir.direction == EngineDirection.NOT_TRANSACTION || m.flags["deleted"] == true) return Reading.NotTxn
        val currency = m.fields["currency"]?.trim()?.uppercase()
        if (currency != null && currency !in setOf("", "RS", "RS.", "INR", "₹")) return Reading.Unknown
        val amount = Amounts.toPaise(m.fields["amount"])?.takeIf { it > 0 } ?: return Reading.Unknown
        val pos = m.fields["pos"]?.trim()?.takeIf { it.isNotEmpty() }
        val ref = m.fields["network_reference_id"]?.trim()?.takeIf {
            // A mandate's UMRN repeats every month: only a per-payment reference may dedupe.
            it.isNotEmpty() && (m.fields["network_reference_type"].let { t -> t != null && t != "unknown" } || UTR.matches(it))
        }
        return Reading.Txn(
            ParsedTxn(
                amountPaise = amount,
                direction = if (dir.direction == EngineDirection.CR) Direction.CREDIT else Direction.DEBIT,
                accountLast4 = m.fields["pan"]?.filter { it.isDigit() }?.takeIf { it.length >= 4 }?.takeLast(4),
                accountKind = kind(m.accountType) ?: kind(m.ruleAccountType),
                reference = ref,
                counterparty = pos,
                vpa = pos?.lowercase()?.takeIf { VPA.matches(it) },
                occurredAt = occurredAt(m, receivedAt).format(DateTimeFormatter.ISO_OFFSET_DATE_TIME),
                template = "engine:" + (m.patternUid ?: "?"),
            ),
        )
    }

    /**
     * The stated date when it differs from the day the SMS came, at the stated time when the SMS
     * gives one ("On 2026-04-14:23:47:58"), else the day's start; else the SMS time. A late SMS kept
     * at the day's start missed the bank's e-mail alert for the same spend (2026-12-17).
     */
    private fun occurredAt(m: ParsedExpenseMessage, receivedAt: OffsetDateTime): OffsetDateTime {
        val zone = receivedAt.offset
        val r = runCatching {
            SmsDates.parse(m.fields["date"], m.dateFormats, m.dateFormatUseSmsTime, m.dateUseSmsTime,
                receivedAt.toInstant().toEpochMilli(), zone)
        }.getOrNull() ?: return receivedAt
        if (r.fellBack || r.date == receivedAt.toLocalDate() || r.date.isAfter(receivedAt.toLocalDate())) return receivedAt
        val t = statedTime(m.fields["date"]) ?: return r.date.atStartOfDay().atOffset(zone)
        val at = r.date.atTime(t).atOffset(zone)
        return if (at.isAfter(receivedAt)) r.date.atStartOfDay().atOffset(zone) else at
    }

    private fun kind(t: String?): AccountKind? = when (t?.lowercase()) {
        "bank" -> AccountKind.BANK
        "credit_card", "prepaid" -> AccountKind.CARD
        "debit_card" -> AccountKind.DEBIT_CARD
        "wallet" -> AccountKind.WALLET
        "upi" -> AccountKind.UPI
        else -> null
    }

    companion object {
        private val VPA = Regex("""[a-z0-9._-]+@[a-z][a-z0-9.]*""")
        private val UTR = Regex("""\d{10,}""")
        private val TIME = Regex("""(?:^|[\sT:,])([01]?\d|2[0-3]):([0-5]\d)(?::([0-5]\d))?\s*$""")

        /** The 24-hour time at the end of a stated date ("2026-04-14:23:47:58" → 23:47:58), if any. */
        fun statedTime(raw: String?): java.time.LocalTime? {
            val g = TIME.find(raw?.trim() ?: return null)?.groupValues ?: return null
            return java.time.LocalTime.of(g[1].toInt(), g[2].toInt(), g[3].ifEmpty { "0" }.toInt())
        }

        /** The engine's bundled rules carry min_app_version 591 (the original app's numbering). */
        private const val ENGINE_VERSION = 1_000_000

        /** The engine with its bundled rules, or null when they can't be loaded (then templates only). */
        fun bundled(): RuleEngine? = runCatching {
            val e = ExpenseSmsEngine(InMemoryRuleStore(), ENGINE_VERSION)
            check(e.installBundledRules()) { "bundled rules refused" }
            RuleEngine(e)
        }.getOrNull()
    }
}
