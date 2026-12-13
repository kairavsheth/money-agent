package money.agent.core.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

// ---- Sources health (GET /sources/health): for each member, which way money news reaches the
// household is working: phones, SMS, notifications, mailboxes and Splitwise. Labels and counts only. ----

@Serializable
data class SourceFeed(
    val kind: String = "", // phone | sms | notification | gmail | splitwise
    val label: String = "",
    val state: String = "ok", // ok | quiet | stale | off | failing
    val detail: String = "",
    val error: String? = null,
    @SerialName("last_seen") val lastSeen: String? = null,
    @SerialName("count_7d") val count7d: Int? = null,
    val fix: String? = null, // relink_gmail | link_gmail | relink_splitwise | link_splitwise | phone_permissions | open_app
    val id: Long? = null,
    val shared: Boolean = false,
    val backfill: String? = null,
    val unread: Int? = null,
    @SerialName("app_version") val appVersion: String? = null,
)

@Serializable
data class MemberSources(
    @SerialName("member_id") val memberId: Long = 0,
    val name: String = "",
    val state: String = "ok",
    val sources: List<SourceFeed> = emptyList(),
)

@Serializable
data class SourcesHealth(
    @SerialName("checked_at") val checkedAt: String = "",
    val state: String = "ok",
    val members: List<MemberSources> = emptyList(),
    val shared: List<SourceFeed> = emptyList(),
    val backlog: Int = 0,
)
