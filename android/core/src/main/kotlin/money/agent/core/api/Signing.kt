package money.agent.core.api

import java.math.BigInteger
import java.security.MessageDigest
import java.security.interfaces.ECPublicKey

/** Signs request bytes. On the phone this is the Android Keystore P-256 key (SHA256withECDSA, DER). */
fun interface Signer {
    fun sign(data: ByteArray): ByteArray
}

object Signing {
    /** The exact string from docs/api.md: METHOD, PATH?QUERY, unix seconds, hex sha256 of the body. */
    fun signingString(method: String, pathAndQuery: String, unixSeconds: Long, body: ByteArray): String =
        listOf(method.uppercase(), pathAndQuery, unixSeconds.toString(), sha256Hex(body)).joinToString("\n")

    fun sha256Hex(b: ByteArray): String =
        MessageDigest.getInstance("SHA-256").digest(b).joinToString("") { "%02x".format(it) }

    /** The 65-byte uncompressed point (0x04 || X || Y) the backend stores for key_alg p256. */
    fun uncompressedPoint(key: ECPublicKey): ByteArray {
        require(key.params.curve.field.fieldSize == 256) { "not a P-256 key" }
        val out = ByteArray(65)
        out[0] = 4
        fixed32(key.w.affineX).copyInto(out, 1)
        fixed32(key.w.affineY).copyInto(out, 33)
        return out
    }

    private fun fixed32(n: BigInteger): ByteArray {
        val b = n.toByteArray() // big-endian, may carry a sign byte or be short
        return when {
            b.size == 32 -> b
            b.size > 32 -> b.copyOfRange(b.size - 32, b.size)
            else -> ByteArray(32 - b.size) + b
        }
    }
}
