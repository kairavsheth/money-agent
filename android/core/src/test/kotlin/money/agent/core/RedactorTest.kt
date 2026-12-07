package money.agent.core

import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse

class RedactorTest {
    // The first block is copied from backend/ingest/redact_test.go: phone and server must agree.
    private val shared = mapOf(
        "UPI/402912345678/Swiggy/swiggy@icici" to "UPI/XX5678/Swiggy/swiggy@icici",
        "Card 4111 1111 1111 4417 used at AMAZON" to "Card XX4417 used at AMAZON",
        "A/c XXXXXX2210 debited Rs 500. Avl Bal Rs 12,345.67" to "A/c XX2210 debited Rs 500. [BALANCE]",
        "Your OTP is 482913. Do not share" to "Your OTP is [OTP]. Do not share",
        "NEFT-HDFC0000123-ACME PAYROLL" to "NEFT-HDFC0000123-ACME PAYROLL",
        "Available balance: INR 1,00,000.00" to "[BALANCE]",
        "acct **1234 credited" to "acct XX1234 credited",
        "Amount 1234.50 at shop" to "Amount 1234.50 at shop",
        "Bill due on 12-12-2026 for CA 1234-5678-9012" to "Bill due on 12-12-2026 for CA XX9012",
        "Pay by 2026-01-05" to "Pay by 2026-01-05",
    )

    private val phone = mapOf(
        "Sent Rs.450.00\nFrom HDFC Bank A/C *2210\nTo ZEPTO\nOn 02/12/26\nRef 403011111111" to
            "Sent Rs.450.00\nFrom HDFC Bank A/C *2210\nTo ZEPTO\nOn 02/12/26\nRef XX1111",
        "Spent on card 5123-4567-8901-2345. Bal: Rs.9,000" to "Spent on card XX2345. [BALANCE]",
        "OTP for txn of Rs 500 is 9921. Avl bal INR 3,000.50" to "OTP for txn of Rs 500 is [OTP]. [BALANCE]",
        "Verification code: 123456" to "Verification code: [OTP]",
        "a/c no. 001234567890 credited" to "a/c no. XX7890 credited",
        "Ref No 12345678" to "Ref No XX5678",
        "Rs.1,23,456.00 debited" to "Rs.1,23,456.00 debited",
        "Card XXXX XXXX XXXX 4417" to "Card XXXX XXXX XX4417",
    )

    @Test fun matchesBackend() = check(shared)

    @Test fun phoneCases() = check(phone)

    @Test fun noLongDigitRunSurvives() {
        val inputs = shared.keys + phone.keys + listOf("9876543210 called", "IFSC HDFC0001234 acct 50100123456789")
        for (s in inputs) {
            val out = Redactor.redact(s)
            // Dash-written dates (due dates) are kept on purpose; nothing else may keep 8 digits.
            val noDates = out.replace(Regex("""\b\d{1,2}-\d{1,2}-\d{2,4}\b|\b\d{4}-\d{2}-\d{2}\b"""), "")
            assertFalse(Regex("""\d{8,}""").containsMatchIn(noDates.replace(Regex("""[ -]"""), "")), "digits left in $out")
        }
    }

    @Test fun idempotent() {
        for (s in shared.keys + phone.keys) assertEquals(Redactor.redact(s), Redactor.redact(Redactor.redact(s)))
    }

    private fun check(cases: Map<String, String>) {
        for ((input, want) in cases) assertEquals(want, Redactor.redact(input), "redact($input)")
    }
}
