package money.agent.core

import money.agent.core.api.Answer
import money.agent.core.api.ApiJson
import money.agent.core.api.Home
import money.agent.core.api.SpentFor
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull

class CardTxnTest {
    private val json = """{"glance":[],"cards":[{"id":"p:2","kind":"new_spend","tag":"New spend","title":"₹450 at SWIGGY","at":"2026-12-04T12:00:00Z",
        "actions":[],"blocks":[{"type":"payment","proposal_id":2,"txn":{"proposal_id":2,"status":"pending","amount_paise":45000,"direction":"debit","merchant":"SWIGGY",
        "account":"HDFC card ··4250","via":"SMS","category":"Expenses:Food:Delivery","category_label":"Food · Delivery","guessed":true,
        "for":"me","question":"Who was it for?","category_options":[{"key":"Expenses:Food:Delivery","label":"Food · Delivery"}],
        "for_options":[{"key":"me","label":"Just me"},{"key":"family","label":"Household"},{"key":"member:6","label":"For Mom"}],
        "contexts":[{"key":"4","label":"Goa trip"}],"editable":true}}]},
        {"id":"i:3","kind":"registry_prompt","tag":"New card","title":"Is it yours?","actions":[{"label":"Rename or edit","type":"edit_account","account_id":12}],
        "reply":{"method":"POST","path":"/accounts/12/reply","placeholder":"Dad's?"}}]}"""

    @Test
    fun decodesAndAnswers() {
        val home = ApiJson.decodeFromString(Home.serializer(), json)
        val t = home.cards[0].txn!!
        assertEquals("HDFC card ··4250", t.account)
        assertEquals(12L, home.cards[1].accountId)
        assertEquals("/accounts/12/reply", home.cards[1].reply?.path)
        assertEquals(true, ApiJson.decodeFromString(money.agent.core.api.CardReply.serializer(), """{"answer":"₹4,200 on food"}""").finished)
        assertEquals(false, ApiJson.decodeFromString(money.agent.core.api.CardReply.serializer(), """{"filed":false,"question":"What was it?"}""").finished)

        // Keeping the guess confirms it, with who it was for.
        val a = t.answer(null, "family", null)
        assertEquals(Answer.CONFIRM, a.action)
        assertNull(a.category)
        assertEquals(SpentFor.FAMILY, a.spentFor)

        // Another category is a change; for another member names them; a plan is carried.
        val b = t.answer("Expenses:Food:Dining", "member:6", 4)
        assertEquals(Answer.CHANGE, b.action)
        assertEquals("Expenses:Food:Dining", b.category)
        assertEquals(SpentFor.MEMBER, b.spentFor)
        assertEquals(6L, b.spentForMemberId)
        assertEquals(4L, b.contextId)

        val c = t.answer(null, "me", null)
        assertEquals(SpentFor.MEMBER, c.spentFor)
        assertNull(c.spentForMemberId)
    }
}
