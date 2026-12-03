package money.agent.core

import money.agent.core.api.ApiJson
import money.agent.core.templates.ServedTemplateSet
import money.agent.core.templates.ServedTemplates
import java.time.OffsetDateTime
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull

class ServedTemplatesTest {
    // Shaped like the server's drafts (backend/parsers/template.go): the redacted text with the
    // parsed values turned into named groups.
    private val json = """
        {"templates": [
          {"id": 17, "sender_pattern": "^[A-Z]{2}-FEDBNK(?:-[A-Z])?$", "doc_kind": "upi",
           "spec": {"pattern": "Rs\\.(?<amount>[0-9][0-9,]*(?:\\.[0-9]{1,2})?) debited from A/c XX(?<last4>[0-9]{4}) to (?<vpa>[A-Za-z0-9._-]+@[A-Za-z0-9._-]+)\\. Ref XX[0-9]{4}\\.", "direction": "debit", "account_kind": "bank"}},
          {"id": 18, "sender_pattern": "^[A-Z]{2}-BADRE$", "spec": {"pattern": "(?<amount>[0-9]+", "direction": "debit"}},
          {"id": 19, "sender_pattern": "^[A-Z]{2}-IDFCFB(?:-[A-Z])?$",
           "spec": {"pattern": "INR (?<amount>[0-9][0-9,]*(?:\\.[0-9]{1,2})?) credited to your A/c (?<last4>[0-9]{4}) from (?<counterparty>.+?)\\.", "direction": "credit"}}
        ]}
    """.trimIndent()

    private val set = ServedTemplateSet(ApiJson.decodeFromString(ServedTemplates.serializer(), json).templates)

    @Test fun badPatternIsSkipped() = assertEquals(2, set.size)

    @Test fun matchesRedactedTextLikeTheServer() {
        val p = set.parse("vm-fedbnk", "  Rs.1,250.50 debited from A/c XX2210 to shop@okicici. Ref XX5678.\n")!!
        assertEquals(125050, p.amountPaise)
        assertEquals(Direction.DEBIT, p.direction)
        assertEquals("2210", p.accountLast4)
        assertEquals("shop@okicici", p.vpa)
        assertEquals(AccountKind.BANK, p.accountKind)
        assertEquals("17", p.template)
    }

    @Test fun anchoredAndSenderBound() {
        assertNull(set.parse("VM-FEDBNK", "Hi! Rs.10 debited from A/c XX2210 to a@b. Ref XX5678."))
        assertNull(set.parse("VM-OTHER", "Rs.10 debited from A/c XX2210 to a@b. Ref XX5678."))
    }

    @Test fun usedByCapturePolicyAfterBundled() {
        val policy = CapturePolicy().apply { served = set }
        val at = OffsetDateTime.parse("2026-12-02T13:05:11+05:30")
        val c = policy.capture(Source.SMS, "AX-IDFCFB-S", "INR 5,000 credited to your A/c 1234 from ACME LTD.", at, "x")!!
        assertEquals("19", c.event.parsed?.template)
        assertEquals("ACME LTD", c.event.parsed?.counterparty)
        // A bundled template still wins for a sender it knows.
        val h = policy.capture(Source.SMS, "VM-HDFCBK", "Sent Rs.60\nFrom HDFC Bank A/C *7781\nTo X\nOn 02/12/26\nRef 433500001234", at, "y")!!
        assertEquals("hdfc.upi.debit.v1", h.event.parsed?.template)
    }

    @Test fun autoPostedIsSilent() {
        val d = ParsedTxn(100, Direction.DEBIT, template = "t")
        assertEquals(NudgeStyle.SILENT, NudgePolicy.style(d, duplicate = false, quiet = false, autoPosted = true))
    }
}
