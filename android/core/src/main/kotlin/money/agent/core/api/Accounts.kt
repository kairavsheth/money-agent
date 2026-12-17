package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** One account in the household's registry (GET /accounts). */
@Serializable
data class RegistryAccount(
    val id: Long,
    @SerialName("ledger_account") val ledgerAccount: String = "",
    /** bank | card | upi | wallet | demat | cash | loan | other */
    val kind: String,
    val institution: String = "",
    val last4: String? = null,
    val vpa: String? = null,
    @SerialName("legal_owner_member_id") val ownerId: Long,
    val purpose: String = "personal",
    val visibility: String = "private",
    val access: List<AccountAccess> = emptyList(),
    val nickname: String? = null,
    val verified: Boolean = true,
    val label: String = "",
) {
    /** Who else is on it: on a joint account, the other holders. */
    val users: List<Long> get() = access.filter { it.role == "user" }.map { it.memberId }
    /** Who manages it (gets its questions); empty: the primary holder does. */
    val managers: List<Long> get() = access.filter { it.role == "manager" }.map { it.memberId }
    /** The member who gets its questions. */
    val managerId: Long get() = managers.firstOrNull() ?: ownerId
}

@Serializable
data class AccountAccess(@SerialName("member_id") val memberId: Long, val role: String)

@Serializable
data class RegistryAccounts(val accounts: List<RegistryAccount> = emptyList())

/** A new account (POST /accounts). */
@Serializable
data class NewAccount(
    val kind: String,
    val institution: String,
    val last4: String? = null,
    @SerialName("legal_owner_member_id") val ownerId: Long? = null,
)

/** A change to an account (PATCH /accounts/{id}); null fields stay as they are. */
@Serializable
data class AccountPatch(
    val nickname: String? = null,
    val kind: String? = null,
    val institution: String? = null,
    val last4: String? = null,
    @SerialName("legal_owner_member_id") val ownerId: Long? = null,
    val users: List<Long>? = null,
    /** Who manages it; empty: the primary holder. */
    val managers: List<Long>? = null,
    val verified: Boolean? = null,
)

object AccountKinds {
    val ALL = listOf("bank" to "Bank account", "card" to "Credit card", "debit_card" to "Debit card", "upi" to "UPI", "wallet" to "Wallet", "cash" to "Cash", "loan" to "Loan", "other" to "Other")
}
