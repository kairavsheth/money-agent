package money.agent.app.data

import android.content.Context
import dagger.hilt.android.qualifiers.ApplicationContext
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import money.agent.core.QuietHours
import money.agent.core.api.ApiJson
import money.agent.core.api.Categories
import money.agent.core.api.Members
import money.agent.core.templates.ServedTemplates
import java.time.LocalTime
import javax.inject.Inject
import javax.inject.Singleton

/** Small device settings. Nothing secret lives here: the device key is in the Keystore. */
@Singleton
class Settings @Inject constructor(@ApplicationContext context: Context) {
    private val prefs = context.getSharedPreferences("settings", Context.MODE_PRIVATE)

    data class Registration(val serverUrl: String, val deviceId: Long, val memberId: Long, val householdId: Long)

    private val _registration = MutableStateFlow(readRegistration())
    val registration: StateFlow<Registration?> = _registration

    private fun readRegistration(): Registration? {
        val id = prefs.getLong("device_id", -1)
        val url = prefs.getString("server_url", null)
        if (id < 0 || url == null) return null
        return Registration(url, id, prefs.getLong("member_id", -1), prefs.getLong("household_id", -1))
    }

    fun saveRegistration(r: Registration) {
        prefs.edit()
            .putString("server_url", r.serverUrl)
            .putLong("device_id", r.deviceId)
            .putLong("member_id", r.memberId)
            .putLong("household_id", r.householdId)
            .putBoolean("auth_failed", false)
            .apply()
        _registration.value = r
    }

    private val _quiet = MutableStateFlow(readQuiet())
    val quietHours: StateFlow<QuietHours> = _quiet

    private fun readQuiet(): QuietHours {
        val d = QuietHours.DEFAULT
        return QuietHours(
            LocalTime.ofSecondOfDay(prefs.getInt("quiet_start", d.start.toSecondOfDay()).toLong()),
            LocalTime.ofSecondOfDay(prefs.getInt("quiet_end", d.end.toSecondOfDay()).toLong()),
            prefs.getBoolean("quiet_enabled", d.enabled),
        )
    }

    fun saveQuietHours(q: QuietHours) {
        prefs.edit()
            .putInt("quiet_start", q.start.toSecondOfDay())
            .putInt("quiet_end", q.end.toSecondOfDay())
            .putBoolean("quiet_enabled", q.enabled)
            .apply()
        _quiet.value = q
    }

    /** Set when the backend answers 401: the device must be registered again. */
    var authFailed: Boolean
        get() = prefs.getBoolean("auth_failed", false)
        set(v) { prefs.edit().putBoolean("auth_failed", v).apply() }

    /** When every contact was last sent to the server (ms); 0 never. */
    var contactsImportedAt: Long
        get() = prefs.getLong("contacts_imported_at", 0)
        set(v) { prefs.edit().putLong("contacts_imported_at", v).apply() }

    /** The phone already asked for contacts access once (asking again is the Settings page's job). */
    var contactsAsked: Boolean
        get() = prefs.getBoolean("contacts_asked", false)
        set(v) { prefs.edit().putBoolean("contacts_asked", v).apply() }

    var categories: Categories?
        get() = prefs.getString("categories", null)?.let { runCatching { ApiJson.decodeFromString(Categories.serializer(), it) }.getOrNull() }
        set(v) { prefs.edit().putString("categories", v?.let { ApiJson.encodeToString(Categories.serializer(), it) }).apply() }

    /**
     * Questions this phone has already asked, as "proposal:kind" (a proposal can be asked twice:
     * "who made this?" to the manager, then the details to the spender); newest last, bounded.
     */
    @Synchronized
    fun markProposalNudged(id: Long, kind: String?) {
        val key = "$id:${kind ?: "details"}"
        val keys = nudgedProposals().toMutableList()
        if (key in keys) return
        keys += key
        prefs.edit().putString("nudged_questions", keys.takeLast(500).joinToString(",")).apply()
    }

    fun wasProposalNudged(id: Long, kind: String?): Boolean = "$id:${kind ?: "details"}" in nudgedProposals()

    private fun nudgedProposals(): List<String> =
        prefs.getString("nudged_questions", "").orEmpty().split(',').filter { it.isNotEmpty() }

