package money.agent.core

import java.time.OffsetDateTime
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull

class DedupeTest {
    private val t0 = OffsetDateTime.parse("2026-12-02T13:05:00+05:30")
    private fun p(amount: Long, ref: String? = null, last4: String? = null, dir: Direction = Direction.DEBIT) =
        ParsedTxn(amount, dir, accountLast4 = last4, reference = ref, template = "t")

    private fun seen(id: String, src: Source, parsed: ParsedTxn, minutes: Long = 0) =
        Dedupe.Seen(id, src, parsed, t0.plusMinutes(minutes))

    @Test fun sameReferenceAcrossSources() {
        val recent = listOf(seen("a", Source.SMS, p(45000, "403011111111", "2210")))
        assertEquals("a", Dedupe.findDuplicate(p(45000, "403011111111"), Source.NOTIFICATION, t0.plusMinutes(1), recent)?.clientId)
    }

    @Test fun differentReferenceIsNotDuplicate() {
        val recent = listOf(seen("a", Source.SMS, p(45000, "403011111111")))
        assertNull(Dedupe.findDuplicate(p(45000, "403011119999"), Source.SMS, t0.plusMinutes(1), recent))
    }

    @Test fun notificationWithoutReferenceMatchesSms() {
        val recent = listOf(seen("a", Source.SMS, p(45000, "403011111111", "2210")))
        assertEquals("a", Dedupe.findDuplicate(p(45000), Source.NOTIFICATION, t0.plusMinutes(2), recent)?.clientId)
    }

    @Test fun twoSmsSameAmountWithoutReferenceAreTwoPayments() {
        val recent = listOf(seen("a", Source.SMS, p(15000, last4 = "4417")))
        assertNull(Dedupe.findDuplicate(p(15000, last4 = "4417"), Source.SMS, t0.plusMinutes(3), recent))
    }

    @Test fun outsideWindow() {
        val recent = listOf(seen("a", Source.SMS, p(45000, "403011111111")))
        assertNull(Dedupe.findDuplicate(p(45000, "403011111111"), Source.NOTIFICATION, t0.plusMinutes(11), recent))
    }

    @Test fun contradictingAccountsOrDirection() {
        val recent = listOf(seen("a", Source.SMS, p(45000, last4 = "2210")))
        assertNull(Dedupe.findDuplicate(p(45000, last4 = "9999"), Source.NOTIFICATION, t0, recent))
        assertNull(Dedupe.findDuplicate(p(45000, dir = Direction.CREDIT), Source.NOTIFICATION, t0, recent))
    }
}
