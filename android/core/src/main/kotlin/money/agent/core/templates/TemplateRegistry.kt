package money.agent.core.templates

import money.agent.core.ParsedTxn
import money.agent.core.Source
import java.time.OffsetDateTime

/** All sender templates the phone knows, tried in order; the first that parses wins. */
class TemplateRegistry(val templates: List<SenderTemplate>) {
    init {
        val dupes = templates.groupBy { it.id }.filter { it.value.size > 1 }.keys
        require(dupes.isEmpty()) { "duplicate template ids: $dupes" }
    }

    private val smsSenders = templates.filter { it.source == Source.SMS }.flatMap { it.senders }.toSet()
    val notificationPackages = templates.filter { it.source == Source.NOTIFICATION }.flatMap { it.senders }.toSet()

    fun knowsSender(source: Source, sender: String): Boolean = when (source) {
        Source.SMS -> SenderIds.normalise(source, sender) in smsSenders
        Source.NOTIFICATION -> sender in notificationPackages
    }

    fun parse(source: Source, sender: String, text: String, receivedAt: OffsetDateTime): ParsedTxn? =
        templates.asSequence()
            .filter { it.matchesSender(source, sender) }
            .firstNotNullOfOrNull { it.parse(text, receivedAt) }

    companion object {
        val DEFAULT = TemplateRegistry(BankTemplates.all + AppTemplates.all)
    }
}
