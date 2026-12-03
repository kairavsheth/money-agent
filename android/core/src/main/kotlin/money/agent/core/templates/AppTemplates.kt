package money.agent.core.templates

import money.agent.core.AccountKind.UPI
import money.agent.core.Direction.CREDIT
import money.agent.core.Direction.DEBIT
import money.agent.core.Source.NOTIFICATION

/**
 * Notification templates for UPI apps. The text is the title, a newline, then the body. Any
 * known package's notification is captured; only those that fit a shape below are parsed.
 */
object AppTemplates {
    private const val AMT = BankTemplates.AMT

    /** Optional "Paid via HDFC Bank 2210" line: the funding account. */
    private const val VIA = """(?:\n[^\n]*?paid\s+via\s+[^\n\d]*(?<last4>\d{4}))?"""

    /** Optional "UPI transaction ID: 433512345678" / "UPI Ref: ..." line, anywhere after the headline. */
    private const val REF = """(?:[\s\S]*?(?:transaction\s+id|ref(?:erence)?(?:\s+no\.?)?)[:\s]*(?<ref>\d{6,}))?"""

    private val GPAY = setOf("com.google.android.apps.nbu.paisa.user")
    private val PHONEPE = setOf("com.phonepe.app")
    private val PAYTM = setOf("net.one97.paytm")

    val all: List<SenderTemplate> = listOf(
        // ₹450 paid to Zepto
        // Paid via HDFC Bank 2210
        SenderTemplate(
            id = "gpay.debit.v1", source = NOTIFICATION, senders = GPAY, direction = DEBIT, accountKind = UPI,
            pattern = """$AMT\s+paid\s+to\s+(?<party>[^\n]+)$VIA$REF""",
        ),
        // Received ₹200 from Ravi Kumar
        SenderTemplate(
            id = "gpay.credit.v1", source = NOTIFICATION, senders = GPAY, direction = CREDIT, accountKind = UPI,
            pattern = """received\s+$AMT\s+from\s+(?<party>[^\n]+)$VIA$REF""",
        ),
        // Paid ₹450 to Zepto
        // UPI Ref: 433512345678
        SenderTemplate(
            id = "phonepe.debit.v1", source = NOTIFICATION, senders = PHONEPE, direction = DEBIT, accountKind = UPI,
            pattern = """paid\s+$AMT\s+to\s+(?<party>[^\n]+)$REF""",
        ),
        // Payment received
        // ₹200 received from Ravi Kumar
        SenderTemplate(
            id = "phonepe.credit.v1", source = NOTIFICATION, senders = PHONEPE, direction = CREDIT, accountKind = UPI,
            pattern = """$AMT\s+received\s+from\s+(?<party>[^\n]+)$REF""",
        ),
        // Payment successful
        // ₹450 sent to Zepto
        // UPI transaction ID: 433512345678
        SenderTemplate(
            id = "paytm.debit.v1", source = NOTIFICATION, senders = PAYTM, direction = DEBIT, accountKind = UPI,
            pattern = """$AMT\s+(?:sent|paid)\s+to\s+(?<party>[^\n]+)$REF""",
        ),
        // Money received
        // ₹200 received from Ravi Kumar in your Paytm UPI
        SenderTemplate(
            id = "paytm.credit.v1", source = NOTIFICATION, senders = PAYTM, direction = CREDIT, accountKind = UPI,
            pattern = """$AMT\s+received\s+from\s+(?<party>[^\n]+?)(?:\s+in\s+your\s+[^\n]*)?(?:\n|$)$REF""",
        ),
    )
}
