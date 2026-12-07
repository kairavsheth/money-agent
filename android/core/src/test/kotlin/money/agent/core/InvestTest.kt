package money.agent.core

import money.agent.core.api.ApiJson
import money.agent.core.api.InvestOverview
import money.agent.core.api.RuleApproval
import money.agent.core.api.RuleCitation
import money.agent.core.api.TaxRules
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull
import kotlin.test.assertTrue

class InvestTest {
    @Test
    fun readsTheServersOverview() {
        val json = """{"fy":"2026-27","holdings":[{"instrument_id":3,"name":"Synthetic Fund","isin":"INF000A01AB1","pool":"folio 1",
            "units":"313.68","cost_paise":1686027,"price_paise":5744,"price_on":"2025-09-30","value_paise":1801778,"gain_paise":115751},
            {"instrument_id":4,"name":"No price","pool":"x","units":"1","cost_paise":100}],
            "cost_paise":1686127,"value_paise":1801778,"gain_paise":115751,"unpriced":1,"broker_cash":[],"guessed":[],
            "capital_gains":{"fy":"2026-27","sales":1,"complete":true,"buckets":[{"key":"k","term":"long","mode":"flat","rate":"0.125",
            "exemption":true,"gains_paise":10,"losses_paise":0,"net_paise":10,"set_off_paise":0,"exemption_paise":10,"taxable_paise":0,"tax_paise":0}],
            "blocked":[],"exemption_used_paise":10,"exemption_limit_paise":12500000,"total_tax_paise":0},
            "advance_tax":{"instalments":[{"due":"2026-12-15T00:00:00Z","cumulative_pct":75}],"next":{"due":"2026-12-15T00:00:00Z","cumulative_pct":75}},
            "rules":{"approved":12,"drafts":3,"can_approve":true},"previous_fy":"2025-26","previous_fy_sales":0}"""
        val o = ApiJson.decodeFromString(InvestOverview.serializer(), json)
        assertEquals(2, o.holdings.size)
        assertNull(o.holdings[1].valuePaise)
        assertEquals("0.125", o.gains.buckets.single().rate)
        assertEquals(75, o.advanceTax.next?.cumulativePct)
        assertTrue(o.rules.canApprove)
    }

    @Test
    fun readsDraftRulesAndWritesACitation() {
        val json = """{"drafts":[{"id":7,"rule_key":"tax.cess","description":"Cess","value":{"rate":0.04},"from":"2018-04-01",
            "source":{"kind":"manual","title":"Seed values"},"cited":false,"replaces":[],"alternatives":[],
            "golden":{"passed":1,"failed":[],"not_run":1},"impact":[{"fy":"2026-27","sales":2,"now_complete":false,"with_complete":false}]}],
            "can_approve":true}"""
        val r = ApiJson.decodeFromString(TaxRules.serializer(), json)
        assertEquals("tax.cess", r.drafts.single().key)
        assertEquals(1, r.drafts.single().golden.notRun)
        val body = ApiJson.encodeToString(RuleApproval.serializer(), RuleApproval(RuleCitation(title = "Act", ref = "s.1", passage = "the passage")))
        assertTrue(body.contains("\"passage\":\"the passage\"") && body.contains("\"kind\":\"act\""))
    }
}
