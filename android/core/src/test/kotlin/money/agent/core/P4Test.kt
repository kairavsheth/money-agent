package money.agent.core

import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.long
import money.agent.core.api.ApiClient
import money.agent.core.api.ApiJson
import money.agent.core.api.Bookings
import money.agent.core.api.CashFloat
import money.agent.core.api.DictationCard
import money.agent.core.api.MoneyContext
import money.agent.core.api.Multipart
import money.agent.core.api.Signer
import money.agent.core.api.Signing
import money.agent.core.api.Transport
import java.time.OffsetDateTime
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue

class P4Test {
    @Test fun decodesDocExamples() {
        val ctx = ApiJson.decodeFromString(
            MoneyContext.serializer(),
            """{"id": 4, "kind": "trip", "name": "Trip to Goa", "starts_on": "2026-12-12", "ends_on": "2026-12-17",
             "status": "active", "budget_paise": 2000000, "reimbursable": false, "reimbursed_by": null,
             "proposed_from": "booking", "splitwise_group_id": null, "created_by_member_id": null,
             "member_ids": [3], "places": ["Goa"],
             "spent_paise": 1400000, "pct_spent": 70, "days_left": 3, "summary": "70% spent, 3 days left",
             "entries": [{"entry_id": 88, "date": "2026-12-13", "narration": "POS SEA SHACK GOA IN", "amount_paise": 230000, "set_by": "agent"}]}""",
        )
        assertEquals(70L, ctx.pctSpent)
        assertEquals(230000L, ctx.entries.single().amountPaise)

        val card = ApiJson.decodeFromString(
            DictationCard.serializer(),
            """{"id": 41, "status": "done", "transcript": "auto ke 120 cash", "parsed_by": "parser",
             "parsed": {"intent": "expense", "amount_paise": 12000, "amount_text": "120", "paid_with": "cash",
                        "what": "auto", "category": "Expenses:Transport", "confidence": 0.9},
             "outcome": "proposal", "result": {"proposal_id": 908, "message": "₹120 auto from your cash float"}}""",
        )
        assertEquals(12000L, card.parsed!!["amount_paise"]!!.jsonPrimitive.long)

        val f = ApiJson.decodeFromString(
            CashFloat.serializer(),
            """{"id": 3, "giver_member_id": 1, "holder_member_id": 2, "account_id": 77, "amount_paise": 500000,
             "balance_paise": 420000, "drawn_paise": 80000, "pending_paise": 12000, "left_paise": 408000,
             "low": false, "opened_on": "2026-12-01", "status": "open", "givers": [1]}""",
        )
        assertEquals(408000L, f.leftPaise)

        val b = ApiJson.decodeFromString(
            Bookings.serializer(),
            """{"bookings": [{"id": 2, "kind": "flight", "provider": "Skyline Air", "pnr": "K7QX2M", "starts_on": "2026-12-12",
              "ends_on": "2026-12-17", "origin": "Pune", "destination": "Goa", "amount_paise": 984000,
              "cancellation_terms": "x", "status": "cancelled", "refund_paise": 684000, "context_id": 4, "obligation_id": 9, "read_by": "template"}]}""",
        )
        assertEquals(684000L, b.bookings.single().refundPaise)
    }

    @Test fun multipartIsSignedOverItsExactBytes() {
        var sent: ByteArray? = null
        var headers = emptyMap<String, String>()
        var signed = ""
        val t = Transport { _, _, h, body -> sent = body; headers = h; 200 to """{"id":1,"status":"done","transcript":"x"}""".toByteArray() }
        val api = ApiClient("https://x.example", t, nowSeconds = { 9 })
        api.credentials = ApiClient.Credentials(1, Signer { signed = String(it); ByteArray(1) })
        api.dictateAudio("d-1", "2026-12-03T09:40:00+05:30", byteArrayOf(0, 1, 2, -1), "audio/mp4", transcript = "auto 120")
        assertEquals(Signing.signingString("POST", "/dictation", 9, sent!!), signed)
        assertTrue(headers["Content-Type"]!!.startsWith("multipart/form-data; boundary="))
        val text = String(sent!!, Charsets.ISO_8859_1)
        assertTrue("name=\"client_id\"\r\n\r\nd-1\r\n" in text)
        assertTrue("name=\"transcript\"\r\n\r\nauto 120\r\n" in text)
        assertTrue("filename=\"dictation.m4a\"\r\nContent-Type: audio/mp4\r\n\r\n" in text)
        assertTrue(text.trimEnd().endsWith("--"))
    }

