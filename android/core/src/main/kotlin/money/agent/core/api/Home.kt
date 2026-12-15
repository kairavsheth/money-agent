package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonElement
import money.agent.core.Money

/** GET /home: the one screen. The server decides the cards and their buttons; the phone draws them. */
@Serializable
data class Home(
    val glance: List<Glance> = emptyList(),
    val cards: List<HomeCard> = emptyList(),
)

@Serializable
data class Glance(
    /** month | context | people */
    val key: String,
    val label: String,
    @SerialName("value_paise") val valuePaise: Long = 0,
    @SerialName("budget_paise") val budgetPaise: Long? = null,
    @SerialName("context_id") val contextId: Long? = null,
    val note: String? = null,
)

@Serializable
data class HomeCard(
    /** Stable across refreshes, so a card hidden on the phone stays hidden. */
    val id: String,
    val kind: String = "",
    val tag: String = "",
    val title: String,
    val at: String? = null,
    /** What the card is drawn from, in order (see [Block]). */
    val blocks: List<Block> = emptyList(),
    val actions: List<CardAction> = emptyList(),
    /** The card also takes an answer in words: {"text": "..."} goes to [CardReplyTarget.path]. */
    val reply: CardReplyTarget? = null,
    /** Why the card sits where it does (the server's ranker), for "Why this card?". */
    val why: String? = null,
    /** A safety or deadline card: it can't be muted, only snoozed to a day. */
    val fixed: Boolean = false,
) {
    /** The payment on a transaction card (its payment block). */
    val txn: CardTxn? get() = blocks.firstOrNull { it.type == Block.PAYMENT }?.txn

    /** The card's text blocks, for places that show it as one line. */
    val body: String? get() = blocks.filter { it.type == Block.TEXT }.mapNotNull { it.text }.joinToString("\n").ifBlank { null }

    /** The registry account an account card is about (from its edit action). */
    val accountId: Long? get() = actions.firstOrNull { it.type == CardAction.EDIT_ACCOUNT && (it.accountId ?: 0) > 0 }?.accountId
}

/** A choice on a card: [key] goes back to the server, [label] is what the member reads. */
@Serializable
data class CardOption(val key: String, val label: String)

