package money.agent.core.templates

import money.agent.core.AccountKind.BANK
import money.agent.core.AccountKind.CARD
import money.agent.core.Direction.CREDIT
import money.agent.core.Direction.DEBIT
import money.agent.core.Source.SMS

/**
 * Bank SMS templates, written from scratch for this project. Shared fragments keep the patterns
 * readable; every pattern is case-insensitive.
 */
object BankTemplates {
    /** "Rs.450.00", "Rs 450", "INR 1,299.50", "₹450". */
    internal const val AMT = """(?:rs\.?|inr|₹)\s*(?<amount>\d[\d,]*(?:\.\d{1,2})?)"""

    /** A masked or bare account/card number: "XX2210", "*2210", "XXXXXX2210", "2210". */
    internal const val LAST4 = """(?:[x*]+\s?)?(?<last4>\d{4,})"""

    /** A date token, kept loose; [SenderTemplate.parseDate] decides whether it is one. */
    internal const val DATE = """(?<date>\d{1,2}[-/.\s]?(?:\d{1,2}|[a-z]{3})[-/.\s]?\d{2,4}|\d{4}-\d{2}-\d{2})"""

    internal const val TIME = """(?<time>\d{1,2}:\d{2}(?::\d{2})?(?:\s?[ap]m)?)"""

    private val HDFC = setOf("HDFCBK", "HDFCBN")

    val hdfc = listOf(
        // Sent Rs.450.00
        // From HDFC Bank A/C *2210
        // To ZEPTO
        // On 02/12/26
        // Ref 403011111111
        SenderTemplate(
            id = "hdfc.upi.debit.v1", source = SMS, senders = HDFC, direction = DEBIT, accountKind = BANK,
            pattern = """sent\s+$AMT\s+from\s+hdfc\s+bank\s+a/c\s+$LAST4\s+to\s+(?<party>[^\n]+?)\s+on\s+$DATE\s+ref\s+(?<ref>\d{6,})""",
        ),
        // Spent Rs.1,299.00 On HDFC Bank Card 4417 At AMAZON PAY INDIA On 2026-12-02:13:05:11
        SenderTemplate(
            id = "hdfc.card.debit.v1", source = SMS, senders = HDFC, direction = DEBIT, accountKind = CARD,
            pattern = """spent\s+$AMT\s+on\s+hdfc\s+bank\s+card\s+$LAST4\s+at\s+(?<party>.+?)\s+on\s+(?<date>\d{4}-\d{2}-\d{2}):$TIME""",
        ),
        // Rs.25,000.00 credited to HDFC Bank A/c XX2210 on 01-12-26 from VPA ravi@okaxis (UPI 433512345678)
        SenderTemplate(
            id = "hdfc.upi.credit.v1", source = SMS, senders = HDFC, direction = CREDIT, accountKind = BANK,
            pattern = """$AMT\s+credited\s+to\s+hdfc\s+bank\s+a/c\s+$LAST4\s+on\s+$DATE\s+from\s+vpa\s+(?<vpa>[\w.\-]+@[\w.\-]+)\s*\(upi\s+(?<ref>\d{6,})\)""",
        ),
        // Update! INR 52,000.00 deposited in HDFC Bank A/c XX2210 on 01-DEC-26 for NEFT Cr-ACME0000123-ACME PAYROLL.
        SenderTemplate(
            id = "hdfc.deposit.v1", source = SMS, senders = HDFC, direction = CREDIT, accountKind = BANK,
            pattern = """$AMT\s+deposited\s+in\s+hdfc\s+bank\s+a/c\s+$LAST4\s+on\s+$DATE\s+for\s+(?<party>[^.\n]+)""",
        ),
    )

    val all: List<SenderTemplate> get() = hdfc
}
