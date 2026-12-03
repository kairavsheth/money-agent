package money.agent.core

import money.agent.core.people.Phones
import money.agent.core.people.Upi
import java.net.URI
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertNull

class UpiTest {
    // The same cases as backend/upi/upi_test.go: phone and server must build identical links.
    private data class Case(val vpa: String, val payee: String, val note: String, val paise: Long, val want: String)

    private val cases = listOf(
        Case("priya.s@okhdfc", "Priya Shah", "Goa trip settle", 12345,
            "upi://pay?pa=priya.s@okhdfc&pn=Priya%20Shah&am=123.45&cu=INR&tn=Goa%20trip%20settle"),
        Case("rohan@ybl", "Rohan", "", 200000, "upi://pay?pa=rohan@ybl&pn=Rohan&am=2000.00&cu=INR"),
        Case("rohan@ybl", "", "", 5, "upi://pay?pa=rohan@ybl&am=0.05&cu=INR"),
        Case("Rohan@YBL ", "Rohan", "", 0, "upi://pay?pa=rohan@ybl&pn=Rohan&cu=INR"),
        Case("a-b_c@paytm", "A&B = C+D", "50% off? #1/2", 100,
            "upi://pay?pa=a-b_c@paytm&pn=A%26B%20%3D%20C%2BD&am=1.00&cu=INR&tn=50%25%20off%3F%20%231%2F2"),
        Case("priya@okaxis", "प्रिया", "", 100,
            "upi://pay?pa=priya@okaxis&pn=%E0%A4%AA%E0%A5%8D%E0%A4%B0%E0%A4%BF%E0%A4%AF%E0%A4%BE&am=1.00&cu=INR"),
        Case("x@upi", "", "ab ".repeat(30), 100,
            "upi://pay?pa=x@upi&am=1.00&cu=INR&tn=" + "ab ".repeat(30).substring(0, 50).trim().replace(" ", "%20")),
        Case("priya", "Priya", "", 100, ""),
        Case("a@b@c", "", "", 100, ""),
        Case("a@1bank", "", "", 100, ""),
        Case("pri ya@ok", "", "", 100, ""),
        Case("x@upi", "", "", -1, ""),
    )

    @Test fun matchesBackend() {
        for (c in cases) {
            val got = Upi.link(c.vpa, c.payee, c.paise, c.note)
            assertEquals(c.want, got, "link(${c.vpa}, ${c.payee}, ${c.paise}, ${c.note})")
            if (got.isEmpty()) continue
            assertFalse('+' in got)
            val u = URI(got)
            assertEquals("upi", u.scheme)
        }
    }

    @Test fun phoneCanonicalForm() {
        val same = listOf("9800000001", "+91 98000 00001", "098000-00001", "0091 9800000001", "91-9800000001")
        val hashes = same.map { Phones.sha256(it) }.toSet()
        assertEquals(1, hashes.size, same.map { Phones.canonical(it) }.toString())
        assertEquals("+919800000001", Phones.canonical(same[0]))
        assertEquals(64, hashes.single()!!.length)
        assertEquals("+447700900123", Phones.canonical("+44 7700 900123"))
        assertNull(Phones.sha256("12345"))
    }
}
