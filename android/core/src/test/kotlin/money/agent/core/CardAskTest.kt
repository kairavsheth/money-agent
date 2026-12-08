package money.agent.core

import money.agent.core.api.Answer
import money.agent.core.api.ApiJson
import money.agent.core.api.CardAsk
import money.agent.core.api.CardTxn
import money.agent.core.api.SpentFor
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull

class CardAskTest {
    private val json = """{"proposal_id":7,"status":"pending","amount_paise":41200,"direction":"debit","merchant":"SWIGGY",
        "category":"Expenses:Food:Delivery","guessed":true,"question":"Who was it for?",
        "ask":{"slots":["category","for","split"],"filled":{},"question":"Which was it?","p1":0.7,
          "chips":[{"label":"Delivery","fills":{"category":"Expenses:Food:Delivery","for":"me"},"p":0.7,"primary":true},
                   {"label":"Delivery · split in Flat","fills":{"category":"Expenses:Food:Delivery","for":"shared","split":"group:12"},"p":0.3}],
          "steps":[{"slot":"category","question":"What was it?","chips":[{"label":"Food · Delivery","fills":{"category":"Expenses:Food:Delivery"}}],"search":true},
                   {"slot":"for","question":"Who was it for?","when":{"category":"Expenses:Food:Groceries"},"sure":true,"chips":[{"label":"Household","fills":{"for":"family"}}]},
                   {"slot":"for","question":"Who was it for?","chips":[{"label":"Just me","fills":{"for":"me"}}]},
                   {"slot":"split","question":"Split with who?","when":{"for":"shared"},"multi":true,"chips":[]}]}}"""

    @Test
    fun walksStepsAndFiles() {
        val t = ApiJson.decodeFromString(CardTxn.serializer(), json)
        val ask = t.ask!!
        // A whole answer leaves nothing to ask.
        val (f1, s1) = ask.next(ask.chips[1].fills)
        assertNull(s1)
        val a = t.answerFor(f1)
        assertEquals(Answer.CONFIRM, a.action)
        assertEquals(SpentFor.SHARED, a.spentFor)
        assertEquals(12L, a.splitGroupId)
        assertNull(a.contextId)
        // "Something else": the category first; groceries is surely for the household; dining asks who.
        assertEquals(CardAsk.CATEGORY, ask.next(emptyMap()).second?.slot)
        val (f2, s2) = ask.next(mapOf(CardAsk.CATEGORY to "Expenses:Food:Groceries"))
        assertNull(s2)
        assertEquals("family", f2[CardAsk.FOR])
        assertEquals(CardAsk.FOR, ask.next(mapOf(CardAsk.CATEGORY to "Expenses:Food:Dining")).second?.slot)
        val (f3, s3) = ask.next(mapOf(CardAsk.CATEGORY to "Expenses:Food:Dining", CardAsk.FOR to "shared"))
        assertEquals(CardAsk.SPLIT, s3?.slot)
        val b = t.answerFor(f3 + (CardAsk.SPLIT to "person:Rohan|person:Priya"))
        assertEquals(Answer.CHANGE, b.action)
        assertEquals(listOf("Rohan", "Priya"), b.splitWith)
        // Uneven, by amount: the shares go with the answer.
        val c = t.answerFor(f3 + mapOf(CardAsk.SPLIT to "person:Rohan", CardAsk.SHARES to "me:11200|Rohan:30000"))
        assertEquals(mapOf("me" to 11200L, "Rohan" to 30000L), c.splitShares)
    }
}