/** A payment as a card shows it. Tapping an option answers it; anything else is said in words. */
@Serializable
data class CardTxn(
    @SerialName("proposal_id") val proposalId: Long,
    val status: String = "pending",
    @SerialName("amount_paise") val amountPaise: Long,
    val direction: String = "debit",
    val merchant: String = "",
    val account: String = "",
    val via: String = "",
    val at: String? = null,
    val category: String? = null,
    @SerialName("category_label") val categoryLabel: String? = null,
    val guessed: Boolean = false,
    /** Filed as money moved between the household's own accounts (card bill, self-transfer): no sign. */
    val transfer: Boolean = false,
    val note: String? = null,
    /** me | family | shared | member:<id> */
    val `for`: String? = null,
    @SerialName("context_id") val contextId: Long? = null,
    @SerialName("split_with") val splitWith: List<String> = emptyList(),
    @SerialName("split_group_id") val splitGroupId: Long? = null,
    @SerialName("split_group") val splitGroup: String? = null,
    /** An uneven split: name → paise ("me": the member's own share). */
    @SerialName("split_shares") val splitShares: Map<String, Long> = emptyMap(),
    /** Answers to "Split with who?": "group:<id>" (the member's Splitwise groups) and "person:<name>". */
    @SerialName("split_options") val splitOptions: List<CardOption> = emptyList(),
    val question: String = "",
    @SerialName("category_options") val categoryOptions: List<CardOption> = emptyList(),
    @SerialName("for_options") val forOptions: List<CardOption> = emptyList(),
    val contexts: List<CardOption> = emptyList(),
    val editable: Boolean = true,
    /** Kinds of source behind it ([SourceKind]), drawn as small icons. */
    val sources: List<String> = emptyList(),
    val place: String? = null,
    /** How the card asks (server 0.14+): likely whole answers, then one question at a time. */
    val ask: CardAsk? = null,
) {
    val isSpend: Boolean get() = direction == "debit"

    /** The answer that files the card's [fills] (slot → value, see [CardAsk]). */
    fun answerFor(fills: Map<String, String>, note: String? = null): Answer {
        val split = fills[CardAsk.SPLIT].orEmpty().split("|").filter { it.isNotBlank() }
        val group = split.firstOrNull { it.startsWith("group:") }?.removePrefix("group:")?.toLongOrNull()
        val people = split.filter { it.startsWith("person:") }.map { it.removePrefix("person:") }
        val forKey = fills[CardAsk.FOR]
        val ctx = when (val v = fills[CardAsk.CONTEXT]) {
            null -> null
            "none" -> if (contextId != null) 0L else null
            else -> v.toLongOrNull()
        }
        val base = answer(fills[CardAsk.CATEGORY], forKey, ctx, note,
            splitWith = people.takeIf { forKey == "shared" },
            splitGroupId = if (forKey == "shared") group ?: if (splitGroupId != null) 0L else null else null)
        // "shares": an uneven split, "me:12000|Rohan:30000" (paise).
        val shares = fills[CardAsk.SHARES]?.split("|")?.mapNotNull { part ->
            val i = part.lastIndexOf(':')
            if (i <= 0) null else part.substring(i + 1).toLongOrNull()?.let { part.substring(0, i) to it }
        }?.toMap()?.takeIf { it.isNotEmpty() && forKey == "shared" }
        // Leaving the plan untouched when the card never asked about it.
        return (if (fills[CardAsk.CONTEXT] == null) base.copy(contextId = null) else base).copy(splitShares = shares)
    }
    val filed: Boolean get() = status == "confirmed" || status == "edited" || status == "auto_posted"

    /** The answer that files it as [category] for [forKey] (me | family | shared | member:<id>). */
    fun answer(
        category: String?,
        forKey: String?,
        contextId: Long?,
        note: String? = null,
        splitWith: List<String>? = null,
        splitGroupId: Long? = null,
    ): Answer {
        val (spentFor, member) = when {
            forKey == null || !isSpend -> null to null
            forKey == "me" -> SpentFor.MEMBER to null
            forKey.startsWith("member:") -> SpentFor.MEMBER to forKey.removePrefix("member:").toLongOrNull()
            else -> forKey to null
        }
        val chosen = category ?: this.category
        val keep = chosen != null && chosen == this.category
        return Answer(
            proposalId = proposalId,
            // Keeping what's there confirms it (the guess, the auto-post or what was filed before).
            action = if (keep) Answer.CONFIRM else Answer.CHANGE,
            category = if (keep) null else chosen,
            note = note,
            spentFor = spentFor,
            spentForMemberId = member,
            contextId = contextId ?: if (this.contextId != null) 0L else null,
            splitWith = splitWith?.takeIf { it.isNotEmpty() },
            splitGroupId = splitGroupId,
        )
    }
}

/** One tap on a card: everything in [fills] is answered at once ("Groceries · Household"). */
@Serializable
data class CardChip(
    val label: String,
    val fills: Map<String, String> = emptyMap(),
    val p: Double = 0.0,
    val primary: Boolean = false,
    /** A Splitwise group's other members, so some can be left out of the split. */
    val people: List<String> = emptyList(),
)

/** One question of a card, for one slot. */
@Serializable
data class CardStep(
    val slot: String,
    val question: String = "",
    /** Asked only when the answers so far have these values (split only when for = shared). */
    val `when`: Map<String, String> = emptyMap(),
    val chips: List<CardChip> = emptyList(),
    /** The rest of the choices, behind "Other…". */
    val more: List<CardChip> = emptyList(),
    /** The history is sure of chips[0]: it is filled without asking, and shown so it can be changed. */
    val sure: Boolean = false,
    /** Several can be picked (people to split with), then Done. */
    val multi: Boolean = false,
    /** Offer a search of every category. */
    val search: Boolean = false,
)

/**
 * How a payment card asks: [chips] are likely whole answers; whatever a tap leaves open is asked by
 * [steps], one at a time, in [slots] order. Slot values: category (a category name), for (me |
 * family | shared | member:<id>), split ("group:<id>" or "person:<name>" keys joined by "|"),
 * context (a plan id, or "none").
 */
