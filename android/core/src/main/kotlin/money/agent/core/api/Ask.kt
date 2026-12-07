package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/** POST /ask. [conversationId] continues an earlier answer; [deep] is "think harder". */
@Serializable
data class AskRequest(
    val question: String,
    @SerialName("conversation_id") val conversationId: Long? = null,
    val deep: Boolean = false,
)

/** The agent's answer, with the entries it rests on and questions that might come next. */
@Serializable
data class AskAnswer(
    val answer: String,
    @SerialName("conversation_id") val conversationId: Long? = null,
    @SerialName("entry_ids") val entryIds: List<Long> = emptyList(),
    @SerialName("follow_ups") val followUps: List<String> = emptyList(),
)
