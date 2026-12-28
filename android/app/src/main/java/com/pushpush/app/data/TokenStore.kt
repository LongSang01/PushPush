package com.pushpush.app.data

import android.content.Context
import android.content.SharedPreferences
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Base64
import java.security.KeyStore
import java.security.SecureRandom
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/**
 * 使用 Android Keystore 硬件支持的 AES-256-GCM 加密存储设备 Token，
 * 数据库与备份中均不落明文（allowBackup=false 已同步关闭备份）。
 */
class TokenStore(context: Context) {
    private val prefs: SharedPreferences =
        context.getSharedPreferences("secure_prefs", Context.MODE_PRIVATE)
    private val plain: SharedPreferences =
        context.getSharedPreferences("app_state", Context.MODE_PRIVATE)

    companion object {
        private const val KEY_ALIAS = "pushpush_keystore_v1"
        private const val PREF_TOKEN_ENC = "token_enc"
        private const val PREF_DEVICE_ID = "device_id"
        private const val PREF_DEVICE_NAME = "device_name"
        private const val PREF_SERVER = "server_url"
        const val PREF_LAST_SEQ = "last_seq"
        private const val PREF_CURSOR_INIT = "cursor_init"
        private const val PREF_INTENT_NONCE = "intent_nonce"
        const val PREF_PING_SEC = "ping_interval_sec"
        const val PREF_POPUP_PER_MIN = "popup_per_min"
        private const val PREF_FG_KEEPALIVE = "fg_keepalive_enabled"
        private const val PREF_A11Y_KEEPALIVE = "a11y_keepalive_enabled"
        private val nonceLock = Any()
    }

    private fun getSecretKey(): SecretKey {
        val ks = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        (ks.getEntry(KEY_ALIAS, null) as? KeyStore.SecretKeyEntry)?.let { return it.secretKey }
        val kg = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore")
        kg.init(
            KeyGenParameterSpec.Builder(KEY_ALIAS, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256)
                .setUserAuthenticationRequired(false)
                .build()
        )
        return kg.generateKey()
    }

    private fun encrypt(plainText: String): String {
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, getSecretKey())
        val iv = cipher.iv
        val data = cipher.doFinal(plainText.toByteArray(Charsets.UTF_8))
        val combined = ByteArray(iv.size + data.size)
        System.arraycopy(iv, 0, combined, 0, iv.size)
        System.arraycopy(data, 0, combined, iv.size, data.size)
        return Base64.encodeToString(combined, Base64.NO_WRAP)
    }

    private fun decrypt(encoded: String): String? {
        return try {
            val raw = Base64.decode(encoded, Base64.NO_WRAP)
            if (raw.size < 29) return null
            val iv = raw.copyOfRange(0, 12)
            val data = raw.copyOfRange(12, raw.size)
            val cipher = Cipher.getInstance("AES/GCM/NoPadding")
            cipher.init(Cipher.DECRYPT_MODE, getSecretKey(), GCMParameterSpec(128, iv))
            String(cipher.doFinal(data), Charsets.UTF_8)
        } catch (_: Exception) {
            null
        }
    }

    fun saveSession(serverUrl: String, token: String, deviceId: Long, name: String) {
        prefs.edit()
            .putString(PREF_TOKEN_ENC, encrypt(token))
            .putString(PREF_SERVER, normalizeServer(serverUrl))
            .putLong(PREF_DEVICE_ID, deviceId)
            .putString(PREF_DEVICE_NAME, name)
            .apply()
        plain.edit()
            .putLong(PREF_LAST_SEQ, 0L)
            .putBoolean(PREF_CURSOR_INIT, false)
            .apply()
    }

    fun getToken(): String? = prefs.getString(PREF_TOKEN_ENC, null)?.let { decrypt(it) }

    fun getServerUrl(): String? = prefs.getString(PREF_SERVER, null)

    fun getDeviceId(): Long = prefs.getLong(PREF_DEVICE_ID, 0L)
    fun getDeviceName(): String = prefs.getString(PREF_DEVICE_NAME, "") ?: ""

    fun isBound(): Boolean = !getServerUrl().isNullOrEmpty() && prefs.getString(PREF_TOKEN_ENC, null) != null

    fun getLastSeq(): Long = plain.getLong(PREF_LAST_SEQ, 0L)
    fun setLastSeq(seq: Long) {
        plain.edit()
            .putLong(PREF_LAST_SEQ, if (seq > getLastSeq()) seq else getLastSeq())
            .putBoolean(PREF_CURSOR_INIT, true)
            .apply()
    }

    fun isCursorInitialized(): Boolean = plain.getBoolean(PREF_CURSOR_INIT, false)

    fun getIntentNonce(): String = synchronized(nonceLock) {
        prefs.getString(PREF_INTENT_NONCE, null)?.takeIf { it.isNotEmpty() }?.let { return it }
        val bytes = ByteArray(32).also { SecureRandom().nextBytes(it) }
        val chars = CharArray(bytes.size * 2)
        val hex = "0123456789abcdef"
        for (i in bytes.indices) {
            val v = bytes[i].toInt() and 0xff
            chars[i * 2] = hex[v ushr 4]
            chars[i * 2 + 1] = hex[v and 0x0f]
        }
        String(chars).also { prefs.edit().putString(PREF_INTENT_NONCE, it).apply() }
    }

    fun getPingIntervalSec(): Int = plain.getInt(PREF_PING_SEC, 300).coerceIn(30, 3600)
    fun setPingIntervalSec(sec: Int) {
        plain.edit().putInt(PREF_PING_SEC, sec.coerceIn(30, 3600)).apply()
    }

    fun getPopupPerMin(): Int = plain.getInt(PREF_POPUP_PER_MIN, 30).coerceIn(1, 1000)
    fun setPopupPerMin(n: Int) {
        plain.edit().putInt(PREF_POPUP_PER_MIN, n.coerceIn(1, 1000)).apply()
    }

    /** 通知保活（前台服务常驻通知），默认开启以保持最强实时性。 */
    fun isFgKeepAlive(): Boolean = plain.getBoolean(PREF_FG_KEEPALIVE, true)
    fun setFgKeepAlive(v: Boolean) {
        plain.edit().putBoolean(PREF_FG_KEEPALIVE, v).apply()
    }

    /** 无障碍保活（无障碍服务绑定 + TYPE_ACCESSIBILITY_OVERLAY 1x1 窗口），默认关闭。 */
    fun isA11yKeepAlive(): Boolean = plain.getBoolean(PREF_A11Y_KEEPALIVE, false)
    fun setA11yKeepAlive(v: Boolean) {
        plain.edit().putBoolean(PREF_A11Y_KEEPALIVE, v).apply()
    }

    fun clear() {
        // clear() 会一并清除设置项，下次配对恢复默认保活策略
        prefs.edit().clear().apply()
        plain.edit().clear().apply()
    }

    private fun normalizeServer(url: String): String {
        var s = url.trim().trimEnd('/')
        if (!s.contains("://")) s = "https://$s"
        return s
    }
}