    /** Home cards hidden with "Later", as card id to the time (epoch ms) they come back. */
    @Synchronized
    fun snoozedCards(now: Long = System.currentTimeMillis()): Set<String> =
        prefs.getString("snoozed_cards", "").orEmpty().split(',').mapNotNull { e ->
            val i = e.lastIndexOf('@')
            if (i <= 0) null else e.substring(i + 1).toLongOrNull()?.takeIf { it > now }?.let { e.substring(0, i) }
        }.toSet()

    @Synchronized
    fun snoozeCard(id: String, untilMillis: Long) {
        val now = System.currentTimeMillis()
        val keep = prefs.getString("snoozed_cards", "").orEmpty().split(',').filter { e ->
            val i = e.lastIndexOf('@')
            i > 0 && e.substring(0, i) != id && (e.substring(i + 1).toLongOrNull() ?: 0) > now
        }
        prefs.edit().putString("snoozed_cards", (keep + "$id@$untilMillis").takeLast(200).joinToString(",")).apply()
    }

    /** GET /templates, refreshed daily. */
    var servedTemplates: ServedTemplates?
        get() = prefs.getString("served_templates", null)?.let { runCatching { ApiJson.decodeFromString(ServedTemplates.serializer(), it) }.getOrNull() }
        set(v) { prefs.edit().putString("served_templates", v?.let { ApiJson.encodeToString(ServedTemplates.serializer(), it) }).apply() }

    /** GET /members, for "who made this?" and for naming people in balances. */
    var members: Members?
        get() = prefs.getString("members", null)?.let { runCatching { ApiJson.decodeFromString(Members.serializer(), it) }.getOrNull() }
        set(v) {
            prefs.edit()
                .putString("members", v?.let { ApiJson.encodeToString(Members.serializer(), it) })
                .putLong("members_at", System.currentTimeMillis())
                .apply()
        }

    val membersFetchedMillis: Long get() = prefs.getLong("members_at", 0)

    /** P4: the trip switched on for captures, until its end date passes or it is switched off. */
    data class ActiveContext(val id: Long, val name: String, val endsOn: String?)

    private val _activeContext = MutableStateFlow(readActiveContext())
    val activeContext: StateFlow<ActiveContext?> = _activeContext

    private fun readActiveContext(): ActiveContext? {
        val id = prefs.getLong("ctx_id", -1).takeIf { it >= 0 } ?: return null
        return ActiveContext(id, prefs.getString("ctx_name", "") ?: "", prefs.getString("ctx_ends", null))
    }

    fun setActiveContext(c: ActiveContext?) {
        prefs.edit().apply {
            if (c == null) remove("ctx_id").remove("ctx_name").remove("ctx_ends")
            else putLong("ctx_id", c.id).putString("ctx_name", c.name).putString("ctx_ends", c.endsOn)
        }.apply()
        _activeContext.value = c
    }

    /** The active trip for a capture on [today], or null; a trip past its end date switches itself off. */
    fun contextFor(today: java.time.LocalDate): Long? {
        val c = _activeContext.value ?: return null
        val ends = c.endsOn?.let { runCatching { java.time.LocalDate.parse(it) }.getOrNull() }
        if (ends != null && today.isAfter(ends)) { setActiveContext(null); return null }
        return c.id
    }

    var lastSyncMillis: Long
        get() = prefs.getLong("last_sync", 0)
        set(v) { prefs.edit().putLong("last_sync", v).apply() }

    /** The last backfill run this phone finished reading its SMS for. */
    var backfillDoneRun: Long
        get() = prefs.getLong("backfill_done_run", 0)
        set(v) { prefs.edit().putLong("backfill_done_run", v).apply() }

    /** When this phone last asked the backend for a backfill run (GET /backfill). */
    var backfillCheckedMillis: Long
        get() = prefs.getLong("backfill_checked", 0)
        set(v) { prefs.edit().putLong("backfill_checked", v).apply() }

    var lastSyncError: String?
        get() = prefs.getString("last_sync_error", null)
        set(v) { prefs.edit().putString("last_sync_error", v).apply() }
}
