package money.agent.core

/**
 * Strips what may not leave the phone: account and card numbers down to their last 4 digits,
 * OTPs and balances. A port of backend/ingest/redact.go plus one stricter OTP rule; the server
 * redacts again, and the backend's test cases are repeated in RedactorTest.
 */
object Redactor {
    // 8 or more digits, optionally grouped by spaces or dashes: account and card numbers.
    private val longNumber = Regex("""\d(?:[ -]?\d){7,}""")
    // Already-masked numbers such as XXXX1234 or ****1234 keep their last 4 only.
    private val maskedNumber = Regex("""(?i)[x*]{2,}[ -]?(\d{4})\b""")
    private val otp = Regex("""(?i)\b(otp|one[- ]time password|verification code)\b([^0-9]{0,30})\d{4,8}""")
    // Phone-only, stricter than the server: "OTP for txn of Rs 500 is 9921" hides the code behind an
    // amount, which the shared pattern stops at. Runs first; the shared patterns then run unchanged.
    private val otpAfterIs = Regex("""(?i)\b(otp|one[- ]time password|verification code)\b([^\n]{0,60}?\b(?:is|:)\s*)\d{4,8}\b""")
    // A date written with dashes ("12-12-2026", "2026-12-12") is 8 digits too, but no account number:
    // due dates on bills must survive.
    private val dashDate = Regex(
        """(?:(?:0?[1-9]|[12]\d|3[01])-(?:0?[1-9]|1[0-2])-(?:\d{2}|(?:19|20)\d{2})|(?:19|20)\d{2}-(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01]))""",
    )
    private val balance = Regex(
        """(?i)\b(avl\.? ?bal(?:ance)?|available balance|avail(?:able)? bal|bal(?:ance)?)\b\s*(?:is|:|-)?\s*(?:rs\.?|inr|₹)?\s*-?[\d,]+(?:\.\d+)?""",
    )

    fun redact(s: String): String {
        var out = otpAfterIs.replace(s, "$1$2[OTP]")
        out = otp.replace(out, "$1$2[OTP]")
        out = balance.replace(out, "[BALANCE]")
        out = longNumber.replace(out) { m ->
            if (dashDate.matches(m.value)) return@replace m.value
            val d = m.value.replace(" ", "").replace("-", "")
            "XX" + d.takeLast(4)
        }
        out = maskedNumber.replace(out, "XX$1")
        return out
    }
}
