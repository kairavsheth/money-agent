package money.agent.core.api

import java.io.ByteArrayOutputStream
import java.util.UUID

/** A multipart/form-data body built in memory, so its exact bytes can be hashed for the signature. */
class Multipart(private val boundary: String = "money-" + UUID.randomUUID().toString().replace("-", "")) {
    private val out = ByteArrayOutputStream()

    val contentType: String get() = "multipart/form-data; boundary=$boundary"

    fun field(name: String, value: String): Multipart = apply {
        write("--$boundary\r\nContent-Disposition: form-data; name=\"$name\"\r\n\r\n")
        out.write(value.toByteArray(Charsets.UTF_8))
        write("\r\n")
    }

    fun file(name: String, fileName: String, mime: String, data: ByteArray): Multipart = apply {
        write("--$boundary\r\nContent-Disposition: form-data; name=\"$name\"; filename=\"$fileName\"\r\nContent-Type: $mime\r\n\r\n")
        out.write(data)
        write("\r\n")
    }

    fun build(): ByteArray {
        write("--$boundary--\r\n")
        return out.toByteArray()
    }

    private fun write(s: String) = out.write(s.toByteArray(Charsets.UTF_8))
}
