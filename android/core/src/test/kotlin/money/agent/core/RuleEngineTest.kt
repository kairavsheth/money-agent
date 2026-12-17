package money.agent.core

import money.agent.core.sms.RuleEngine
import java.time.OffsetDateTime
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertIs
import kotlin.test.assertNotNull
import kotlin.test.assertNull

/** Synthetic messages shaped like the ones the app captured unparsed before the engine. */
class RuleEngineTest {
    private val engine = assertNotNull(RuleEngine.bundled())
    private val at = OffsetDateTime.parse("2026-12-03T10:15:00+05:30")

    private fun txn(sender: String, text: String): ParsedTxn =
        assertIs<RuleEngine.Reading.Txn>(engine.read(sender, text, at)).parsed

    @Test fun hdfcCardUpi() {
        val p = txn("JX-HDFCBK-S", "Txn Rs.116.82\nOn HDFC Bank Card 4250\nAt *bdpg@hdfcbank\nby UPI 533912345678\nOn 03-12\nNot You?\nCall 18002586161/SMS BLOCK CC 4250 to 7308080808")
        assertEquals(11682, p.amountPaise)
        assertEquals(Direction.DEBIT, p.direction)
        assertEquals("4250", p.accountLast4)
        assertEquals(AccountKind.CARD, p.accountKind)
        assertEquals("533912345678", p.reference)
        assertEquals("bdpg@hdfcbank", p.vpa)
    }

    @Test fun hdfcMandateKeepsNoMandateReference() {
        val p = txn("VM-HDFCBK-S", "PAYMENT ALERT!\nINR 5000.00 deducted from HDFC Bank A/C No 9270 towards NJ INDIA INVEST PVT LTD UMRN: HDFC7021807230035088")
        assertEquals(500000, p.amountPaise)
        assertEquals(Direction.DEBIT, p.direction)
        assertEquals("9270", p.accountLast4)
        assertEquals(AccountKind.BANK, p.accountKind)
        assertEquals("NJ INDIA INVEST PVT LTD", p.counterparty)
        assertNull(p.reference) // the UMRN repeats every month
    }

    @Test fun cardSpendWithStatedTime() {
        val p = txn("VM-HDFCBK", "Spent Rs.89.10 On HDFC Bank Card 9902 At SWIGGY On 2026-12-02:12:58:00 Not You? To Block+Reissue Call 18002586161")
        assertEquals(8910, p.amountPaise)
        assertEquals("SWIGGY", p.counterparty)
        assertEquals("2026-12-02", p.occurredAt!!.take(10))
    }

    @Test fun lateSmsKeepsTheStatedTime() {
        // Came the next morning; the bank's e-mail for it said 23:47 the day before.
        val p = txn("JX-HDFCBK-S", "Spent Rs.5539 On HDFC Bank Card 1102 At CAS*Swiggy On 2026-12-02:23:47:58.Not You? To Block+Reissue Call 18002586161")
        assertEquals("2026-12-02T23:47:58+05:30", p.occurredAt)
    }

    @Test fun statedTimeOnlyFromATimeAtTheEnd() {
        assertEquals(java.time.LocalTime.of(23, 47, 58), RuleEngine.statedTime("2026-04-14:23:47:58"))
        assertEquals(java.time.LocalTime.of(9, 5), RuleEngine.statedTime("14-04-26 09:05"))
        assertNull(RuleEngine.statedTime("03-12"))
        assertNull(RuleEngine.statedTime("2026-04-14"))
    }

    @Test fun otpIsIgnoredAndUnknownSenderIsUnknown() {
        assertEquals(RuleEngine.Reading.Ignore, engine.read("VM-HDFCBK", "OTP is 482913 for txn of INR 1,299.00 at AMAZON on HDFC Bank card ending 4417. Do not share OTP.", at))
        assertEquals(RuleEngine.Reading.Unknown, engine.read("AX-NJGRUP-S", "Dear Client, Your 1 SIP transaction(s) of Rs. 5000 has been processed on 25.11.26. NJ", at))
    }

    @Test fun policyTriesTheEngineFirst() {
        val policy = CapturePolicy(engine = lazyOf(engine))
        val c = assertNotNull(policy.capture(Source.SMS, "JX-HDFCBK-S", "Txn Rs.116.82\nOn HDFC Bank Card 4250\nAt *bdpg@hdfcbank\nby UPI 533912345678\nOn 03-12", at, "sms-1"))
        assertEquals(11682, c.event.parsed?.amountPaise)
        assert(c.event.parsed!!.template.startsWith("engine:"))
        assertNotNull(policy.reread("VM-HDFCBK-S", "PAYMENT ALERT!\nINR 5000.00 deducted from HDFC Bank A/C No 9270 towards NJ INDIA INVEST PVT LTD UMRN: HDFC7021807230035088", at))
    }
}
