package money.agent.core.telemetry

/**
 * Makes free text safe to send to PostHog (crash messages): emails and UPI ids, quoted values,
 * amounts and any run of three or more digits (account, card and phone numbers, ids, dates) are
 * replaced, and the result is clipped to 300 characters. The backend's telemetry.Scrub does the same.
 */
object Scrub {
    private val email = Regex("""[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+""")
    private val quoted = Regex(""""[^"]{0,200}"|'[^']{0,200}'|=\([^)]{0,300}\)""")
    private val money = Regex("""(?i)(₹|rs\.?|inr)\s*[\d,]+(\.\d+)?""")
    private val digits = Regex("""\d[\d,.:/\-]{2,}\d|\d{3,}""")
    private val space = Regex("""\s+""")

    fun text(s: String): String {
        var t = email.replace(s, "<email>")
        t = quoted.replace(t) { m ->
            val q = m.value
            if (q.startsWith("=(")) "=(…)" else q.first() + "…" + q.last()
        }
        t = money.replace(t, "<amount>")
        t = digits.replace(t, "#")
        t = space.replace(t, " ").trim()
        return if (t.length > 300) t.take(300) + "…" else t
    }
}
