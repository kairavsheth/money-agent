package money.agent.core

import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.put
import money.agent.core.api.ApiClient
import money.agent.core.api.CardAction
import money.agent.core.api.Signer
import money.agent.core.api.Signing
import money.agent.core.api.Transport
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith

class HomeTest {
    private class Fixed(val body: String) : Transport {
        var method = ""; var url = ""; var sent: ByteArray? = null; var headers = emptyMap<String, String>()
        override fun send(method: String, url: String, headers: Map<String, String>, body: ByteArray?): Pair<Int, ByteArray> {
            this.method = method; this.url = url; sent = body; this.headers = headers
            return 200 to this.body.toByteArray()
        }
    }

    private fun client(t: Transport, signed: (String) -> Unit = {}) =
        ApiClient("https://x.example", t, nowSeconds = { 9 }).apply { credentials = ApiClient.Credentials(1, Signer { signed(String(it)); ByteArray(1) }) }

    @Test fun decodesTheServersHome() {
        val json = """{"glance":[{"key":"month","label":"December spent","value_paise":4821000,"note":"12 payments"},
            {"key":"context","label":"Goa trip","value_paise":1840000,"budget_paise":2500000,"context_id":4,"note":"74% spent"}],
          "cards":[{"id":"p:2","kind":"new_spend","tag":"New spend","title":"₹1,240 at Swiggy","why":"Due in 3 days","fixed":true,"blocks":[{"type":"text","text":"Looks like Food"},
              {"type":"countdown","label":"Due","date":"2026-12-12"},{"type":"amounts","items":[{"label":"Total due","paise":4500000}]},{"type":"hologram"}],"at":"2026-12-04T12:00:00Z",
            "actions":[{"label":"Looks right","primary":true,"type":"call","method":"POST","path":"/answers","body":{"proposal_id":2,"action":"confirm"},"done":"Filed","clears":true},
                       {"label":"Change","type":"change","proposal_id":2},
                       {"label":"Pay ₹2,150","type":"pay","vpa":"dad@okbank","payee":"Dad","amount_paise":215000,"note":"Settle up"}]}]}"""
        val h = client(Fixed(json)).home()
        assertEquals(2500000L, h.glance[1].budgetPaise)
        val a = h.cards[0].actions
        assertEquals(CardAction.CALL, a[0].type)
        assertEquals("confirm", (a[0].body as kotlinx.serialization.json.JsonObject)["action"].toString().trim('"'))
        assertEquals(2L, a[1].proposalId)
        assertEquals(215000L, a[2].amountPaise)
        val c = h.cards[0]
        assertEquals("Looks like Food", c.body)
        assertEquals("Due in 3 days", c.why)
        assertEquals(true, c.fixed)
        val ans = money.agent.core.api.ApiJson.decodeFromString(money.agent.core.api.AskAnswer.serializer(),
            """{"answer":"₹1,299 on food","blocks":[{"type":"compare","items":[{"label":"Food","paise":99976}]}]}""")
        assertEquals(99976L, ans.blocks[0].items[0].paise)
        assertEquals(null, c.txn)
        assertEquals(4500000L, c.blocks[2].items[0].paise)
        assertEquals(listOf(true, true, true, false), c.blocks.map { it.known })
        assertEquals("in 3 days", money.agent.core.api.Block.countdown(c.blocks[1].date!!, java.time.LocalDate.parse("2026-12-09")))
        assertEquals("yesterday", money.agent.core.api.Block.countdown("2026-12-08", java.time.LocalDate.parse("2026-12-09")))
    }

    @Test fun txnPageByEntryOrProposal() {
        val t = Fixed("""{"entry_id":9,"proposal_id":3,"blocks":[{"type":"share_bar","total_paise":100000,"label":"Rohan paid","items":[{"label":"You","paise":25000},{"label":"Rohan","paise":75000}]},{"type":"payment","entry_id":9,"proposal_id":3}]}""")
        val p = client(t).txnPage(9, null)
        assertEquals("https://x.example/txn/9/page", t.url)
        assertEquals(75000L, p.blocks[0].items[1].paise)
        assertEquals(null, p.amountPaise)
        val cake = money.agent.core.api.ApiJson.decodeFromString(money.agent.core.api.TxnPage.serializer(), """{"amount_paise":-73500,"name":"Cake","blocks":[{"type":"pick_payment","path":"/splitwise/items/13/match","items":[{"label":"UPI/BAKERY","paise":-73500,"entry_id":44}]}]}""")
        assertEquals(-73500L, cake.amountPaise)
        assertEquals(true, cake.blocks[0].known)
        assertEquals(44L, cake.blocks[0].items[0].entryId)
        client(t).txnPage(null, 3)
        assertEquals("https://x.example/proposals/3/page", t.url)
    }

