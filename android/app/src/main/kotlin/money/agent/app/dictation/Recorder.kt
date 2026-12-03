package money.agent.app.dictation

import android.content.Context
import android.media.MediaRecorder
import android.os.Build
import android.os.SystemClock
import java.io.File

/**
 * Hold-to-record audio for dictation: AAC in an MP4 container, mono 16 kHz, at most 60 seconds
 * (about 250 KB, well under the server's 8 MB body limit). Files live in the cache directory and are
 * deleted once the server has answered.
 */
class Recorder(private val context: Context) {
    private var recorder: MediaRecorder? = null
    private var file: File? = null
    private var startedAt = 0L
    @Volatile private var maxReached = false

    val recording: Boolean get() = recorder != null

    fun start(): Boolean {
        stopQuietly()
        val dir = File(context.cacheDir, "dictation").apply { mkdirs() }
        val f = File(dir, "d-${System.currentTimeMillis()}.m4a")
        val r = if (Build.VERSION.SDK_INT >= 31) MediaRecorder(context) else @Suppress("DEPRECATION") MediaRecorder()
        return try {
            r.setAudioSource(MediaRecorder.AudioSource.MIC)
            r.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4)
            r.setAudioEncoder(MediaRecorder.AudioEncoder.AAC)
            r.setAudioChannels(1)
            r.setAudioSamplingRate(16_000)
            r.setAudioEncodingBitRate(32_000)
            r.setMaxDuration(MAX_MILLIS)
            r.setOutputFile(f.absolutePath)
            maxReached = false
            r.setOnInfoListener { _, what, _ -> if (what == MediaRecorder.MEDIA_RECORDER_INFO_MAX_DURATION_REACHED) maxReached = true }
            r.prepare()
            r.start()
            recorder = r
            file = f
            startedAt = SystemClock.elapsedRealtime()
            true
        } catch (e: Exception) {
            r.release()
            f.delete()
            false
        }
    }

    /** Stops and returns the file, or null when the press was too short to hold any words. */
    fun stop(): File? {
        val r = recorder ?: return null
        val f = file
        val held = SystemClock.elapsedRealtime() - startedAt
        recorder = null
        file = null
        // At 60 s the recorder has already stopped itself; the file it wrote is still good.
        val ok = try { r.stop(); true } catch (e: RuntimeException) { maxReached } finally { r.release() }
        if (!ok || held < MIN_MILLIS || f == null || f.length() == 0L) {
            f?.delete()
            return null
        }
        return f
    }

    fun stopQuietly() {
        stop()?.delete()
    }

    companion object {
        const val MAX_MILLIS = 60_000
        const val MIN_MILLIS = 600L
        const val MIME = "audio/mp4"
    }
}
