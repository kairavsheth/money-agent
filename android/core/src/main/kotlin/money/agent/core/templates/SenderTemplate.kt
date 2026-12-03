package money.agent.core.templates

import money.agent.core.AccountKind
import money.agent.core.Direction
import money.agent.core.Money
import money.agent.core.ParsedTxn
import money.agent.core.Source
import java.time.LocalDate
import java.time.LocalTime
import java.time.OffsetDateTime
import java.time.format.DateTimeFormatter
import java.time.format.DateTimeFormatterBuilder
import java.time.format.DateTimeParseException
import java.util.Locale

/**
 * One alert shape from one sender. [pattern] is matched (find, not full match) against the
 * unredacted text and must name the group `amount`. Optional groups:
 *
 * - `last4`: account or card number; only its last 4 digits are kept
 * - `ref`: UTR, RRN or approval code
 * - `party`: counterparty name
 * - `vpa`: UPI id
 * - `date`, `time`: when it happened, in any of [DATE_FORMATS] and [TIME_FORMATS]
 *
 * Templates are written from scratch for this project; fixtures live in
 * core/src/test/resources/fixtures and every template has at least three.
 */
class SenderTemplate(
    val id: String,
    val source: Source,
    /** Normalised SMS headers (see [SenderIds.normalise]) or notification package names. */
    val senders: Set<String>,
    val direction: Direction,
    val accountKind: AccountKind,
    pattern: String,
) {
    val regex = Regex(pattern, setOf(RegexOption.IGNORE_CASE))

    init {
        require(pattern.contains("(?<amount>")) { "$id: pattern must name an amount group" }
    }

    fun matchesSender(source: Source, sender: String): Boolean =
        this.source == source && SenderIds.normalise(source, sender) in senders

    fun parse(text: String, receivedAt: OffsetDateTime): ParsedTxn? {
        val m = regex.find(text) ?: return null
        val g = m.groups as MatchNamedGroupCollection
        fun group(name: String): String? = try {
            g[name]?.value?.trim()?.takeIf { it.isNotEmpty() }
        } catch (_: IllegalArgumentException) {
            null // the pattern has no such group
        }
        val amount = group("amount")?.let { Money.parseRupees(it) } ?: return null
        if (amount <= 0) return null
        val last4 = group("last4")?.filter { it.isDigit() }?.takeIf { it.length >= 4 }?.takeLast(4)
        return ParsedTxn(
            amountPaise = amount,
            direction = direction,
            accountLast4 = last4,
            accountKind = accountKind,
            reference = group("ref"),
            counterparty = group("party")?.let(::cleanParty),
            vpa = group("vpa")?.lowercase(),
            occurredAt = occurredAt(group("date"), group("time"), receivedAt),
            template = id,
        )
    }

    companion object {
        private fun fmt(p: String): DateTimeFormatter =
            DateTimeFormatterBuilder().parseCaseInsensitive().appendPattern(p).toFormatter(Locale.ENGLISH)

        val DATE_FORMATS = listOf(
            "dd-MM-yy", "dd-MM-yyyy", "dd/MM/yy", "dd/MM/yyyy", "dd.MM.yy", "dd.MM.yyyy",
            "dd-MMM-yy", "dd-MMM-yyyy", "ddMMMyy", "ddMMMyyyy", "dd MMM yy", "dd MMM yyyy",
            "d MMM yyyy", "MMM dd, yyyy", "yyyy-MM-dd",
        ).map(::fmt)
        val TIME_FORMATS = listOf("HH:mm:ss", "HH:mm", "hh:mm a", "hh:mma", "h:mm a").map(::fmt)

        fun parseDate(s: String): LocalDate? = DATE_FORMATS.firstNotNullOfOrNull {
            try { LocalDate.parse(s, it) } catch (_: DateTimeParseException) { null }
        }

        fun parseTime(s: String): LocalTime? = TIME_FORMATS.firstNotNullOfOrNull {
            try { LocalTime.parse(s.uppercase(Locale.ENGLISH), it) } catch (_: DateTimeParseException) { null }
        }

        /**
         * The moment the alert describes, in the receiving phone's offset. Null means "use
         * received_at": no date was printed, or only today's date was.
         */
        fun occurredAt(date: String?, time: String?, receivedAt: OffsetDateTime): String? {
            val d = date?.let(::parseDate) ?: return null
            val t = time?.let(::parseTime)
            if (t == null && d == receivedAt.toLocalDate()) return null
            val at = OffsetDateTime.of(d, t ?: LocalTime.MIDNIGHT, receivedAt.offset)
            // An alert can't describe the future; a misread date is worse than none.
            if (at.isAfter(receivedAt.plusMinutes(5))) return null
            return at.format(DateTimeFormatter.ISO_OFFSET_DATE_TIME)
        }

        private val spaces = Regex("""\s+""")
        fun cleanParty(s: String): String? =
            s.replace(spaces, " ").trim().trimEnd('.', ',', '-', ';', ':').trim().takeIf { it.isNotEmpty() }
    }
}

object SenderIds {
    /**
     * SMS headers arrive as "VM-HDFCBK", "AX-HDFCBK-S" (TRAI's category suffix) or plain "HDFCBK".
     * All become "HDFCBK". Package names are kept as they are.
     */
    fun normalise(source: Source, sender: String): String {
        if (source == Source.NOTIFICATION) return sender.trim()
        val parts = sender.trim().uppercase(Locale.ENGLISH).split('-').filter { it.isNotEmpty() }
        return when {
            parts.isEmpty() -> ""
            parts.size >= 2 && parts[0].length == 2 -> parts[1]
            else -> parts[0]
        }
    }

    /** A phone number rather than a registered business header: personal SMS, never captured. */
    fun isPersonal(sender: String): Boolean = sender.trim().removePrefix("+").all { it.isDigit() || it == ' ' }
}