@Serializable
data class CardAsk(
    val slots: List<String> = emptyList(),
    val filled: Map<String, String> = emptyMap(),
    val question: String = "",
    val chips: List<CardChip> = emptyList(),
    val steps: List<CardStep> = emptyList(),
    val p1: Double = 0.0,
    /** A line about the person on the other side ("Ravi owes you ₹5,000 from loans"). */
    val note: String? = null,
) {
    /** The answers with every sure step filled on the way, and the next question (null: file it). */
    fun next(fills: Map<String, String>): Pair<Map<String, String>, CardStep?> {
        val out = fills.filterValues { it.isNotEmpty() }.toMutableMap()
        for (slot in slots) {
            if (!out[slot].isNullOrEmpty()) continue
            val step = steps.firstOrNull { s -> s.slot == slot && s.`when`.all { (k, v) -> out[k] == v } } ?: continue
            if (step.sure && step.chips.isNotEmpty()) {
                out.putAll(step.chips[0].fills)
                continue
            }
            return out to step
        }
        return out to null
    }

    companion object {
        const val CATEGORY = "category"
        const val FOR = "for"
        const val SPLIT = "split"
        const val CONTEXT = "context"
        /** Not a slot: an uneven split's shares, set with the split. */
        const val SHARES = "shares"
    }
}

@Serializable
data class ReplyWithFills(val text: String, val fills: Map<String, String>)

@Serializable
data class CardReplyTarget(
    val method: String = "POST",
    val path: String,
    val placeholder: String? = null,
    /** The answer is a password: hide what is typed, no voice input. */
    val secret: Boolean = false,
    /** Label of an unticked "remember" box under the reply; ticked, the reply carries remember = true. */
    val remember: String? = null,
)

/** What the server made of a reply in words: done or answer is shown; question is asked on the card. */
@Serializable
data class CardReply(
    val filed: Boolean = false,
    val done: String? = null,
    val question: String? = null,
    val answer: String? = null,
    /** With fills sent: the answers so far (words included) and the card's next question. */
    val fills: Map<String, String>? = null,
    val next: CardStep? = null,
) {
    /** The card has nothing more to ask. */
    val finished: Boolean get() = filed || done != null || (answer != null && question == null)
}

@Serializable
data class ReplyText(val text: String)

@Serializable
data class ReplyRemember(val text: String, val remember: Boolean)

@Serializable
data class CardAction(
    val label: String,
    val primary: Boolean = false,
    val type: String,
    val method: String? = null,
    val path: String? = null,
    val body: JsonElement? = null,
    @SerialName("proposal_id") val proposalId: Long? = null,
    val vpa: String? = null,
    val payee: String? = null,
    @SerialName("amount_paise") val amountPaise: Long? = null,
    val note: String? = null,
    val text: String? = null,
    val hours: Int? = null,
    @SerialName("account_id") val accountId: Long? = null,
    /** [CALENDAR]: the all-day event's date, YYYY-MM-DD. */
    val date: String? = null,
    /** For [OPEN]: which screen ("invest"). */
    val page: String? = null,
    /** For [EMAIL]: the recipient (may be empty: the member fills it in) and the subject; [text] is the body. */
    val to: String? = null,
    val subject: String? = null,
    /** What to show once it worked. */
    val done: String? = null,
    /** The card goes away once it worked. */
    val clears: Boolean = false,
) {
    companion object {
        const val CALL = "call"
        const val CHANGE = "change"
        const val PAY = "pay"
        const val COPY = "copy"
        const val LINK_SPLITWISE = "link_splitwise"
        /** POST /gmail/link with [body] (connection_id), then open the returned url. */
        const val LINK_GMAIL = "link_gmail"
        const val SNOOZE = "snooze"
        /** Opens the account editor for [accountId] (none: a new account). */
        const val EDIT_ACCOUNT = "edit_account"
        /** Opens the phone's calendar app on an all-day event: [text] on [date], [note] as its description. */
        const val CALENDAR = "calendar"
        /** Opens one of the phone's screens: [page]. */
        const val OPEN = "open"
        /**
         * Opens the phone's mail app on a new email ([to], [subject], [text]). [note] names the address to send it
         * from. Nothing is sent until the member presses send there.
         */
        const val EMAIL = "email"
        /** Opens the share sheet with [text]: a message the member sends themselves (a loan reminder). */
        const val SHARE = "share"
    }
}

/**
 * GET /timeline: one page of History. [days] is what the member spent each day (their share),
 * worked out on the server over the whole day; [nextCursor] starts the next page (null at the end).
 */
@Serializable
data class Timeline(
    val items: List<TimelineRow> = emptyList(),
    val days: Map<String, Long> = emptyMap(),
    @SerialName("next_cursor") val nextCursor: String? = null,
)

