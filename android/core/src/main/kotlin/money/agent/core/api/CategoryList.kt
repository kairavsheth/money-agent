package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

// ---- The family's categories (GET /categories/manage and friends, backend/categories). One list for
// every member: what is added, renamed, hidden or merged here changes everyone's pickers. Kinds:
// spend (Expenses:*), invest (Assets:Investing:*, money put into investments: not spending) and
// income (Income:*). ----

@Serializable
data class ManagedCategory(
    val id: Long,
    val name: String,
    val label: String = "",
    val leaf: String = "",
    val kind: String = "spend",
    val parent: String? = null,
    val depth: Int = 0,
    val hidden: Boolean = false,
    val payments: Int = 0,
    /** spend | obligation, for spends only. */
    @SerialName("class") val cls: String? = null,
    @SerialName("class_chosen") val classChosen: Boolean = false,
    /** Why it can't be renamed or merged away; null when it can. */
    val locked: String? = null,
)

/** A group of categories that is no category itself ("Expenses:Food" over Groceries, Dining…). */
@Serializable
data class CategoryGroup(
    val name: String,
    val label: String = "",
    val leaf: String = "",
    val kind: String = "spend",
    val parent: String? = null,
    val hidden: Boolean = false,
    val locked: String? = null,
)

@Serializable
data class CategoriesManage(
    val categories: List<ManagedCategory> = emptyList(),
    val groups: List<CategoryGroup> = emptyList(),
    @SerialName("can_manage") val canManage: Boolean = false,
)

@Serializable
data class NewCategory(val kind: String, val parent: String = "", val name: String, @SerialName("class") val cls: String = "")

@Serializable
data class CategoryRename(val parent: String = "", val name: String)

@Serializable
data class CategoryMerge(val into: Long)

@Serializable
data class GroupChange(val group: String, val parent: String = "", val name: String = "")

/** What a change did, in words for a toast. */
@Serializable
data class CategoryAck(val done: String? = null, @SerialName("payments_moved") val paymentsMoved: Int = 0)
