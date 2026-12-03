package money.agent.core

import money.agent.core.api.Answer
import money.agent.core.api.ApiClient
import money.agent.core.api.ApiException
import money.agent.core.api.EventResult
import money.agent.core.api.Heartbeat
import money.agent.core.api.RegisterRequest
import money.agent.core.api.Signer
import money.agent.core.api.Signing
import org.junit.Assume.assumeTrue
import java.security.KeyPairGenerator
import java.security.Signature
import java.security.interfaces.ECPublicKey
import java.security.spec.ECGenParameterSpec
import java.time.OffsetDateTime
import java.util.Base64
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNotNull
import kotlin.test.assertTrue
import kotlin.test.fail

/**
 * The phone's client against a running backend, with a P-256 key signing exactly as the Keystore
 * key does (SHA256withECDSA, DER). Skipped unless MONEY_E2E_URL and MONEY_E2E_INVITE are set:
 *
 *   MONEY_E2E_URL=http://localhost:8080 MONEY_E2E_INVITE=ABCD-... ./gradlew :core:test --tests '*E2eTest*'
 */
class E2eTest {
    @Test fun captureNudgeAnswer() {
        val url = System.getenv("MONEY_E2E_URL")
        val invite = System.getenv("MONEY_E2E_INVITE")
        assumeTrue("MONEY_E2E_URL and MONEY_E2E_INVITE not set", url != null && invite != null)

        val kp = KeyPairGenerator.getInstance("EC").apply { initialize(ECGenParameterSpec("secp256r1")) }.generateKeyPair()
        val api = ApiClient(url!!)
        val reg = api.register(
            RegisterRequest(
                inviteCode = invite!!,
                publicKey = Base64.getEncoder().encodeToString(Signing.uncompressedPoint(kp.public as ECPublicKey)),
                keyAlg = "p256",
                label = "e2e",
            ),
        )
        api.credentials = ApiClient.Credentials(reg.deviceId, Signer { data ->
            Signature.getInstance("SHA256withECDSA").run { initSign(kp.private); update(data); sign() }
        })

        // The accounts the alerts name must be in the registry before an answer can post them.
        for ((kind, last4) in listOf("bank" to "2210", "card" to "4417")) {
            try {
                api.postJson(
                    "/accounts",
                    """{"kind":"$kind","institution":"HDFC","last4":"$last4","sender_ids":["HDFCBK"],"legal_owner_member_id":${reg.memberId}}""",
                )
            } catch (e: ApiException) {
                println("account $kind $last4: ${e.message}") // already registered by an earlier run
            }
        }

        val now = OffsetDateTime.now()
        // A fresh UTR per run: the backend dedupes one payment across the household by reference.
        val utr = "4030" + (System.currentTimeMillis() % 100_000_000).toString().padStart(8, '0')
        val amount = 40000 + (System.currentTimeMillis() % 9000)
        val rupees = Money.format(amount)
        val policy = CapturePolicy()
        fun cap(source: Source, sender: String, text: String, id: String) =
            policy.capture(source, sender, text, now, "e2e-$id-${System.nanoTime()}")!!.event

        val sms = cap(Source.SMS, "VM-HDFCBK", "Sent Rs.$rupees\nFrom HDFC Bank A/C *2210\nTo ZEPTO\nOn ${now.toLocalDate().format(java.time.format.DateTimeFormatter.ofPattern("dd/MM/yy"))}\nRef $utr", "sms")
        val card = cap(Source.SMS, "VM-HDFCBK", "Spent Rs.${Money.format(amount + 100_000)} On HDFC Bank Card 4417 At AMAZON PAY INDIA On ${now.toLocalDate()}:${now.toLocalTime().withNano(0).minusMinutes(1)} Not You?", "card")
        val unparsed = cap(Source.SMS, "VM-HDFCBK", "Your HDFC Bank A/c XX2210 has been debited for Rs.199.00 towards NACH mandate NETFLIX", "un")
        val events = listOf(sms, card, unparsed)
        val res = api.postEvents(events).results
        println("results: $res")
        assertEquals(events.map { it.clientId }, res.map { it.clientId })
        assertEquals(EventResult.NEW, res[0].status)
        assertEquals(EventResult.NEW, res[1].status)
        assertEquals(EventResult.UNPARSED, res[2].status)
        val p0 = assertNotNull(res[0].proposalId)
        val p1 = assertNotNull(res[1].proposalId)

        // Resending is safe: same client_ids, no new proposals.
        val again = api.postEvents(events).results
        println("again: $again")
        assertEquals(listOf(p0, p1), again.take(2).map { it.proposalId })

        // The same payment from GPay's notification, with the reference: a duplicate, never a second nudge.
        val ntf = cap(Source.NOTIFICATION, "com.google.android.apps.nbu.paisa.user", "₹$rupees paid to Zepto\nPaid via HDFC Bank 2210\nUPI transaction ID: $utr", "ntf")
        val dup = api.postEvents(listOf(ntf)).results.single()
        println("dup: $dup")
        assertEquals(EventResult.DUPLICATE, dup.status)
        assertEquals(p0, dup.proposalId)

        val pending = api.pendingProposals().proposals
        assertTrue(pending.any { it.id == p0 } && pending.any { it.id == p1 }, "pending: $pending")
        val cats = api.categories()
        println("categories: $cats") // empty for a new household until something is posted

        val a0 = api.answer(Answer(p0, Answer.CHANGE, "Expenses:Food:Groceries", "weekly"))
        println("answer: $a0")
        try {
            api.answer(Answer(p0, Answer.CONFIRM))
            fail("second answer should be 409")
        } catch (e: ApiException) {
            assertTrue(e.conflict, e.message)
        }
        api.answer(Answer(p1, Answer.REJECT, note = "e2e"))
        assertTrue(api.pendingProposals().proposals.none { it.id == p0 || it.id == p1 })

        api.heartbeat(Heartbeat("0.1.0", smsPermission = true, listenerEnabled = true))

        // P2: learned templates are served (possibly none yet) and compile on the JVM.
        val served = api.templates().templates
        println("templates: ${served.size}, usable here: ${money.agent.core.templates.ServedTemplateSet(served).size}")

        // P3: members, balances, inbox, contacts.
        val members = api.members()
        println("members: $members")
        assertEquals(reg.memberId, members.me)
        println("balances: ${api.balances()}")
        println("inbox: ${api.inbox().items.map { it.kind + ": " + it.title }}")
        val hash = money.agent.core.people.Phones.sha256("+91 98000 00001")!!
        val stored = api.postContacts(listOf(money.agent.core.api.ContactIn("Priya Shah", hash, listOf("Priya.S@okhdfc"))))
        println("contacts: $stored")
        val c = api.contacts().contacts.single { it.phoneSha256 == hash }
        assertTrue(c.vpas.any { it.vpa == "priya.s@okhdfc" && it.confirmed }, "contact: $c")
        assertEquals("upi://pay?pa=priya.s@okhdfc&pn=Priya%20Shah&am=400.00&cu=INR&tn=settle", money.agent.core.people.Upi.link(c.vpas[0].vpa, c.name, 40000, "settle"))

        // P3 answer with spent_for: a fresh debit, confirmed as for the family.
        val utr2 = (utr.toLong() + 1).toString()
        val fam = cap(Source.SMS, "VM-HDFCBK", "Sent Rs.${Money.format(amount + 7)}\nFrom HDFC Bank A/C *2210\nTo BIGBASKET\nOn ${now.toLocalDate().format(java.time.format.DateTimeFormatter.ofPattern("dd/MM/yy"))}\nRef $utr2", "fam")
        val fr = api.postEvents(listOf(fam)).results.single()
        println("family event: $fr")
        val pf = assertNotNull(fr.proposalId)
        if (fr.nudgeKind == money.agent.core.api.NudgeKind.AUTO_POSTED) {
            println("auto-posted; changing it")
            println(api.answer(Answer(pf, Answer.CHANGE, "Expenses:Food:Groceries", spentFor = money.agent.core.api.SpentFor.FAMILY)))
        } else {
            println(api.answer(Answer(pf, Answer.CHANGE, "Expenses:Food:Groceries", spentFor = money.agent.core.api.SpentFor.FAMILY)))
        }
        println("balances after: ${api.balances()}")

        // A wrong signature is refused.
        api.credentials = ApiClient.Credentials(reg.deviceId, Signer { ByteArray(70) })
        try { api.categories(); fail("bad signature accepted") } catch (e: ApiException) { assertTrue(e.unauthorized) }
    }
}
