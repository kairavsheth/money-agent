package money.agent.core

import money.agent.core.api.ApiClient
import money.agent.core.api.BackfillReport
import money.agent.core.api.Signer
import money.agent.core.api.SmsBackfill
import money.agent.core.api.Transport
import kotlin.test.Test
import kotlin.test.assertEquals

class BackfillTest {
    private class Canned(val body: String) : Transport {
        var url = ""; var sent: ByteArray? = null
        override fun send(method: String, url: String, headers: Map<String, String>, body: ByteArray?): Pair<Int, ByteArray> {
            this.url = url; sent = body
            return 200 to this.body.toByteArray()
        }
    }

    @Test fun readsStatus() {
        val t = Canned(
            """{"run":{"id":3,"since":"2026-06-01","requested_by":2,"created_at":"2026-12-06T18:00:00Z"},
            "mailboxes":[{"id":1,"address":"k@gmail.example","state":"reading","listed":900,"queued":120}],
            "splitwise":[{"member_id":2,"member":"Kairav","state":"done"}],
            "phones":[{"device_id":5,"label":"Pixel","member":"Kairav","state":"waiting","scanned":0,"captured":0}],
            "done":false,"extra":"ignored"}""",
        )
        val api = ApiClient("https://x.example", t).apply { credentials = ApiClient.Credentials(5, Signer { ByteArray(1) }) }
        val s = api.backfill()
        assertEquals(3L, s.run?.id)
        assertEquals("2026-06-01", s.run?.since)
        assertEquals(120, s.mailboxes.single().queued)
        assertEquals("done", s.splitwise.single().state)
        assertEquals("waiting", s.phones.single().state)
    }

    @Test fun reportsProgress() {
        val t = Canned("""{"ok":true}""")
        val api = ApiClient("https://x.example", t).apply { credentials = ApiClient.Credentials(5, Signer { ByteArray(1) }) }
        api.reportBackfill(3, BackfillReport(scanned = 400, captured = 37, done = true))
        assertEquals("https://x.example/backfill/3/device", t.url)
        assertEquals("""{"scanned":400,"captured":37,"oldest":null,"note":null,"done":true}""", String(t.sent!!))
    }

    @Test fun usesTheSameTimeAsALiveCapture() {
        // A live SMS is captured at the PDU's service-centre time (date_sent); without one, at date.
        assertEquals(1_000L, SmsBackfill.timestamp(dateSent = 1_000L, date = 5_000L))
        assertEquals(5_000L, SmsBackfill.timestamp(dateSent = 0L, date = 5_000L))
        val live = CapturePolicy.clientId(Source.SMS, "VM-HDFCBK", "Rs 10 debited", 1_000L)
        val back = CapturePolicy.clientId(Source.SMS, "VM-HDFCBK", "Rs 10 debited", SmsBackfill.timestamp(1_000L, 5_000L))
        assertEquals(live, back)
    }
}