/** Who paid a row the member didn't pay. */
@Serializable
data class RowPayer(
    /** member | person */
    val kind: String,
    val name: String = "",
    @SerialName("paid_paise") val paidPaise: Long = 0,
)

@Serializable
data class TimelineRow(
    val key: String,
    @SerialName("entry_id") val entryId: Long,
    val date: String,
    val narration: String,
    val category: String = "",
    val account: String = "",
    /** Negative: spent. Positive: came in, or moved between accounts. */
    @SerialName("amount_paise") val amountPaise: Long,
    /** spend | income | transfer */
    val kind: String,
    val contexts: List<String> = emptyList(),
    /** Kinds of source behind it ([SourceKind]), drawn as small icons. */
    val sources: List<String> = emptyList(),
    /** Where it happened, e.g. "Koregaon Park, Pune". */
    val place: String? = null,
    /** The member's own captured payment behind it, which they can change. */
    @SerialName("proposal_id") val proposalId: Long? = null,
    /** How many comments the household left on it. */
    val comments: Int = 0,
    /** Others' shares that went to Splitwise (positive), or a settle-up received (negative). */
    @SerialName("splitwise_paise") val splitwisePaise: Long = 0,
    /** The payee as a person reads it ("CAS*SWIGGY 4021" is "Swiggy"). */
    val name: String = "",
    /** What left the member's own accounts (0 when someone else paid). */
    @SerialName("paid_by_me_paise") val paidByMePaise: Long = 0,
    /** What counts as the member's spending (negative for a refund). */
    @SerialName("my_share_paise") val mySharePaise: Long = 0,
    @SerialName("others_share_paise") val othersSharePaise: Long = 0,
    /** Who paid, when the member didn't. */
    val payer: RowPayer? = null,
    /** final | expected | none */
    @SerialName("share_status") val shareStatus: String = "none",
    /** settle_up | loan | for_member | by_member | paid_for_you | refund | card_bill, or null. */
    val relation: String? = null,
    /** Who the relation is with. */
    val person: String? = null,
) {
    val title: String get() = name.ifBlank { narration }

    /** The row's two figures, worked out on the server: what History shows big and beneath it. */
    val figures: RowFigures get() = RowFigures.of(this)
}

/**
 * How a History row reads at a glance (Kairav, 2026-12-10). [main] is the big figure, [sign] its
 * sign ("−", "+" or none), [under] the small figure under it, [tone] how the big one is coloured
 * (spend, income, neutral) and [line] what line two says instead of the account when the row is
 * about someone ("Rohan paid ₹250 · on Splitwise").
 */
data class RowFigures(val main: Long, val sign: String, val under: String?, val tone: String, val line: String?) {
    companion object {
        fun of(r: TimelineRow): RowFigures {
            val paid = r.paidByMePaise
            val mine = r.mySharePaise
            return when {
                // Paid on Splitwise, the bank or card payment not matched yet: what was paid and the share.
                r.relation == "unpaired" -> RowFigures(paid, "−", "yours " + Money.display(mine).removeSuffix(".00"), "spend",
                    "On Splitwise · payment not matched yet")
                r.relation == "refund" -> RowFigures(kotlin.math.abs(r.amountPaise), "+", null, "income", "refund")
                r.kind == "income" -> RowFigures(r.amountPaise, "+", null, "income", null)
                r.relation == "settle_up" -> RowFigures(kotlin.math.abs(r.amountPaise), "", null, "neutral",
                    "Settled with " + (r.person ?: "someone") + " · Transfer")
                r.relation == "loan" -> RowFigures(kotlin.math.abs(r.amountPaise), "", null, "neutral", "Loan with " + (r.person ?: "someone"))
                r.relation == "card_bill" -> RowFigures(kotlin.math.abs(r.amountPaise), "", null, "neutral", "Card bill · Transfer")
                r.kind == "transfer" -> RowFigures(kotlin.math.abs(r.amountPaise), "", null, "neutral", null)
                // Someone else paid: the member's share, neutral, with who paid.
                paid == 0L && r.payer != null -> RowFigures(mine, "", "yours", "neutral",
                    r.payer.name + " paid " + Money.display(r.payer.paidPaise).removeSuffix(".00") +
                        if (r.payer.kind == "person") " · on Splitwise" else "")
                r.relation == "for_member" -> RowFigures(paid, "−", "for " + (r.person ?: "them"), "spend", null)
                r.relation == "by_member" -> RowFigures(paid, "−", "by " + (r.person ?: "them"), "spend", null)
                r.shareStatus == "expected" -> RowFigures(paid, "−", "≈ yours " + Money.display(mine).removeSuffix(".00"), "spend", null)
                r.shareStatus == "final" && mine != paid -> RowFigures(paid, "−", "yours " + Money.display(mine).removeSuffix(".00"), "spend", null)
                else -> RowFigures(if (paid > 0) paid else kotlin.math.abs(r.amountPaise), "−", null, "spend", null)
            }
        }
    }
}

