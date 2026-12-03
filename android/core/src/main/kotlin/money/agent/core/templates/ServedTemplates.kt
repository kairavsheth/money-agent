package money.agent.core.templates

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import money.agent.core.AccountKind
import money.agent.core.Direction
import money.agent.core.Money
import money.agent.core.ParsedTxn
import java.util.Locale

/** One template the backend learned and serves at GET /templates (docs/api.md, Templates). */
@Serializable
data class ServedTemplate(
    val id: Long,
    @SerialName("sender_pattern") val senderPattern: String,
    @SerialName("doc_kind") val docKind: String? = null,
    val spec: Spec,
) {
    @Serializable
    data class Spec(
        val pattern: String,
        val direction: String,
        @SerialName("account_kind") val accountKind: String? = null,
    )
}

@Serializable
data class ServedTemplates(val templates: List<ServedTemplate> = emptyList())

/**
 * The backend's learned templates, applied after the bundled ones. Unlike bundled templates these
 * read the *redacted* text, exactly as the server does (`^\s*pattern\s*$`), so a template the
 * server drafted from what it was sent matches here too. A pattern that doesn't compile on the JVM
 * is skipped, never fatal.
 */
class ServedTemplateSet(served: List<ServedTemplate>) {
    private class Compiled(val t: ServedTemplate, val sender: Regex, val text: Regex, val direction: Direction, val kind: AccountKind?)

    private val compiled: List<Compiled> = served.mapNotNull { t ->
        runCatching {
            val dir = when (t.spec.direction) { "debit" -> Direction.DEBIT; "credit" -> Direction.CREDIT; else -> return@mapNotNull null }
            val kind = when (t.spec.accountKind) {
                "bank" -> AccountKind.BANK; "card" -> AccountKind.CARD; "upi" -> AccountKind.UPI; "wallet" -> AccountKind.WALLET
                else -> null
            }
            Compiled(t, Regex(t.senderPattern), Regex("""^\s*""" + t.spec.pattern + """\s*$"""), dir, kind)
        }.getOrNull()
    }

    val size: Int get() = compiled.size

    fun parse(sender: String, redactedText: String): ParsedTxn? {
        val s = sender.trim().uppercase(Locale.ENGLISH)
        for (c in compiled) {
            if (!c.sender.containsMatchIn(s)) continue
            val m = c.text.find(redactedText) ?: continue
            val g = m.groups as MatchNamedGroupCollection
            fun group(name: String): String? = try {
                g[name]?.value?.trim()?.takeIf { it.isNotEmpty() }
            } catch (_: IllegalArgumentException) {
                null
            }
            val amount = group("amount")?.let(Money::parseRupees)?.takeIf { it > 0 } ?: continue
            return ParsedTxn(
                amountPaise = amount,
                direction = c.direction,
                accountLast4 = group("last4")?.filter { it.isDigit() }?.takeIf { it.length >= 4 }?.takeLast(4),
                accountKind = c.kind,
                reference = group("ref"),
                counterparty = group("counterparty")?.let(SenderTemplate::cleanParty),
                vpa = group("vpa")?.lowercase(),
                template = c.t.id.toString(),
            )
        }
        return null
    }

    companion object {
        val EMPTY = ServedTemplateSet(emptyList())
    }
}
