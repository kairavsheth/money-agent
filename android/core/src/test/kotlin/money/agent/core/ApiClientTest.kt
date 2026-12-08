package money.agent.core

import money.agent.core.api.Answer
import money.agent.core.api.ApiClient
import money.agent.core.api.ApiException
import money.agent.core.api.Signer
import money.agent.core.api.Signing
import money.agent.core.api.Transport
import java.util.Base64
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class ApiClientTest {
    private class Recorder(val code: Int, val body: String) : Transport {
        var method = ""; var url = ""; var headers = emptyMap<String, String>(); var sent: ByteArray? = null
        override fun send(method: String, url: String, headers: Map<String, String>, body: ByteArray?): Pair<Int, ByteArray> {
            this.method = method; this.url = url; this.headers = headers; sent = body
            return code to this.body.toByteArray()
        }
    }

    @Test fun signsExactlyWhatItSends() {
        val t = Recorder(200, """{"proposal_id":31,"status":"confirmed","entry_id":88}""")
        var signed = ""
        val api = ApiClient("https://x.example/", t, nowSeconds = { 1733200000 })
        api.credentials = ApiClient.Credentials(7, Signer { signed = String(it); byteArrayOf(1, 2, 3) })
        val r = api.answer(Answer(31, Answer.CONFIRM))
        assertEquals(88L, r.entryId)
        assertEquals("https://x.example/answers", t.url)
        assertEquals("7", t.headers["X-Device-Id"])
        assertEquals("1733200000", t.headers["X-Timestamp"])
        assertEquals(Base64.getEncoder().encodeToString(byteArrayOf(1, 2, 3)), t.headers["X-Signature"])
        assertEquals(Signing.signingString("POST", "/answers", 1733200000, t.sent!!), signed)
        assertEquals("""{"proposal_id":31,"action":"confirm","category":null,"note":null,"spent_for":null,"spent_for_member_id":null,"spent_by_member_id":null,"context_id":null,"split_with":null,"split_group_id":null,"split_shares":null}""", String(t.sent!!))
    }

    @Test fun getSignsPathWithQueryAndEmptyBody() {
        val t = Recorder(200, """{"proposals":[]}""")
        var signed = ""
        val api = ApiClient("https://x.example", t, nowSeconds = { 5 })
        api.credentials = ApiClient.Credentials(1, Signer { signed = String(it); ByteArray(1) })
        api.pendingProposals()
        assertEquals(Signing.signingString("GET", "/proposals?status=pending", 5, ByteArray(0)), signed)
        assertEquals(null, t.sent)
    }

    @Test fun errorsCarryStatus() {
        val api = ApiClient("https://x.example", Recorder(409, """{"error":"answered"}"""))
        api.credentials = ApiClient.Credentials(1, Signer { ByteArray(1) })
        val e = assertFailsWith<ApiException> { api.answer(Answer(1, Answer.CONFIRM)) }
        assertTrue(e.conflict); assertFalse(e.retryable)
        val e5 = assertFailsWith<ApiException> {
            ApiClient("https://x.example", Recorder(503, "")).apply { credentials = ApiClient.Credentials(1, Signer { ByteArray(1) }) }.categories()
        }
        assertTrue(e5.retryable)
    }

    @Test fun batchLimit() {
        val api = ApiClient("https://x.example", Recorder(200, """{"results":[]}"""))
        api.credentials = ApiClient.Credentials(1, Signer { ByteArray(1) })
        assertFailsWith<IllegalArgumentException> { api.postEvents(emptyList()) }
    }
}
