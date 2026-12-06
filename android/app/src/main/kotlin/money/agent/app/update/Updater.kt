package money.agent.app.update

import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageInstaller
import android.net.Uri
import android.provider.Settings as AndroidSettings
import dagger.hilt.android.qualifiers.ApplicationContext
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.withContext
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import money.agent.app.BuildConfig
import java.io.File
import java.io.IOException
import java.net.HttpURLConnection
import java.net.URL
import java.security.MessageDigest
import javax.inject.Inject
import javax.inject.Singleton

/**
 * Self-update for the sideloaded app. On launch it asks the backend for /app/latest.json; when the
 * version code there is newer it offers an update, downloads the APK, checks its SHA-256 and hands
 * it to Android's package installer, which asks the user to confirm. Releases are signed with the
 * household's stable key, so debug builds (signed with a different key) never check.
 */
@Singleton
class Updater @Inject constructor(@ApplicationContext private val context: Context) {

    @Serializable
    data class Release(
        @SerialName("version_code") val versionCode: Int,
        @SerialName("version_name") val versionName: String = "",
        val sha256: String = "",
        val size: Long = 0,
        val url: String = "/app/download",
    )

    sealed interface State {
        data object Idle : State
        data class Available(val release: Release) : State
        data class Downloading(val release: Release, val percent: Int) : State
        data class Installing(val release: Release) : State
        data class Failed(val release: Release, val reason: String) : State
    }

    private val _state = MutableStateFlow<State>(State.Idle)
    val state: StateFlow<State> = _state

    private val json = Json { ignoreUnknownKeys = true }

    @Volatile private var lastCheck = 0L

    /** Checks quietly, at most every 15 minutes: any failure leaves the state as it was. */
    suspend fun check(serverUrl: String) {
        if (BuildConfig.DEBUG) return
        if (_state.value is State.Downloading || _state.value is State.Installing) return
        val now = System.currentTimeMillis()
        if (now - lastCheck < 15 * 60_000) return
        lastCheck = now
        val rel = withContext(Dispatchers.IO) {
            runCatching {
                val c = open(URL(serverUrl.trimEnd('/') + "/app/latest.json"))
                try {
                    if (c.responseCode != 200) return@runCatching null
                    json.decodeFromString(Release.serializer(), c.inputStream.bufferedReader().readText())
                } finally {
                    c.disconnect()
                }
            }.getOrNull()
        } ?: return
        if (rel.versionCode > BuildConfig.VERSION_CODE) _state.value = State.Available(rel)
    }

    /** True when Android lets this app install packages; otherwise [unknownSourcesIntent] opens the switch. */
    fun canInstall() = context.packageManager.canRequestPackageInstalls()

    fun unknownSourcesIntent() =
        Intent(AndroidSettings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:${context.packageName}"))

    suspend fun downloadAndInstall(serverUrl: String, rel: Release) {
        try {
            val apk = withContext(Dispatchers.IO) { download(URL(URL(serverUrl.trimEnd('/') + "/"), rel.url), rel) }
            _state.value = State.Installing(rel)
            withContext(Dispatchers.IO) { install(apk) }
        } catch (e: Exception) {
            _state.value = State.Failed(rel, e.message ?: e.javaClass.simpleName)
        }
    }

    internal fun installFinished(ok: Boolean, message: String?) {
        val rel = when (val s = _state.value) {
            is State.Installing -> s.release
            else -> return
        }
        // On success Android replaces and restarts the app, so this mostly reports failures.
        _state.value = if (ok) State.Idle else State.Failed(rel, message ?: "Install was cancelled")
    }

    private fun open(url: URL): HttpURLConnection = (url.openConnection() as HttpURLConnection).apply {
        connectTimeout = 15_000
        readTimeout = 30_000
        instanceFollowRedirects = true
    }

    private fun download(url: URL, rel: Release): File {
        val dir = File(context.cacheDir, "updates").apply { mkdirs() }
        dir.listFiles()?.forEach { it.delete() }
        val out = File(dir, "update.apk")
        val digest = MessageDigest.getInstance("SHA-256")
        val c = open(url)
        try {
            if (c.responseCode != 200) throw IOException("Download failed (HTTP ${c.responseCode})")
            val total = c.contentLengthLong.takeIf { it > 0 } ?: rel.size
            var read = 0L
            var lastPercent = -1
            c.inputStream.use { input ->
                out.outputStream().use { output ->
                    val buf = ByteArray(64 * 1024)
                    while (true) {
                        val n = input.read(buf)
                        if (n < 0) break
                        output.write(buf, 0, n)
                        digest.update(buf, 0, n)
                        read += n
                        val p = if (total > 0) (read * 100 / total).toInt() else 0
                        if (p != lastPercent) {
                            lastPercent = p
                            _state.value = State.Downloading(rel, p)
                        }
                    }
                }
            }
        } finally {
            c.disconnect()
        }
        val sum = digest.digest().joinToString("") { "%02x".format(it) }
        if (rel.sha256.isNotBlank() && !sum.equals(rel.sha256, ignoreCase = true)) {
            out.delete()
            throw IOException("The download was damaged. Try again.")
        }
        return out
    }

    private fun install(apk: File) {
        val installer = context.packageManager.packageInstaller
        val params = PackageInstaller.SessionParams(PackageInstaller.SessionParams.MODE_FULL_INSTALL).apply {
            setAppPackageName(context.packageName)
            setSize(apk.length())
        }
        val id = installer.createSession(params)
        installer.openSession(id).use { session ->
            session.openWrite("update.apk", 0, apk.length()).use { out ->
                apk.inputStream().use { it.copyTo(out) }
                session.fsync(out)
            }
            val intent = Intent(context, InstallReceiver::class.java)
            // Mutable: the installer fills in the status and the confirmation intent.
            val pending = PendingIntent.getBroadcast(context, id, intent, PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_MUTABLE)
            session.commit(pending.intentSender)
        }
    }
}
