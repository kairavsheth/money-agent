package money.agent.app.location

import android.Manifest
import android.annotation.SuppressLint
import android.content.Context
import android.content.pm.PackageManager
import android.location.Geocoder
import android.location.Location
import android.location.LocationListener
import android.location.LocationManager
import android.os.Build
import android.os.CancellationSignal
import android.os.Looper
import android.util.Log
import androidx.core.content.ContextCompat
import dagger.hilt.android.qualifiers.ApplicationContext
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.Serializable
import kotlinx.serialization.builtins.ListSerializer
import money.agent.core.LocationFix
import money.agent.core.api.ApiClient
import money.agent.core.api.ApiJson
import java.time.Instant
import java.time.OffsetDateTime
import java.time.ZoneId
import java.util.Locale
import javax.inject.Inject
import javax.inject.Singleton
import kotlin.coroutines.resume
import kotlin.math.abs

/**
 * Where the phone is, kept cheaply so payments can say where they happened.
 *
 * Battery: no GPS. It listens to the passive provider (fixes other apps already asked for, at no
 * cost), asks the network provider (Wi-Fi and cell towers) once when an alert arrives without a
 * recent fix, and once every [LocationWorker] run (about every 30 minutes, skipped when a recent
 * fix exists). Fixes are named by the phone's own geocoder (area and city) and kept here for
 * [KEEP_HOURS]; the backend clusters them into places and drops the raw fixes after 30 days.
 * Nothing runs without the member's location permission.
 */
@Singleton
class LocationTracker @Inject constructor(@ApplicationContext private val context: Context) {
    private val prefs = context.getSharedPreferences("locations", Context.MODE_PRIVATE)
    private val lock = Any()
    private var passiveOn = false

    @Serializable
    data class Stored(
        val at: Long,
        val lat: Double,
        val lon: Double,
        val acc: Int? = null,
        val area: String? = null,
        val city: String? = null,
        val country: String? = null,
        val sent: Boolean = false,
    )

    fun permitted(): Boolean =
        granted(Manifest.permission.ACCESS_FINE_LOCATION) || granted(Manifest.permission.ACCESS_COARSE_LOCATION)

    /** "Allow all the time": needed for a fix while the app is in the background. */
    fun backgroundPermitted(): Boolean = permitted() && granted(Manifest.permission.ACCESS_BACKGROUND_LOCATION)

    private fun granted(p: String) = ContextCompat.checkSelfPermission(context, p) == PackageManager.PERMISSION_GRANTED

    private val manager: LocationManager? get() = context.getSystemService(LocationManager::class.java)

    /** Free fixes: whatever other apps already asked for. Safe to call again. */
    @SuppressLint("MissingPermission")
    fun startPassive() {
        if (!permitted() || passiveOn) return
        val lm = manager ?: return
        runCatching {
            lm.requestLocationUpdates(LocationManager.PASSIVE_PROVIDER, PASSIVE_MIN_MS, PASSIVE_MIN_M, passive, Looper.getMainLooper())
            passiveOn = true
        }.onFailure { Log.w(TAG, "passive location", it) }
    }

    private val passive = LocationListener { loc -> keep(loc, geocode = false) }

    /** The stored fix nearest [at] within [NEAR_MS], asking for a fresh one when [at] is just now. */
    suspend fun fixFor(at: Instant): LocationFix? {
        if (!permitted()) return null
        nearest(at)?.let { return it }
        if (abs(System.currentTimeMillis() - at.toEpochMilli()) > FRESH_MS) return null
        return current()?.let { nearest(at) }
    }

    /** A fresh low-power fix, unless one from the last [RECENT_MS] is kept. Null without permission. */
    suspend fun refresh(): Stored? {
        if (!permitted()) return null
        all().lastOrNull()?.takeIf { System.currentTimeMillis() - it.at < RECENT_MS }?.let { return it }
        return current()
    }

    @SuppressLint("MissingPermission")
    private suspend fun current(): Stored? {
        val lm = manager ?: return null
        val provider = when {
            lm.isProviderEnabled(LocationManager.NETWORK_PROVIDER) -> LocationManager.NETWORK_PROVIDER
            Build.VERSION.SDK_INT >= 31 && lm.isProviderEnabled(LocationManager.FUSED_PROVIDER) -> LocationManager.FUSED_PROVIDER
            else -> null
        }
        val loc: Location? = runCatching {
            val fresh: Location? = if (provider != null && Build.VERSION.SDK_INT >= 30) {
                withTimeoutOrNull(FIX_TIMEOUT_MS) {
                    suspendCancellableCoroutine<Location?> { cont ->
                        val cancel = CancellationSignal()
                        cont.invokeOnCancellation { cancel.cancel() }
                        lm.getCurrentLocation(provider, cancel, ContextCompat.getMainExecutor(context)) { cont.resume(it) }
                    }
                }
            } else {
                null
            }
            fresh ?: lm.getLastKnownLocation(LocationManager.PASSIVE_PROVIDER)
        }.onFailure { Log.w(TAG, "current location", it) }.getOrNull()
        return loc?.let { withContext(Dispatchers.IO) { keep(it, geocode = true) } }
    }

