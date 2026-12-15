package money.agent.core.api

import kotlinx.serialization.EncodeDefault
import kotlinx.serialization.ExperimentalSerializationApi
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

// ---- My details (GET/PUT /me/details): what banks build statement passwords from. Write-only:
// the server never sends a value back, only whether it is set and the last two characters of the
// PAN, mobile number and each bank customer ID. ----

@Serializable
data class DetailField(val set: Boolean = false, val hint: String? = null)

/** A bank customer ID as the server shows it: the bank, and "••••87". */
@Serializable
data class CustomerIdField(val bank: String = "", val hint: String? = null)

/** A bank customer ID to save (HDFC locks account statements with it). */
@Serializable
data class CustomerId(val bank: String, val id: String)

/** A statement password the member chose to remember; never the password itself. */
@Serializable
data class SavedPassword(
    val id: Long,
    val sender: String = "",
    val account: String? = null,
    @SerialName("saved_at") val savedAt: String = "",
)

/** An account holder who doesn't use the app (an HUF, a grandparent), kept by the admin. */
@Serializable
data class HolderView(
    val id: Long,
    val name: String = "",
    @SerialName("legal_name") val legalName: DetailField = DetailField(),
    val dob: DetailField = DetailField(),
    val pan: DetailField = DetailField(),
    val mobile: DetailField = DetailField(),
    @SerialName("customer_ids") val customerIds: List<CustomerIdField> = emptyList(),
)

@Serializable
data class DetailsView(
    val configured: Boolean = false,
    @SerialName("legal_name") val legalName: DetailField = DetailField(),
    val dob: DetailField = DetailField(),
    val pan: DetailField = DetailField(),
    val mobile: DetailField = DetailField(),
    @SerialName("customer_ids") val customerIds: List<CustomerIdField> = emptyList(),
    val remembered: List<SavedPassword> = emptyList(),
    @SerialName("can_manage_holders") val canManageHolders: Boolean = false,
    val holders: List<HolderView> = emptyList(),
)

/**
 * Blank fields keep what is stored; [clear] names fields to remove (legal_name, dob, pan, mobile,
 * customer_id:<bank>). A customer ID sent for a bank replaces that bank's.
 */
@OptIn(ExperimentalSerializationApi::class)
@Serializable
data class DetailsUpdate(
    @SerialName("legal_name") val legalName: String = "",
    /** YYYY-MM-DD */
    val dob: String = "",
    val pan: String = "",
    val mobile: String = "",
    @EncodeDefault @SerialName("customer_ids") val customerIds: List<CustomerId> = emptyList(),
    @EncodeDefault val clear: List<String> = emptyList(),
)

/** The same fields for an account holder, with their name (required when adding one). */
@OptIn(ExperimentalSerializationApi::class)
@Serializable
data class HolderUpdate(
    val name: String = "",
    @SerialName("legal_name") val legalName: String = "",
    val dob: String = "",
    val pan: String = "",
    val mobile: String = "",
    @EncodeDefault @SerialName("customer_ids") val customerIds: List<CustomerId> = emptyList(),
    @EncodeDefault val clear: List<String> = emptyList(),
)
