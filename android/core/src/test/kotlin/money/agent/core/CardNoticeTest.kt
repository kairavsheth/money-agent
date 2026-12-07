package money.agent.core

import money.agent.core.sms.RuleEngine
import java.time.OffsetDateTime
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue

/** Card statement, due and reward points SMS go up unparsed (synthetic messages). */
class CardNoticeTest {
    private val policy = CapturePolicy(engine = lazyOf(RuleEngine.bundled()))
    private val at = OffsetDateTime.parse("2026-12-20T10:15:00+05:30")

    @Test fun statementGoesUpUnparsed() {
        val text = "Statement for HDFC Bank Credit Card ending 1234 has been generated. Total Amt Due: Rs.12,345.67, Min Amt Due: Rs.620.00. Pay by 05-Jan-2027."
        val c = assertNotNull(policy.capture(Source.SMS, "VM-HDFCBK", text, at, "sms-n1"))
        assertTrue(c.notice)
        assertNull(c.event.parsed)
    }

    @Test fun pointsExpiringGoesUp() {
        val text = "1,250 Reward Points on your ICICI Bank Credit Card XX5678 will expire on 31-Dec-2026. Redeem now."
        val c = assertNotNull(policy.capture(Source.SMS, "AD-ICICIB", text, at, "sms-n2"))
        assertTrue(c.notice)
    }

    @Test fun spendIsNotANotice() {
        assertFalse(policy.isCardNotice("Rs.1,200.00 spent on HDFC Bank Credit Card XX1234 at AMAZON. Total due Rs 5,000"))
        assertFalse(policy.isCardNotice("Your OTP is [OTP]"))
        assertEquals(false, policy.isCardNotice("Get 10X reward points on your credit card this weekend"))
    }
}