    @Test fun splitwiseLinkCalls() {
        val seen = mutableListOf<String>()
        val replies = ArrayDeque(listOf(
            """{"status": "pending", "provider": "composio", "linking": true, "url": "https://connect.composio.example/link/lt_1"}""",
            """{"status": "active", "provider": "composio", "linking": false, "splitwise_user_id": 100, "splitwise_user": "Kairav",
             "linked_at": "2026-12-04T10:00:00Z", "last_synced_at": null}""",
            """{"status": "revoked", "provider": "composio", "linking": false, "splitwise_user_id": 100}""",
        ))
        val t = Transport { method, url, h, body ->
            seen += "$method $url ${body?.size ?: 0} ${h.containsKey("X-Signature")}"
            200 to replies.removeFirst().toByteArray()
        }
        val api = ApiClient("https://x.example", t, nowSeconds = { 9 })
        api.credentials = ApiClient.Credentials(1, Signer { ByteArray(1) })
        val started = api.startSplitwiseLink()
        assertTrue(started.linking)
        assertEquals("https://connect.composio.example/link/lt_1", started.url)
        val linked = api.splitwiseLink()
        assertTrue(linked.active)
        assertEquals("Kairav", linked.splitwiseUser)
        assertEquals(100L, linked.splitwiseUserId)
        assertEquals("revoked", api.unlinkSplitwise().status)
        assertEquals(
            listOf("POST https://x.example/splitwise/link 0 true", "GET https://x.example/splitwise/link 0 true", "DELETE https://x.example/splitwise/link 0 true"),
            seen,
        )
    }

    @Test fun multipartLayout() {
        val body = String(Multipart("B").field("a", "1").build())
        assertEquals("--B\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--B--\r\n", body)
    }

    @Test fun captureCarriesTheActiveContext() {
        val e = CapturePolicy().capture(
            Source.SMS, "VM-HDFCBK", "Sent Rs.60\nFrom HDFC Bank A/C *7781\nTo X\nOn 02/12/26\nRef 433500001234",
            OffsetDateTime.parse("2026-12-02T13:05:11+05:30"), "c", contextId = 4,
        )!!.event
        assertEquals(4L, e.contextId)
        assertTrue(ApiJson.encodeToString(money.agent.core.CaptureEvent.serializer(), e).contains(""","context_id":4,"""))
        val edits = buildJsonObject { put("amount_paise", JsonPrimitive(15000)) }
        assertEquals("""{"reject":false,"edits":{"amount_paise":15000}}""", ApiJson.encodeToString(money.agent.core.api.DictationConfirm.serializer(), money.agent.core.api.DictationConfirm(edits = edits)))
    }

    @Test fun billAndDeadlineNoticesGoUpUnparsed() {
        val at = OffsetDateTime.parse("2026-12-01T09:00:00+05:30")
        val p = CapturePolicy()
        val bill = p.capture(Source.SMS, "VM-BESCOM", "Dear Customer, bill of Rs 1,820 for A/c 1234567890 is due on 15-12-2026.", at, "b1")
        assertNotNull(bill)
        assertTrue(bill.event.textRedacted.contains("15-12-2026"), bill.event.textRedacted)
        assertTrue(bill.event.textRedacted.contains("XX7890"))
        assertNotNull(p.capture(Source.SMS, "VM-LICIND", "LIC: Premium due for Policy XX5521 Rs 12,450. Pay by 14/02/2027.", at, "b2"))
        // Offers, and card dues (the card-notice rule's), are not bill notices.
        assertNull(p.capture(Source.SMS, "VM-AIRTEL", "Get 5G now at Rs 299 only!", at, "b3"))
        assertTrue(!p.looksLikeNotice("Credit card XX4417 bill: min due Rs 600, due date 15/12/2026"))
    }

    @Test fun healthClaimUpdatesGoUpUnparsed() {
        val at = OffsetDateTime.parse("2026-12-01T09:00:00+05:30")
        val p = CapturePolicy()
        assertNotNull(p.capture(Source.SMS, "VM-STARHL", "Your claim no. CLI/2026/481122 for patient R Shah has been approved for Rs 41,200. Star Health Insurance", at, "c1"))
        assertNotNull(p.capture(Source.SMS, "TM-MEDIAS", "Cashless pre-auth request at City Hospital is under process. Medi Assist TPA", at, "c2"))
        assertNull(p.capture(Source.SMS, "VM-SHOPPY", "Claim your cashback of Rs 500 on health products now!", at, "c3"))
    }
}
