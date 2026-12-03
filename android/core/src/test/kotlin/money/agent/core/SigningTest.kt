package money.agent.core

import money.agent.core.api.Signing
import java.security.KeyFactory
import java.security.KeyPairGenerator
import java.security.Signature
import java.security.interfaces.ECPublicKey
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECPoint
import java.security.spec.ECPublicKeySpec
import java.math.BigInteger
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertTrue

class SigningTest {
    @Test fun signingStringMatchesContract() {
        val s = Signing.signingString("post", "/events", 1733200000, "{}".toByteArray())
        assertEquals(
            "POST\n/events\n1733200000\n44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a",
            s,
        )
        // GET hashes the empty body.
        assertTrue(Signing.signingString("GET", "/proposals?status=pending", 1, ByteArray(0))
            .endsWith("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"))
    }

    @Test fun uncompressedPointRoundTrips() {
        repeat(20) {
            val kp = KeyPairGenerator.getInstance("EC").apply { initialize(ECGenParameterSpec("secp256r1")) }.generateKeyPair()
            val pub = kp.public as ECPublicKey
            val raw = Signing.uncompressedPoint(pub)
            assertEquals(65, raw.size)
            assertEquals(4, raw[0].toInt())
            val x = BigInteger(1, raw.copyOfRange(1, 33))
            val y = BigInteger(1, raw.copyOfRange(33, 65))
            val back = KeyFactory.getInstance("EC").generatePublic(ECPublicKeySpec(ECPoint(x, y), pub.params))
            // A signature made with the private key verifies against the key rebuilt from the bytes,
            // which is what the backend does with the registered public_key.
            val msg = Signing.signingString("POST", "/events", 1, "x".toByteArray()).toByteArray()
            val sig = Signature.getInstance("SHA256withECDSA").apply { initSign(kp.private); update(msg) }.sign()
            assertTrue(Signature.getInstance("SHA256withECDSA").apply { initVerify(back); update(msg) }.verify(sig))
        }
    }
}
