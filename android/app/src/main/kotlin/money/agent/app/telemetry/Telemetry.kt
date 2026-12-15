package money.agent.app.telemetry

import android.content.Context
import android.util.Log
import com.posthog.PostHog
import com.posthog.PostHogEvent
import com.posthog.android.PostHogAndroid
import com.posthog.android.PostHogAndroidConfig
import money.agent.core.api.ApiClient
import money.agent.core.telemetry.Scrub

/**
 * Usage events and crashes to PostHog, set up from the backend's GET /telemetry (so the key
 * lives in one place, and taking it off the backend turns the phone off too).
 *
 * Bank data never goes: events carry screen names, card kinds, timings and ids only. No amounts,
 * payees, SMS or notification text, typed or spoken words. Session replay, autocapture of
 * taps, deep links and push events are off; crash messages pass through [Scrub].
 */
object Telemetry {
    private const val TAG = "Telemetry"
    private const val PREFS = "telemetry"

    @Volatile private var on = false

    /** Starts PostHog from the config cached by the last [refresh], so a crash at launch is caught. */
    fun start(context: Context) {
        val p = context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
        val key = p.getString("key", null).orEmpty()
        if (key.isBlank()) return
        setup(context, key, p.getString("host", null).orEmpty(), p.getString("distinct_id", null).orEmpty(), p.getLong("household_id", 0))
    }

    /** Reads the config from the backend (after a sync), caches it and starts or stops PostHog. */
    fun refresh(context: Context, api: ApiClient) {
        val cfg = try {
            api.telemetry()
        } catch (e: Exception) {
            Log.w(TAG, "config", e)
            return
        }
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit()
            .putString("key", cfg.key).putString("host", cfg.host)
            .putString("distinct_id", cfg.distinctId).putLong("household_id", cfg.householdId)
            .apply()
        if (cfg.key.isBlank()) {
            if (on) runCatching { PostHog.optOut() }
            return
        }
        if (on) {
            runCatching { if (PostHog.isOptOut()) PostHog.optIn() }
            return
        }
        setup(context, cfg.key, cfg.host, cfg.distinctId, cfg.householdId)
    }

    @Synchronized
    private fun setup(context: Context, key: String, host: String, distinctId: String, householdId: Long) {
        if (on) return
        try {
            val config = PostHogAndroidConfig(key, host.ifBlank { "https://us.i.posthog.com" }).apply {
                captureApplicationLifecycleEvents = true // app opened / backgrounded
                captureScreenViews = false // one activity; screens are named by [screen]
                captureDeepLinks = false // sign-in callbacks carry codes
                capturePushNotificationSubscriptions = false
                capturePushNotificationOpened = false
                sessionReplay = false
                surveys = false
                preloadFeatureFlags = false
                errorTrackingConfig.autoCapture = true
                addBeforeSend { ev -> scrub(ev) }
            }
            PostHogAndroid.setup(context.applicationContext, config)
            on = true
            if (distinctId.isNotBlank()) {
                PostHog.identify(distinctId, userProperties = mapOf("household_id" to householdId))
            }
        } catch (e: Throwable) {
            Log.w(TAG, "setup", e)
        }
    }

    /** One screen or tab the member opened, by its fixed name ("home", "people/staff"). */
    fun screen(name: String) {
        if (on) runCatching { PostHog.screen(name) }
    }

    /** A product event with fixed names and numbers only; never pass the member's text or money. */
    fun event(name: String, props: Map<String, Any> = emptyMap()) {
        if (on) runCatching { PostHog.capture(name, properties = props) }
    }

    /** A caught error that the member saw as a message. */
    fun error(e: Throwable, where: String) {
        if (on) runCatching { PostHog.captureException(e, mapOf("where" to where)) }
    }

    /** Scrubs every crash message before it leaves the phone. */
    private fun scrub(ev: PostHogEvent): PostHogEvent {
        val props = ev.properties ?: return ev
        (props["\$exception_message"] as? String)?.let { props["\$exception_message"] = Scrub.text(it) }
        val list = props["\$exception_list"] as? List<*> ?: return ev
        for (item in list) {
            @Suppress("UNCHECKED_CAST")
            val m = item as? MutableMap<String, Any?> ?: continue
            (m["value"] as? String)?.let { m["value"] = Scrub.text(it) }
        }
        return ev
    }
}
