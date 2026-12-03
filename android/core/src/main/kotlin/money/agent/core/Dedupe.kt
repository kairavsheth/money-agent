package money.agent.core

import java.time.Duration
import java.time.OffsetDateTime

/**
 * Same payment seen twice on this phone, usually once as the bank's SMS and once as the UPI or bank
 * app's notification. The later one is still sent (the backend decides for the household) but is
 * never nudged twice.
 */
object Dedupe {
    val WINDOW: Duration = Duration.ofMinutes(10)

    data class Seen(val clientId: String, val source: Source, val parsed: ParsedTxn, val receivedAt: OffsetDateTime)

    /** The earlier capture [parsed] duplicates, or null. */
    fun findDuplicate(parsed: ParsedTxn, source: Source, receivedAt: OffsetDateTime, recent: List<Seen>): Seen? =
        recent.firstOrNull { s ->
            val p = s.parsed
            if (p.amountPaise != parsed.amountPaise || p.direction != parsed.direction) return@firstOrNull false
            if (Duration.between(s.receivedAt, receivedAt).abs() > WINDOW) return@firstOrNull false
            val r1 = p.reference?.let(::normRef)
            val r2 = parsed.reference?.let(::normRef)
            when {
                // Both carry a reference: it decides, whatever the source.
                r1 != null && r2 != null -> r1 == r2 || r1.endsWith(r2) || r2.endsWith(r1)
                // Same source without references: two real payments of the same amount are likely
                // (two coffees), so only the reference can make them one.
                s.source == source -> false
                // SMS vs app notification, one side without a reference: same amount and direction in
                // the window, and the accounts don't contradict each other.
                else -> p.accountLast4 == null || parsed.accountLast4 == null || p.accountLast4 == parsed.accountLast4
            }
        }

    private fun normRef(r: String) = r.filter { it.isLetterOrDigit() }.uppercase().takeIf { it.length >= 6 }
}
