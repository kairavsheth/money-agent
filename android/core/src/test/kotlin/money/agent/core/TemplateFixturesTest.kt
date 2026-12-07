package money.agent.core

import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import money.agent.core.templates.TemplateRegistry
import java.io.File
import java.time.OffsetDateTime
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue
import kotlin.test.fail

/**
 * Runs every synthetic fixture in resources/fixtures/ (one JSON file per bank or app) through the
 * capture pipeline. A fixture with `expect: null` must be captured unparsed (or, with
 * `captured: false`, ignored). Every template must have at least three positive fixtures.
 */
class TemplateFixturesTest {
    @Serializable
    data class Fixture(
        val name: String,
        val source: Source,
        val sender: String,
        val text: String,
        val received_at: String = "2026-12-02T13:05:11+05:30",
        val expect: ParsedTxn? = null,
        val captured: Boolean = true,
        val redacted: String? = null,
    )

    private val json = Json { ignoreUnknownKeys = false }

    private fun fixtures(): Map<String, List<Fixture>> {
        val dir = File(javaClass.classLoader.getResource("fixtures")!!.toURI())
        return dir.listFiles { f -> f.extension == "json" }!!.sortedBy { it.name }
            .associate { it.name to json.decodeFromString<List<Fixture>>(it.readText()) }
    }

    @Test fun everyFixture() {
        val policy = CapturePolicy()
        val failures = mutableListOf<String>()
        for ((file, list) in fixtures()) for (f in list) {
            val at = OffsetDateTime.parse(f.received_at)
            val got = policy.capture(f.source, f.sender, f.text, at, "c")
            val where = "$file / ${f.name}"
            if (!f.captured) {
                if (got != null) failures += "$where: should not be captured"
                continue
            }
            if (got == null) { failures += "$where: not captured"; continue }
            if (got.event.parsed != f.expect) failures += "$where:\n   got  ${got.event.parsed}\n   want ${f.expect}"
            if (f.redacted != null && got.event.textRedacted != f.redacted) failures += "$where: redacted ${got.event.textRedacted}"
            if (Regex("""\d{8,}""").containsMatchIn(got.event.textRedacted)) failures += "$where: long number survived redaction"
        }
        if (failures.isNotEmpty()) fail(failures.joinToString("\n"))
    }

    @Test fun everyTemplateHasThreeFixtures() {
        val counts = fixtures().values.flatten().mapNotNull { it.expect?.template }.groupingBy { it }.eachCount()
        val thin = TemplateRegistry.DEFAULT.templates.map { it.id }.filter { (counts[it] ?: 0) < 3 }
        assertTrue(thin.isEmpty(), "templates with fewer than 3 fixtures: $thin")
        val unknown = counts.keys - TemplateRegistry.DEFAULT.templates.map { it.id }.toSet()
        assertTrue(unknown.isEmpty(), "fixtures name unknown templates: $unknown")
    }

    @Test fun eventJsonMatchesContract() {
        val e = CapturePolicy().capture(
            Source.SMS, "VM-HDFCBK",
            "Sent Rs.450.00\nFrom HDFC Bank A/C *2210\nTo ZEPTO\nOn 02/12/26\nRef 403011111111",
            OffsetDateTime.parse("2026-12-02T13:05:11+05:30"), "sms-1",
        )!!.event
        val s = money.agent.core.api.ApiJson.encodeToString(CaptureEvent.serializer(), e)
        assertEquals(
            """{"client_id":"sms-1","source":"sms","sender":"VM-HDFCBK","text_redacted":"Sent Rs.450.00\nFrom HDFC Bank A/C *2210\nTo ZEPTO\nOn 02/12/26\nRef XX1111","received_at":"2026-12-02T13:05:11+05:30","place_id":null,"parsed":{"amount_paise":45000,"direction":"debit","account_last4":"2210","account_kind":"bank","reference":"403011111111","counterparty":"ZEPTO","vpa":null,"occurred_at":null,"template":"hdfc.upi.debit.v1"},"context_id":null,"location":null}""",
            s,
        )
        assertFalse(s.contains("403011111111\\n"))
    }
}
