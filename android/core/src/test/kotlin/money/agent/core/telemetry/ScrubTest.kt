package money.agent.core.telemetry

import kotlin.test.Test
import kotlin.test.assertEquals

class ScrubTest {
    @Test
    fun scrubsMoneyData() {
        val cases = mapOf(
            "paid Rs. 1,234.50 to ravi@okhdfc" to "paid <amount> to <email>",
            "a/c XX1234 debited ₹500" to "a/c XX# debited <amount>",
            "Unexpected JSON token at offset 12: \"SWIGGY 9876\"" to "Unexpected JSON token at offset 12: \"…\"",
            "call 9876543210 on 2026-12-15" to "call # on #",
            "timeout after 30s" to "timeout after 30s",
        )
        for ((input, want) in cases) assertEquals(want, Scrub.text(input), input)
        assertEquals(301, Scrub.text("x".repeat(400)).length)
    }
}