/** A comment on a transaction; [note] marks the note said or typed when it was filed. */
@Serializable
data class TxnComment(
    val id: Long = 0,
    @SerialName("member_id") val memberId: Long = 0,
    val author: String = "",
    val body: String,
    val at: String = "",
    val mine: Boolean = false,
    val note: Boolean = false,
)

@Serializable
data class TxnComments(val comments: List<TxnComment> = emptyList())

@Serializable
data class CommentText(val text: String)

/** One household member on a payment's "Ask" row: whether they were asked, and why they see it. */
@Serializable
data class AskMember(
    @SerialName("member_id") val memberId: Long,
    val name: String = "",
    /** "" not asked, pending, answered, shared (sees it, nothing asked). */
    val status: String = "",
    /** asked, order (the order email reached them), repeat (the alert reached them too). */
    val why: String = "",
)

@Serializable
data class AskMembers(val members: List<AskMember> = emptyList())

@Serializable
data class AskMemberRequest(@SerialName("member_id") val memberId: Long, val text: String = "")

/** A posted transaction's detail: what can be changed on it outside a card (a Splitwise share). */
@Serializable
data class TxnView(
    @SerialName("entry_id") val entryId: Long,
    @SerialName("proposal_id") val proposalId: Long? = null,
    val date: String = "",
    val narration: String = "",
    @SerialName("amount_paise") val amountPaise: Long = 0,
    val category: String? = null,
    @SerialName("category_label") val categoryLabel: String? = null,
    val splitwise: Boolean = false,
    @SerialName("splitwise_note") val splitwiseNote: String? = null,
    @SerialName("can_categorise") val canCategorise: Boolean = false,
    @SerialName("category_options") val categoryOptions: List<CardOption> = emptyList(),
    val budgets: List<CardOption> = emptyList(),
    @SerialName("context_ids") val contextIds: List<Long> = emptyList(),
    val comments: Int = 0,
)

/** One person's share on a Splitwise draft ("You" is the member). */
@Serializable
data class SplitShare(
    @SerialName("splitwise_user_id") val userId: Long = 0,
    val name: String = "",
    @SerialName("owed_paise") val owedPaise: Long = 0,
)

/** The Splitwise expense "Add to Splitwise" would create for a split payment. */
@Serializable
data class SplitDraft(
    val description: String = "",
    @SerialName("amount_paise") val amountPaise: Long = 0,
    @SerialName("group_name") val groupName: String? = null,
    val shares: List<SplitShare> = emptyList(),
    val unresolved: List<String> = emptyList(),
    val ready: Boolean = false,
    val summary: String = "",
)

/** A Splitwise item near a payment that nothing is matched to yet. */
@Serializable
data class SplitNearby(
    @SerialName("splitwise_link_id") val linkId: Long,
    val description: String = "",
    @SerialName("amount_paise") val amountPaise: Long = 0,
    val date: String = "",
    val payment: Boolean = false,
)

/**
 * The Splitwise side of a payment (GET /txn/{id}/splitwise). status: none (not split, nothing
 * matched), waiting, creating, created (added from here, waiting for sync), matched.
 */
@Serializable
data class SplitState(
    @SerialName("entry_id") val entryId: Long = 0,
    val status: String = "none",
    val differs: String = "",
    @SerialName("matched_to") val matchedTo: String = "",
    val draft: SplitDraft? = null,
    val nearby: List<SplitNearby> = emptyList(),
    @SerialName("can_add") val canAdd: Boolean = false,
    val error: String = "",
)

@Serializable
data class SplitMatch(@SerialName("splitwise_link_id") val linkId: Long)

