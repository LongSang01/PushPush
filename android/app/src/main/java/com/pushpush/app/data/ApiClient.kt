package com.pushpush.app.data

import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import org.json.JSONArray
import org.json.JSONObject
import java.util.concurrent.TimeUnit

class ApiException(val httpCode: Int, message: String) : Exception(message)

class ApiClient {
    private val jsonType = "application/json; charset=utf-8".toMediaType()

    val http: OkHttpClient = OkHttpClient.Builder()
        .connectTimeout(10, TimeUnit.SECONDS)
        .readTimeout(15, TimeUnit.SECONDS)
        .callTimeout(20, TimeUnit.SECONDS)
        .build()

    data class PairResult(
        val deviceId: Long,
        val deviceToken: String,
        val name: String,
        val pingIntervalSec: Int,
        val popupPerMin: Int
    )

    data class SyncResult(val messages: List<LocalMessage>, val latestSeq: Long)

    fun pair(serverUrl: String, code: String, deviceName: String): PairResult {
        val body = JSONObject()
            .put("code", code)
            .put("device_name", deviceName)
            .toString().toRequestBody(jsonType)
        val req = Request.Builder()
            .url("$serverUrl/v1/pair")
            .post(body)
            .build()
        http.newCall(req).execute().use { resp ->
            val text = resp.body?.string().orEmpty()
            if (!resp.isSuccessful) {
                throw ApiException(resp.code, extractErr(text) ?: "配对失败 (HTTP ${resp.code})")
            }
            val obj = JSONObject(text)
            return PairResult(
                deviceId = obj.optLong("device_id", 0L),
                deviceToken = obj.getString("device_token"),
                name = obj.optString("name", deviceName),
                pingIntervalSec = obj.optInt("ping_interval_sec", 300),
                popupPerMin = obj.optInt("popup_per_min", 30)
            )
        }
    }

    fun sync(serverUrl: String, token: String, since: Long, limit: Int = 200): SyncResult {
        val req = Request.Builder()
            .url("$serverUrl/v1/sync?since=$since&limit=$limit")
            .header("Authorization", "Bearer $token")
            .get()
            .build()
        http.newCall(req).execute().use { resp ->
            val text = resp.body?.string().orEmpty()
            if (!resp.isSuccessful) {
                throw ApiException(resp.code, extractErr(text) ?: "同步失败 (HTTP ${resp.code})")
            }
            val obj = JSONObject(text)
            val arr = obj.optJSONArray("messages") ?: JSONArray()
            val list = ArrayList<LocalMessage>(arr.length())
            for (i in 0 until arr.length()) {
                list.add(parseRemote(arr.getJSONObject(i)))
            }
            return SyncResult(list, obj.optLong("latest_seq", since))
        }
    }

    fun postAck(serverUrl: String, token: String, items: List<PendingAck>): Boolean {
        if (items.isEmpty()) return true
        return try {
            val arr = JSONArray()
            for (it in items.take(500)) {
                arr.put(JSONObject().put("seq", it.seq).put("flags", it.flags).put("via", it.via))
            }
            val body = JSONObject().put("items", arr).toString().toRequestBody(jsonType)
            val req = Request.Builder()
                .url("$serverUrl/v1/ack")
                .header("Authorization", "Bearer $token")
                .post(body)
                .build()
            http.newCall(req).execute().use { resp ->
                resp.isSuccessful
            }
        } catch (e: Exception) {
            android.util.Log.w("PushPush", "postAck failed: ${e.javaClass.simpleName}: ${e.message}")
            false
        }
    }

    fun parseRemote(o: JSONObject): LocalMessage = LocalMessage(
        seq = o.getLong("seq"),
        id = o.optString("id", ""),
        title = o.optString("title", "通知"),
        body = o.optString("body", ""),
        priority = o.optInt("priority", 3),
        tag = o.optString("tag", ""),
        clickUrl = o.optString("click_url", ""),
        createdAt = o.optLong("created_at", System.currentTimeMillis())
    )

    private fun extractErr(text: String): String? = try {
        JSONObject(text).optJSONObject("error")?.optString("message")?.takeIf { it.isNotBlank() }
    } catch (_: Exception) {
        null
    }
}
