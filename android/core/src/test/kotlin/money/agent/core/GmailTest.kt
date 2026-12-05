package money.agent.core

import money.agent.core.api.ApiClient
import money.agent.core.api.GmailLinkRequest
import money.agent.core.api.MailAlias
import money.agent.core.api.MailboxUpdate
import money.agent.core.api.Signer
import money.agent.core.api.Transport
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull
import kotlin.test.assertTrue

class GmailTest {
    @Test fun mailboxCalls() {
        val seen = mutableListOf<String>()
        val replies = ArrayDeque(listOf(
            """{"configured": true, "mailboxes": [{"id": 3, "address": "family@x.example", "label": "Family", "shared": true,
               "linked_by": 1, "status": "expired", "reason": "google refused the grant",
               "aliases": [{"address": "dad.bank@x.example", "member_id": 2}]}]}""",
            """{"url": "https://accounts.google.example/o/oauth2/v2/auth?state=s"}""",
            """{"id": 3, "address": "family@x.example", "label": "Banking", "shared": true, "status": "active", "aliases": []}""",
            """{"id": 7, "pattern": "news.example", "action": "never"}""",
            """{"deleted": true}""",
        ))
        val t = Transport { method, url, _, body ->
            seen += "$method $url ${body?.toString(Charsets.UTF_8) ?: ""}"
            200 to replies.removeFirst().toByteArray()
        }
        val api = ApiClient("https://x.example", t, nowSeconds = { 9 })
        api.credentials = ApiClient.Credentials(1, Signer { ByteArray(1) })

        val mbs = api.mailboxes()
        assertTrue(mbs.configured)
        val mb = mbs.mailboxes.single()
        assertTrue(mb.shared)
        assertNull(mb.memberId)
        assertEquals("expired", mb.status)
        assertEquals(2L, mb.aliases.single().memberId)

        assertTrue(api.startGmailLink(GmailLinkRequest(connectionId = 3)).url.contains("state=s"))
        assertEquals("Banking", api.updateMailbox(3, MailboxUpdate(label = "Banking", aliases = listOf(MailAlias("a@x.example", 1)))).label)
        assertEquals(7L, api.putSenderRule("news.example", "never").id)
        api.deleteSenderRule(7)

        assertEquals("GET https://x.example/gmail/mailboxes ", seen[0])
        assertTrue(seen[1].startsWith("POST https://x.example/gmail/link {\"connection_id\":3"))
        assertTrue(seen[2].startsWith("PUT https://x.example/gmail/mailboxes/3 {\"label\":\"Banking\""))
        assertEquals("PUT https://x.example/email/senders {\"pattern\":\"news.example\",\"action\":\"never\"}", seen[3])
        assertEquals("DELETE https://x.example/email/senders/7 ", seen[4])
    }
}
