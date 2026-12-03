package money.agent.core

import java.time.LocalTime

/**
 * Nudges inside quiet hours are posted silently (no sound, no heads-up). [start] == [end] means
 * quiet hours are off. A window may wrap past midnight (22:00 to 07:00).
 */
data class QuietHours(val start: LocalTime, val end: LocalTime, val enabled: Boolean = true) {
    fun isQuiet(t: LocalTime): Boolean {
        if (!enabled || start == end) return false
        return if (start < end) t >= start && t < end else t >= start || t < end
    }

    companion object {
        val DEFAULT = QuietHours(LocalTime.of(22, 30), LocalTime.of(7, 0))
    }
}

enum class NudgeStyle { HEADS_UP, SILENT, NONE }

object NudgePolicy {
    /**
     * How to tell the member about a capture. Debits are asked about at once; credits wait for the
     * inbox. A duplicate is never nudged. Quiet hours turn a heads-up into a silent notification.
     */
    fun style(parsed: ParsedTxn?, duplicate: Boolean, quiet: Boolean, autoPosted: Boolean = false): NudgeStyle = when {
        duplicate -> NudgeStyle.NONE
        // Already in the books: tell, don't ask, and never with sound.
        autoPosted -> NudgeStyle.SILENT
        parsed == null || parsed.direction != Direction.DEBIT -> NudgeStyle.NONE
        quiet -> NudgeStyle.SILENT
        else -> NudgeStyle.HEADS_UP
    }
}