@Serializable
data class CategoryChoice(val category: String)

@Serializable
data class CategorySet(val category: String = "", @SerialName("category_label") val categoryLabel: String = "", val done: String = "")

/** One thing the member did with a card: shown, tap, chip, dismiss, snooze, hide, not_useful, reply. */
@Serializable
data class CardEvent(
    @SerialName("client_id") val clientId: String,
    @SerialName("card_id") val cardId: String,
    @SerialName("card_kind") val cardKind: String = "",
    val event: String,
    val detail: String? = null,
    /** A snooze's end (RFC 3339). */
    val until: String? = null,
    @SerialName("ms_to_act") val msToAct: Long? = null,
    /** When it happened (RFC 3339). */
    val at: String,
)

@Serializable
data class CardEvents(val events: List<CardEvent>)

@Serializable
data class CardEventsResult(val recorded: Int = 0)

/**
 * One piece of a card. Figures are raw paise and dates ISO (YYYY-MM-DD); the phone formats them.
 * A type this app doesn't know is drawn as a "This needs a newer app" strip (see [known]).
 */
@Serializable
data class Block(
    val type: String,
    val text: String? = null,
    val label: String? = null,
    val tone: String? = null,
    val items: List<BlockItem> = emptyList(),
    @SerialName("value_paise") val valuePaise: Long = 0,
    @SerialName("total_paise") val totalPaise: Long = 0,
    val date: String? = null,
    val points: List<Long> = emptyList(),
    val txn: CardTxn? = null,
    @SerialName("entry_id") val entryId: Long? = null,
    @SerialName("proposal_id") val proposalId: Long? = null,
    /** A pick block POSTs the picked item's entry_id or proposal_id here. */
    val path: String? = null,
) {
    /** This app can draw it. */
    val known: Boolean get() = type in DISPLAY || type in EDITORS

    companion object {
        const val TEXT = "text"
        const val BULLETS = "bullets"
        const val AMOUNTS = "amounts"
        const val SHARE_BAR = "share_bar"
        const val PROGRESS = "progress"
        const val COMPARE = "compare"
        const val COUNTDOWN = "countdown"
        const val FACTS = "facts"
        const val ROWS = "rows"
        const val SPARKLINE = "sparkline"
        const val PEOPLE = "people"
        const val PAYMENT = "payment"
        const val CATEGORY = "category"
        const val PLAN = "plan"
        const val SPLITWISE = "splitwise"
        const val SPLIT_AMOUNTS = "split_amounts"
        const val COMMENTS = "comments"
        const val SOURCES = "sources"
        const val PICK_PAYMENT = "pick_payment"

        val DISPLAY = setOf(TEXT, BULLETS, AMOUNTS, SHARE_BAR, PROGRESS, COMPARE, COUNTDOWN, FACTS, ROWS, SPARKLINE, PEOPLE)
        val EDITORS = setOf(PAYMENT, CATEGORY, PLAN, SPLITWISE, SPLIT_AMOUNTS, COMMENTS, SOURCES, PEOPLE, FACTS, PICK_PAYMENT)

        /** "in 3 days", "tomorrow", "today", "yesterday", "2 days ago" from [date] to [today]. */
        fun countdown(date: String, today: java.time.LocalDate): String? = runCatching {
            val days = java.time.temporal.ChronoUnit.DAYS.between(today, java.time.LocalDate.parse(date))
            when {
                days == 0L -> "today"
                days == 1L -> "tomorrow"
                days == -1L -> "yesterday"
                days > 1 -> "in $days days"
                else -> "${-days} days ago"
            }
        }.getOrNull()
    }
}

@Serializable
data class BlockItem(
    val label: String,
    val value: String? = null,
    val paise: Long? = null,
    val tone: String? = null,
    val date: String? = null,
    @SerialName("entry_id") val entryId: Long? = null,
    @SerialName("proposal_id") val proposalId: Long? = null,
)

/** A transaction page: the blocks in the order the server picked. */
@Serializable
data class TxnPage(
    @SerialName("entry_id") val entryId: Long = 0,
    @SerialName("proposal_id") val proposalId: Long = 0,
    val blocks: List<Block> = emptyList(),
    /** What the page opens with, worked out like the History row: what was paid, else the member's share. */
    @SerialName("amount_paise") val amountPaise: Long? = null,
    val name: String? = null,
)
