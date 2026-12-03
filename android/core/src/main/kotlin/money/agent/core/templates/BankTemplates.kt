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


    /** Like [LAST4] but also accepts the 3-digit masks some banks print ("XX123"); then no last4 is kept. */
    private const val ACC = """(?:[x*]+\s?)?(?<last4>\d{3,})"""

    private val ICICI = setOf("ICICIB", "ICICIT")

    val icici = listOf(
        // ICICI Bank Acct XX1234 debited for Rs 250.00 on 02-Dec-26; BLUE TOKAI COFFEE credited. UPI:433512345678. Call 18002662 for dispute or SMS BLOCK 1234 to 9215676766.
        SenderTemplate(
            id = "icici.upi.debit.v1", source = SMS, senders = ICICI, direction = DEBIT, accountKind = BANK,
            pattern = """acc?t\s+$ACC\s+debited\s+(?:for|with)\s+$AMT\s+on\s+$DATE;\s*(?<party>[^;\n]+?)\s+credited\.\s*upi:\s*(?<ref>\d{6,})""",
        ),
        // INR 1,499.00 spent using ICICI Bank Card XX4006 on 02-Dec-26 on FLIPKART INTERNET. Avl Limit: INR 98,501.00. If not you, call 18002662.
        SenderTemplate(
            id = "icici.card.debit.v1", source = SMS, senders = ICICI, direction = DEBIT, accountKind = CARD,
            pattern = """$AMT\s+spent\s+using\s+icici\s+bank\s+card\s+$LAST4\s+on\s+$DATE\s+on\s+(?<party>[^\n]+?)\.(?:\s|$)""",
        ),
        // ICICI Bank Acct XX1234 is credited with Rs 5,000.00 on 02-Dec-26 from RAVI KUMAR. UPI:433512345678-ICICI Bank.
        SenderTemplate(
            id = "icici.credit.v1", source = SMS, senders = ICICI, direction = CREDIT, accountKind = BANK,
            pattern = """acc?t\s+$ACC\s+(?:is\s+)?credited\s+with\s+$AMT\s+on\s+$DATE[;,]?\s+(?:from\s+)?(?<party>[^.\n]+?)\.\s*(?:upi|imps|neft)[:\s]\s*(?<ref>\d{6,})""",
        ),
    )

    /** SBI prints some amounts bare ("debited by 120.0"); an optional Rs is accepted. */
    private const val SBI_AMT = """(?:rs\.?\s?)?(?<amount>\d[\d,]*(?:\.\d{1,2})?)"""

    private val SBI = setOf("SBIUPI", "SBIINB", "SBIPSG", "ATMSBI", "CBSSBI")

    val sbi = listOf(
        // Dear UPI user A/C X1234 debited by 120.0 on date 02Dec26 trf to SHOP NAME Refno 433512345678. If not u? call 1800111109. -SBI
        SenderTemplate(
            id = "sbi.upi.debit.v1", source = SMS, senders = SBI, direction = DEBIT, accountKind = BANK,
            pattern = """a/c\s+$LAST4\s+debited\s+by\s+$SBI_AMT\s+on\s+date\s+$DATE\s+trf\s+to\s+(?<party>.+?)\s+ref\s?no\.?\s*(?<ref>\d{6,})""",
        ),
        // Dear UPI user A/C X1234 credited by Rs 500.0 on date 02Dec26 trf from RAVI KUMAR Refno 433512345678. -SBI
        SenderTemplate(
            id = "sbi.upi.credit.v1", source = SMS, senders = SBI, direction = CREDIT, accountKind = BANK,
            pattern = """a/c\s+$LAST4\s+credited\s+by\s+$SBI_AMT\s+on\s+date\s+$DATE\s+trf\s+from\s+(?<party>.+?)\s+ref\s?no\.?\s*(?<ref>\d{6,})""",
        ),
        // Dear Customer, Rs 2000.00 withdrawn from A/c X1234 at ATM KORAMANGALA on 02Dec26 12:03:10. Avl Bal Rs 8,000.50. -SBI
        SenderTemplate(
            id = "sbi.atm.debit.v1", source = SMS, senders = SBI, direction = DEBIT, accountKind = BANK,
            pattern = """$AMT\s+withdrawn\s+from\s+a/c\s+$LAST4\s+at\s+(?<party>.+?)\s+on\s+$DATE\s+$TIME""",
        ),
    )

    private val AXIS = setOf("AXISBK", "AXISBN")

    val axis = listOf(
        // INR 300.00 debited
        // A/c no. XX5678
        // 02-12-26, 12:03:22
        // UPI/P2M/433512345678/BLUE TOKAI
        // Not you? SMS BLOCKUPI Cust ID to 919951860002
        SenderTemplate(
            id = "axis.upi.debit.v1", source = SMS, senders = AXIS, direction = DEBIT, accountKind = BANK,
            pattern = """$AMT\s+debited\s+a/c\s+no\.?\s+$LAST4\s+$DATE,\s*$TIME\s+upi/p2[ma]/(?<ref>\d{6,})/(?<party>[^\n]+)""",
        ),
        // Spent
        // Card no. XX4321
        // INR 1,499.00
        // 02-12-26 12:03:22
        // AMAZON PAY INDIA
        // Avl Lmt INR 90,000.00
        SenderTemplate(
            id = "axis.card.debit.v1", source = SMS, senders = AXIS, direction = DEBIT, accountKind = CARD,
            pattern = """spent\s+card\s+no\.?\s+$LAST4\s+$AMT\s+$DATE\s+$TIME\s+(?<party>[^\n]+)""",
        ),
        // INR 5,000.00 credited
        // A/c no. XX5678
        // 02-12-26, 12:03:22
        // UPI/P2A/433512345678/RAVI KUMAR
        // Axis Bank
        SenderTemplate(
            id = "axis.upi.credit.v1", source = SMS, senders = AXIS, direction = CREDIT, accountKind = BANK,
            pattern = """$AMT\s+credited\s+a/c\s+no\.?\s+$LAST4\s+$DATE,\s*$TIME\s+upi/p2[ma]/(?<ref>\d{6,})/(?<party>[^\n]+)""",
        ),
    )

    private val KOTAK = setOf("KOTAKB", "KMBANK")

    private const val VPA = """(?<vpa>[\w.\-]+@[\w.\-]+)"""

    val kotak = listOf(
        // Sent Rs.85.00 from Kotak Bank AC X9012 to merchant@ybl on 02-12-26.UPI Ref 433512345678. Not you, https://kotak.com/KBANKT/Fraud
        SenderTemplate(
            id = "kotak.upi.debit.v1", source = SMS, senders = KOTAK, direction = DEBIT, accountKind = BANK,
            pattern = """sent\s+$AMT\s+from\s+kotak\s+bank\s+a/?c\s+$LAST4\s+to\s+$VPA\s+on\s+$DATE\.?\s*upi\s+ref\s+(?<ref>\d{6,})""",
        ),
        // Received Rs.200.00 in your Kotak Bank AC X9012 from ravi@okaxis on 02-12-26.UPI Ref 433512345678.
        SenderTemplate(
            id = "kotak.upi.credit.v1", source = SMS, senders = KOTAK, direction = CREDIT, accountKind = BANK,
            pattern = """received\s+$AMT\s+in\s+your\s+kotak\s+bank\s+a/?c\s+$LAST4\s+from\s+$VPA\s+on\s+$DATE\.?\s*upi\s+ref\s+(?<ref>\d{6,})""",
        ),
    )

    val all: List<SenderTemplate> get() = hdfc + icici + sbi + axis + kotak
}
