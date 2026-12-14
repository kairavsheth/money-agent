package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** GET /family: everyone in the household and who they are to this member (migration 330). */
@Serializable
data class FamilyView(
    val me: Long = 0,
    @SerialName("is_admin") val isAdmin: Boolean = false,
    val members: List<FamilyMember> = emptyList(),
    val relations: List<RelationChoice> = emptyList(),
)

@Serializable
data class FamilyMember(
    val id: Long,
    val name: String,
    val role: String? = null,
    val nicknames: List<String> = emptyList(),
    /** Who they are to this member ("dad"); empty when not said. */
    val relation: String? = null,
    /** This member's own name for them ("Bade Papa"). */
    val called: String? = null,
    /** member | admin | derived (worked out from what they said; still to confirm). */
    @SerialName("set_by") val setBy: String? = null,
    /** Who this member is to them. */
    @SerialName("their_relation") val theirRelation: String? = null,
)

@Serializable
data class RelationChoice(val key: String, val label: String)

@Serializable
data class RelationInput(
    val relation: String,
    val called: String? = null,
    @SerialName("for_member_id") val forMemberId: Long? = null,
)

@Serializable
data class NicknamesInput(val nicknames: List<String>)