    private fun keep(loc: Location, geocode: Boolean): Stored {
        val acc = if (loc.hasAccuracy()) loc.accuracy.toInt() else null
        var s = Stored(at = loc.time.takeIf { it > 0 } ?: System.currentTimeMillis(), lat = loc.latitude, lon = loc.longitude, acc = acc)
        if (geocode) s = named(s)
        synchronized(lock) {
            val list = all().filter { it.at != s.at }.plus(s)
                .filter { System.currentTimeMillis() - it.at < KEEP_HOURS * 3600_000L }
                .sortedBy { it.at }
                .takeLast(MAX_KEPT)
            save(list)
        }
        return s
    }

    /** Area and city from the phone's geocoder, reusing a nearby fix's names first (no lookup). */
    private fun named(s: Stored): Stored {
        all().lastOrNull { it.city != null && dist(it, s) < 300 }?.let { return s.copy(area = it.area, city = it.city, country = it.country) }
        if (!Geocoder.isPresent()) return s
        return runCatching {
            @Suppress("DEPRECATION")
            val a = Geocoder(context, Locale.ENGLISH).getFromLocation(s.lat, s.lon, 1)?.firstOrNull() ?: return s
            s.copy(area = a.subLocality ?: a.thoroughfare, city = a.locality ?: a.subAdminArea, country = a.countryCode)
        }.getOrElse { s }
    }

    private fun dist(a: Stored, b: Stored): Double {
        val dLat = (a.lat - b.lat) * 111_320
        val dLon = (a.lon - b.lon) * 111_320 * Math.cos(Math.toRadians(a.lat))
        return Math.sqrt(dLat * dLat + dLon * dLon)
    }

    private fun nearest(at: Instant): LocationFix? {
        val t = at.toEpochMilli()
        return all().filter { abs(it.at - t) <= NEAR_MS }.minByOrNull { abs(it.at - t) }?.let(::toFix)
    }

    /** Uploads fixes not sent yet: one per place visit (a fix within 200 m of the last sent one is skipped). */
    suspend fun upload(api: ApiClient) = withContext(Dispatchers.IO) {
        if (!permitted()) return@withContext
        val list = all()
        var last: Stored? = list.lastOrNull { it.sent }
        val send = mutableListOf<Stored>()
        for (s in list.filter { !it.sent }) {
            if (last != null && dist(last, s) < 200 && s.at - last.at < 3600_000L) continue
            send += if (s.city == null) named(s) else s
            last = s
        }
        if (send.isNotEmpty()) api.postLocations(send.map(::toFix))
        synchronized(lock) { save(all().map { it.copy(sent = true) }) }
    }

    private fun toFix(s: Stored) = LocationFix(
        lat = s.lat, lon = s.lon, accuracyM = s.acc,
        at = OffsetDateTime.ofInstant(Instant.ofEpochMilli(s.at), ZoneId.systemDefault()).toString(),
        area = s.area, city = s.city, country = s.country,
    )

    private fun all(): List<Stored> = prefs.getString(KEY, null)?.let {
        runCatching { ApiJson.decodeFromString(ListSerializer(Stored.serializer()), it) }.getOrNull()
    } ?: emptyList()

    private fun save(list: List<Stored>) {
        prefs.edit().putString(KEY, ApiJson.encodeToString(ListSerializer(Stored.serializer()), list)).apply()
    }

    companion object {
        private const val TAG = "LocationTracker"
        private const val KEY = "fixes"
        private const val KEEP_HOURS = 48
        private const val MAX_KEPT = 400
        private const val PASSIVE_MIN_MS = 5 * 60_000L
        private const val PASSIVE_MIN_M = 100f
        private const val NEAR_MS = 15 * 60_000L
        private const val FRESH_MS = 10 * 60_000L
        private const val RECENT_MS = 20 * 60_000L
        private const val FIX_TIMEOUT_MS = 10_000L
    }
}
