package money.agent.core

import money.agent.core.api.ApiClient
import money.agent.core.api.AskRequest
import money.agent.core.api.Signer
import money.agent.core.api.Transport
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertTrue

class AskTest {
    private class Fixed(val body: String) : Transport {
        var url = ""; var sent: ByteArray? = null
        override fun send(method: String, url: String, headers: Map<String, String>, body: ByteArray?): Pair<Int, ByteArray> {
            this.url = url; sent = body
            return 200 to this.body.toByteArray()
        }
    }

    private fun client(t: Transport) =
        ApiClient("https://x.example", t, nowSeconds = { 9 }).apply { credentials = ApiClient.Credentials(1, Signer { ByteArray(1) }) }

    @Test fun decodesAnAnswerWithItsCitations() {
        val t = Fixed("""{"conversation_id":7,"answer":"₹450 at Swiggy","entry_ids":[5],"follow_ups":["And last month?"],
            "entries":[{"key":"r1","entry_id":5,"date":"2026-12-03","narration":"Swiggy","amount_paise":-45000,"kind":"spend","sources":["sms"]}]}""")
        val a = client(t).ask(AskRequest("how much on swiggy?", conversationId = 3, deep = true))
        assertEquals("https://x.example/ask", t.url)
        assertTrue(String(t.sent!!).contains("\"deep\":true"))
        assertEquals(7L, a.conversationId)
        assertEquals(listOf("sms"), a.entries[0].sources)
        assertEquals("And last month?", a.followUps[0])
    }

    @Test fun decodesTheWeeklyReview() {
        val w = client(Fixed("""{"from":"2026-12-01","to":"2026-12-07","spent_paise":45000,"prev_spent_paise":30000,"income_paise":0,"payments":1,
            "categories":[{"name":"Food","paise":45000,"prev_paise":30000}],"biggest":[],
            "due":[{"kind":"refund","title":"Flipkart refund","due_on":"2026-12-10","amount_paise":99900,"who":"","overdue":false,"incoming":true}],
            "summary":{"card_id":3,"title":"Your week","body":"Calm week.","entry_ids":[],"entries":[],"at":"2026-12-07T12:30:00Z"}}""")).weekReview()
        assertEquals(30000L, w.categories[0].prevPaise)
        assertTrue(w.due[0].incoming)
        assertEquals("Calm week.", w.summary?.body)
    }
}
