package money.agent.app.security

import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import money.agent.core.api.Signer
import money.agent.core.api.Signing
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.PrivateKey
import java.security.Signature
import java.security.interfaces.ECPublicKey
import java.security.spec.ECGenParameterSpec

/**
 * The device's P-256 signing key. It is generated inside the Android Keystore and never leaves it;
 * the backend stores the public half at registration (docs/api.md, key_alg p256).
 */
object DeviceKey {
    private const val ALIAS = "money-device-key"
    private const val PROVIDER = "AndroidKeyStore"

    private fun keyStore() = KeyStore.getInstance(PROVIDER).apply { load(null) }

    /** Makes a new key, replacing any earlier one. Called only when registering. */
    fun create(): ECPublicKey {
        val ks = keyStore()
        if (ks.containsAlias(ALIAS)) ks.deleteEntry(ALIAS)
        val gen = KeyPairGenerator.getInstance(KeyProperties.KEY_ALGORITHM_EC, PROVIDER)
        gen.initialize(
            KeyGenParameterSpec.Builder(ALIAS, KeyProperties.PURPOSE_SIGN)
                .setAlgorithmParameterSpec(ECGenParameterSpec("secp256r1"))
                .setDigests(KeyProperties.DIGEST_SHA256)
                .build(),
        )
        return gen.generateKeyPair().public as ECPublicKey
    }

    fun exists(): Boolean = keyStore().containsAlias(ALIAS)

    fun publicKeyBytes(key: ECPublicKey): ByteArray = Signing.uncompressedPoint(key)

    val signer: Signer = Signer { data ->
        val key = keyStore().getKey(ALIAS, null) as PrivateKey
        Signature.getInstance("SHA256withECDSA").run {
            initSign(key)
            update(data)
            sign() // ASN.1 DER, as the backend expects
        }
    }
}
