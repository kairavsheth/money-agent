package money.agent.core

/** Money is integer paise everywhere. These helpers never go through a floating-point type. */
object Money {
    private val amount = Regex("""^\d{1,3}(?:,\d{2,3})*(?:\.\d{1,2})?$|^\d+(?:\.\d{1,2})?$""")

    /**
     * Parses a rupee amount as printed in Indian alerts ("1,23,456.50", "450", "450.5") into paise.
     * Returns null for anything else, including more than two decimals.
     */
    fun parseRupees(text: String): Long? {
        val t = text.trim()
        if (!amount.matches(t)) return null
        val plain = t.replace(",", "")
        val dot = plain.indexOf('.')
        val rupees = if (dot < 0) plain else plain.substring(0, dot)
        val frac = if (dot < 0) "" else plain.substring(dot + 1)
        val paise = when (frac.length) { 0 -> 0L; 1 -> frac.toLong() * 10; else -> frac.toLong() }
        if (rupees.length > 15) return null
        return rupees.toLong() * 100 + paise
    }

    /** 45000 -> "450.00". Used for display and for upi:// links. */
    fun format(paise: Long): String {
        val sign = if (paise < 0) "-" else ""
        val a = kotlin.math.abs(paise)
        return "%s%d.%02d".format(sign, a / 100, a % 100)
    }

    /** 12345650 -> "₹1,23,456.50" with Indian digit grouping. */
    fun display(paise: Long): String {
        val sign = if (paise < 0) "-" else ""
        val a = kotlin.math.abs(paise)
        val r = (a / 100).toString()
        val grouped = if (r.length <= 3) r else {
            val head = r.dropLast(3)
            head.reversed().chunked(2).joinToString(",").reversed() + "," + r.takeLast(3)
        }
        return "%s₹%s.%02d".format(sign, grouped, a % 100)
    }
}
