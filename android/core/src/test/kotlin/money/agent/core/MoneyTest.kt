package money.agent.core

import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull

class MoneyTest {
    @Test fun parse() {
        assertEquals(45000L, Money.parseRupees("450"))
        assertEquals(45000L, Money.parseRupees("450.00"))
        assertEquals(45050L, Money.parseRupees("450.5"))
        assertEquals(12345650L, Money.parseRupees("1,23,456.50"))
        assertEquals(129900L, Money.parseRupees("1,299.00"))
        assertEquals(1L, Money.parseRupees("0.01"))
        assertNull(Money.parseRupees("4.505"))
        assertNull(Money.parseRupees("abc"))
        assertNull(Money.parseRupees(""))
        assertNull(Money.parseRupees("1,2,3"))
    }

    @Test fun format() {
        assertEquals("450.00", Money.format(45000))
        assertEquals("0.05", Money.format(5))
        assertEquals("₹1,23,456.50", Money.display(12345650))
        assertEquals("₹999.00", Money.display(99900))
        assertEquals("₹1,000.00", Money.display(100000))
        assertEquals("-₹10,00,000.00", Money.display(-100000000))
    }
}
