package money.agent.core

private val QUESTION_START = Regex("^(how|what|when|where|which|who|did|do|does|is|are|was|were|have|has|can|show|total)\\b", RegexOption.IGNORE_CASE)

/** True when the search box holds a question for the agent ("how much on food this month?") rather than words to find. */
fun looksLikeQuestion(text: String): Boolean {
    val t = text.trim()
    return t.endsWith("?") || (t.contains(' ') && QUESTION_START.containsMatchIn(t))
}
