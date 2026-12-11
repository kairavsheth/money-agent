package money.agent.core.api

import kotlinx.serialization.EncodeDefault
import kotlinx.serialization.ExperimentalSerializationApi
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

// ---- My details (GET/PUT /me/details): what banks build statement passwords from. Write-only:
// the server never sends a value back, only whether it is set and the last two characters of the
// PAN and mobile number. ----

@Serializable
data class DetailField(val set: Boolean = false, val hint: String? = null)

@Serializable
data class DetailsView(
    val configured: Boolean = false,
    @SerialName("legal_name") val legalName: DetailField = DetailField(),
    val dob: DetailField = DetailField(),
    val pan: DetailField = DetailField(),
    val mobile: DetailField = DetailField(),
)

/** Blank fields keep what is stored; [clear] names fields to remove (legal_name, dob, pan, mobile). */
@OptIn(ExperimentalSerializationApi::class)
@Serializable
data class DetailsUpdate(
    @SerialName("legal_name") val legalName: String = "",
    /** YYYY-MM-DD */
    val dob: String = "",
    val pan: String = "",
    val mobile: String = "",
    @EncodeDefault val clear: List<String> = emptyList(),
)
