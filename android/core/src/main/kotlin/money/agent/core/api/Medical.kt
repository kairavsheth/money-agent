package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** GET /medical/claims: the household's medical bills and health-insurance claims (open to every member). */
@Serializable
data class ClaimList(val claims: List<MedicalClaim> = emptyList())

@Serializable
data class MedicalClaim(
    val id: Long,
    @SerialName("member_id") val memberId: Long? = null,
    val member: String = "",
    @SerialName("claim_ref") val claimRef: String = "",
    val insurer: String = "",
    val patient: String = "",
    val hospital: String = "",
    /** reimbursement | cashless | unknown */
    val kind: String = "unknown",
    /** asked | to_file | filed | query | approved | settled | rejected | dropped */
    val status: String,
    @SerialName("treated_on") val treatedOn: String? = null,
    @SerialName("status_on") val statusOn: String? = null,
    @SerialName("bill_paise") val billPaise: Long? = null,
    @SerialName("claimed_paise") val claimedPaise: Long? = null,
    @SerialName("approved_paise") val approvedPaise: Long? = null,
    @SerialName("settled_paise") val settledPaise: Long? = null,
    /** Still expected from the insurer, and by when. */
    @SerialName("owed_paise") val owedPaise: Long? = null,
    @SerialName("owed_by") val owedBy: String? = null,
    @SerialName("entry_id") val entryId: Long? = null,
    val notes: String = "",
)

/** POST /medical/claims and PATCH /medical/claims/{id}: nulls are left as they are. */
@Serializable
data class ClaimInput(
    @SerialName("claim_ref") val claimRef: String? = null,
    val insurer: String? = null,
    val patient: String? = null,
    val hospital: String? = null,
    val kind: String? = null,
    val status: String? = null,
    @SerialName("treated_on") val treatedOn: String? = null,
    @SerialName("claimed_paise") val claimedPaise: Long? = null,
    @SerialName("approved_paise") val approvedPaise: Long? = null,
    @SerialName("settled_paise") val settledPaise: Long? = null,
)

@Serializable
data class ClaimAnswer(val answer: String)

/** GET /emergency: what the household has and where it is, open to every member. Never balances. */
@Serializable
data class EmergencyList(
    val items: List<EmergencyItem> = emptyList(),
    val members: List<MemberName> = emptyList(),
    val kinds: List<String> = emptyList(),
)

@Serializable
data class MemberName(val id: Long, val name: String)

@Serializable
data class EmergencyItem(
    val id: Long,
    val kind: String,
    val title: String,
    val institution: String = "",
    @SerialName("ref_hint") val refHint: String = "",
    @SerialName("holder_member_id") val holderMemberId: Long? = null,
    val holder: String = "",
    val nominee: String = "",
    /** unknown | set | none | not_sure */
    @SerialName("nominee_status") val nomineeStatus: String = "unknown",
    @SerialName("kept_where") val keptWhere: String = "",
    val contact: String = "",
    val notes: String = "",
    /** Found from the household's records (accounts, policies), not added by hand. */
    val found: Boolean = false,
    @SerialName("updated_by") val updatedBy: String = "",
)

@Serializable
data class EmergencyInput(
    val kind: String? = null,
    val title: String? = null,
    val institution: String? = null,
    @SerialName("ref_hint") val refHint: String? = null,
    @SerialName("holder_member_id") val holderMemberId: Long? = null,
    val nominee: String? = null,
    @SerialName("nominee_status") val nomineeStatus: String? = null,
    @SerialName("kept_where") val keptWhere: String? = null,
    val contact: String? = null,
    val notes: String? = null,
)