    @Test fun timelineEncodesTheQuery() {
        val t = Fixed("""{"items":[{"key":"r1","entry_id":5,"date":"2026-12-03","narration":"Swiggy","category":"Food","amount_paise":-45000,"kind":"spend","contexts":["Goa trip"]}],"days":{"2026-12-03":45000},"next_cursor":"2026-12-03.5"}""")
        var signed = ""
        val tl = client(t) { signed = it }.timeline("goa trip", contextId = 4, kind = "split", cursor = "2026-12-05.12")
        assertEquals("https://x.example/timeline?q=goa%20trip&context_id=4&kind=split&cursor=2026-12-05.12", t.url)
        assertEquals(Signing.signingString("GET", "/timeline?q=goa%20trip&context_id=4&kind=split&cursor=2026-12-05.12", 9, ByteArray(0)), signed)
        assertEquals(-45000L, tl.items[0].amountPaise)
        assertEquals(45000L, tl.days["2026-12-03"])
        assertEquals("2026-12-03.5", tl.nextCursor)
    }

    @Test fun sendRunsACardsCall() {
        val t = Fixed("{}")
        var signed = ""
        client(t) { signed = it }.send("DELETE", "/contexts/4/tag", buildJsonObject { put("x", 1) })
        assertEquals("DELETE", t.method)
        assertEquals("""{"x":1}""", String(t.sent!!))
        assertEquals(Signing.signingString("DELETE", "/contexts/4/tag", 9, t.sent!!), signed)
        assertFailsWith<IllegalArgumentException> { client(t).send("POST", "https://evil.example/x", null) }
        assertFailsWith<IllegalArgumentException> { client(t).send("POST", "//evil.example/x", null) }
    }
}

class QuestionsTest {
    @Test fun tellsQuestionsFromSearches() {
        kotlin.test.assertTrue(looksLikeQuestion("how much this trip so far"))
        kotlin.test.assertTrue(looksLikeQuestion("food?"))
        kotlin.test.assertTrue(looksLikeQuestion("What did I spend on cabs this month"))
        kotlin.test.assertFalse(looksLikeQuestion("swiggy"))
        kotlin.test.assertFalse(looksLikeQuestion("goa trip"))
        kotlin.test.assertFalse(looksLikeQuestion("how"))
    }

    @Test fun splitPaymentShowsWhatLeftTheAccount() {
        val split = money.agent.core.api.TimelineRow("e1", 1, "2026-11-28", "CAS*Swiggy", kind = "spend", amountPaise = -54976,
            splitwisePaise = 164924, name = "Swiggy", paidByMePaise = 219900, mySharePaise = 54976, othersSharePaise = 164924, shareStatus = "final")
        assertEquals(money.agent.core.api.RowFigures(219900, "−", "yours ₹549.76", "spend", null), split.figures)
        val expected = split.copy(shareStatus = "expected", splitwisePaise = 0, mySharePaise = 110000)
        assertEquals("≈ yours ₹1,100", expected.figures.under)
        val theyPaid = money.agent.core.api.TimelineRow("e2", 2, "2026-11-28", "Splitwise: Blinkit", kind = "spend", amountPaise = -6250,
            mySharePaise = 6250, payer = money.agent.core.api.RowPayer("person", "Rohan", 25000))
        assertEquals(money.agent.core.api.RowFigures(6250, "", "yours", "neutral", "Rohan paid ₹250 · on Splitwise"), theyPaid.figures)
        val settle = money.agent.core.api.TimelineRow("e3", 3, "2026-11-28", "UPI", kind = "transfer", amountPaise = 50000,
            splitwisePaise = -50000, relation = "settle_up", person = "Rohan Mehta")
        assertEquals("Settled with Rohan Mehta · Transfer", settle.figures.line)
        assertEquals(50000, settle.figures.main)
        val plain = money.agent.core.api.TimelineRow("e4", 4, "2026-11-28", "RAZ*Swiggy", kind = "spend", amountPaise = -193700, paidByMePaise = 193700, mySharePaise = 193700)
        assertEquals(money.agent.core.api.RowFigures(193700, "−", null, "spend", null), plain.figures)
        // Kairav paid ₹735 for a cake on Splitwise, no bank payment matched yet: not a refund.
        val cake = money.agent.core.api.TimelineRow("e5", 5, "2026-12-01", "Splitwise: Cake", kind = "spend", amountPaise = -73500,
            paidByMePaise = 73500, mySharePaise = 7350, othersSharePaise = 66150, shareStatus = "final", relation = "unpaired")
        assertEquals(money.agent.core.api.RowFigures(73500, "−", "yours ₹73.50", "spend", "On Splitwise · payment not matched yet"), cake.figures)
    }
}

/** app 0.21.1 crashed on a split step whose chips the server sent as null. */
class NullListTest {
    @org.junit.Test fun nullChipsReadAsEmpty() {
        val s = money.agent.core.api.ApiJson.decodeFromString(
            money.agent.core.api.CardStep.serializer(),
            """{"slot":"split","question":"Split with who?","when":{"for":"shared"},"chips":null,"multi":true}""",
        )
        org.junit.Assert.assertTrue(s.chips.isEmpty())
        org.junit.Assert.assertTrue(s.multi)
    }
}
