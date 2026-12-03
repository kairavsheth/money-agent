package money.agent.core.people

import java.security.MessageDigest

/**
 * upi://pay links, byte for byte the same as the backend's upi.Link (backend/upi). The app only
 * hands the link to the member's UPI app through the system chooser; it never moves money.
 */
object Upi {
    private val vpaShape = Regex("""^[a-zA-Z0-9][a-zA-Z0-9._-]{0,99}@[a-zA-Z][a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*$""")
    const val MAX_NOTE = 50

    fun normalizeVpa(s: String): String = s.trim().lowercase()

    fun validVpa(s: String): Boolean = s.length <= 160 && vpaShape.matches(s)

    /**
     * `upi://pay?pa=..&pn=..&am=..&cu=INR&tn=..`. [amountPaise] 0 leaves the amount out (the payer
     * types it: the fallback for apps that refuse a prefilled amount). Returns "" for a bad VPA or a
     * negative amount.
     */
    fun link(payeeVpa: String, payeeName: String, amountPaise: Long, note: String): String {
        val vpa = normalizeVpa(payeeVpa)
        if (!validVpa(vpa) || amountPaise < 0) return ""
        val b = StringBuilder("upi://pay?pa=").append(escape(vpa))
        payeeName.trim().takeIf { it.isNotEmpty() }?.let { b.append("&pn=").append(escape(it)) }
        if (amountPaise > 0) b.append("&am=").append(amountPaise / 100).append('.').append("%02d".format(amountPaise % 100))
        b.append("&cu=INR")
        note.trim().takeIf { it.isNotEmpty() }?.let { n ->
            val cps = n.codePoints().toArray()
            val cut = if (cps.size > MAX_NOTE) String(cps, 0, MAX_NOTE).trim() else n
            b.append("&tn=").append(escape(cut))
        }
        return b.toString()
    }

    private fun escape(s: String): String {
        val hex = "0123456789ABCDEF"
        val b = StringBuilder()
        for (byte in s.toByteArray(Charsets.UTF_8)) {
            val c = byte.toInt() and 0xff
            val ch = c.toChar()
            if (ch in 'a'..'z' || ch in 'A'..'Z' || ch in '0'..'9' || ch == '-' || ch == '.' || ch == '_' || ch == '~' || ch == '@') {
                b.append(ch)
            } else {
                b.append('%').append(hex[c shr 4]).append(hex[c and 15])
            }
        }
        return b.toString()
    }
}

object Phones {
    /**
     * The canonical form hashed for `phone_sha256`: "+" and the digits, with Indian numbers written
     * as +91 and 10 digits whatever way they were stored ("098000 00001", "+91 98000-00001"). The
     * backend never sees a number, so only phones of this app need to agree on the form.
     */
    fun canonical(raw: String): String? {
        var d = raw.filter { it.isDigit() }
        if (raw.trim().startsWith("00")) d = d.removePrefix("00")
        d = when {
            d.length == 10 -> "91$d"
            d.length == 11 && d.startsWith("0") -> "91" + d.drop(1)
            d.length == 12 && d.startsWith("91") -> d
            d.length in 8..15 -> d
            else -> return null
        }
        return "+$d"
    }

    /** Lowercase hex SHA-256 of [canonical], or null when it isn't a phone number. */
    fun sha256(raw: String): String? = canonical(raw)?.let { c ->
        MessageDigest.getInstance("SHA-256").digest(c.toByteArray()).joinToString("") { "%02x".format(it) }
    }
}
