package money.agent.core

import java.time.LocalTime
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class QuietHoursTest {
    private fun t(h: Int, m: Int = 0) = LocalTime.of(h, m)

    @Test fun wrapsMidnight() {
        val q = QuietHours(t(22, 30), t(7))
        assertTrue(q.isQuiet(t(23)))
        assertTrue(q.isQuiet(t(0)))
        assertTrue(q.isQuiet(t(6, 59)))
        assertFalse(q.isQuiet(t(7)))
        assertFalse(q.isQuiet(t(12)))
        assertTrue(q.isQuiet(t(22, 30)))
        assertFalse(q.isQuiet(t(22, 29)))
    }

    @Test fun sameDay() {
        val q = QuietHours(t(13), t(14))
        assertTrue(q.isQuiet(t(13, 30)))
        assertFalse(q.isQuiet(t(14)))
    }

    @Test fun offWhenEqualOrDisabled() {
        assertFalse(QuietHours(t(9), t(9)).isQuiet(t(9)))
        assertFalse(QuietHours(t(0), t(23), enabled = false).isQuiet(t(12)))
    }

    @Test fun nudgeStyle() {
        val debit = ParsedTxn(100, Direction.DEBIT, template = "x")
        assertEquals(NudgeStyle.HEADS_UP, NudgePolicy.style(debit, duplicate = false, quiet = false))
        assertEquals(NudgeStyle.SILENT, NudgePolicy.style(debit, duplicate = false, quiet = true))
        assertEquals(NudgeStyle.NONE, NudgePolicy.style(debit, duplicate = true, quiet = false))
        assertEquals(NudgeStyle.NONE, NudgePolicy.style(debit.copy(direction = Direction.CREDIT), false, false))
        assertEquals(NudgeStyle.NONE, NudgePolicy.style(null, false, false))
    }
}
