package com.pushpush.app.service

import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Build
import android.os.Handler
import android.os.IBinder
import android.os.Looper
import android.os.PowerManager
import androidx.core.app.NotificationCompat
import androidx.core.content.ContextCompat
import com.pushpush.app.R
import com.pushpush.app.data.ApiClient
import com.pushpush.app.data.ApiException
import com.pushpush.app.data.DbHelper
import com.pushpush.app.data.LocalMessage
import com.pushpush.app.data.PendingAck
import com.pushpush.app.data.TokenStore
import com.pushpush.app.ui.MainActivity
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import org.json.JSONArray
import org.json.JSONObject
import java.util.LinkedHashMap
import java.util.Random
import java.util.concurrent.ExecutorService
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

class SubscriberService : Service() {

    companion object {
        const val CHANNEL_SERVICE = "service_channel"
        private const val NOTIF_SERVICE_ID = 2586
        const val ACTION_OPEN_MSG = "com.pushpush.app.action.OPEN_MSG"
        const val ACTION_MESSAGES_UPDATED = "com.pushpush.app.action.MESSAGES_UPDATED"
        const val EXTRA_INTENT_NONCE = "com.pushpush.app.extra.INTENT_NONCE"
        private const val EXTRA_RESET_AUTH = "com.pushpush.app.extra.RESET_AUTH"

        const val FLAG_ARRIVED = 1
        const val FLAG_DISPLAYED = 2
        const val FLAG_CLICKED = 4
        const val FLAG_DISMISSED = 8

        @Volatile var instance: SubscriberService? = null
        @Volatile var statusText: String = "未启动"
        @Volatile var isOnline: Boolean = false

        fun start(ctx: Context, resetAuth: Boolean = false) {
            val i = Intent(ctx, SubscriberService::class.java)
            if (resetAuth) i.putExtra(EXTRA_RESET_AUTH, true)
            if (TokenStore(ctx.applicationContext).isFgKeepAlive()) {
                try {
                    ContextCompat.startForegroundService(ctx, i)
                    return
                } catch (e: Exception) {
                    android.util.Log.w("PushPush", "startForegroundService failed, try normal start: ${e.message}")
                }
            }
            try {
                ctx.startService(i)
            } catch (e: Exception) {
                // Android 12+ 后台启动限制（未加入电池白名单时）：交给 Worker 兜底同步并稍后重试
                android.util.Log.w("PushPush", "startService restricted: ${e.javaClass.simpleName}: ${e.message}")
                KeepAliveWorker.enqueueNow(ctx.applicationContext)
            }
        }
    }

    private lateinit var mainHandler: Handler
    private lateinit var ioExecutor: ExecutorService
    private lateinit var store: TokenStore
    private lateinit var db: DbHelper
    private val api = ApiClient()

    private var ws: WebSocket? = null
    private var connecting = false
    private var connectGen = 0
    private var backoffAttempt = 0
    private var lastNotifText: String? = null
    private var pingClient: OkHttpClient? = null
    private var clientPingSec = -1
    @Volatile private var authInvalid = false
    private var networkCallbackRegistered = false
    private val syncing = AtomicBoolean(false)
    private val random = Random()

    private val reconnectRunnable = Runnable { connectSocket() }
    private val deferredFlushRunnable = Runnable { flushDeferredOverWs() }

    private val networkRecheckRunnable = Runnable { networkRecheck() }

    private val networkCallback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) {
            mainHandler.post { scheduleNetworkRecheck(2_000L) }
        }

        override fun onLost(network: Network) {
            mainHandler.post { scheduleNetworkRecheck(1_000L) }
        }
    }

    private fun scheduleNetworkRecheck(delayMs: Long) {
        // 合并短时间内的网络回调（移动中基站/Wi-Fi 切换会连发回调），不取消已排期的重连退避
        mainHandler.removeCallbacks(networkRecheckRunnable)
        mainHandler.postDelayed(networkRecheckRunnable, delayMs)
    }

    /** 统一在主线程单队列里评估“当前时刻”的网络与连接状态，避免过期 onLost 回调误杀新连接。 */
    private fun networkRecheck() {
        if (authInvalid || !store.isBound()) return
        if (!isNetworkAvailable()) {
            closeSocketQuietly()
            mainHandler.removeCallbacks(reconnectRunnable)
            isOnline = false
            statusText = "无网络，等待网络恢复"
            updateServiceNotification(statusText)
            return
        }
        // 仅在既无连接也无进行中的握手时重连，并保留退避间隔
        if (ws == null && !connecting) {
            connectSocket()
        }
    }

    override fun onCreate() {
        super.onCreate()
        instance = this
        mainHandler = Handler(Looper.getMainLooper())
        ioExecutor = Executors.newSingleThreadExecutor()
        store = TokenStore(this)
        db = DbHelper(this)

        applyKeepAliveMode()
        if (store.isBound()) {
            KeepAliveWorker.schedule(this)
            KeepAliveAlarm.scheduleNext(this)
        } else {
            KeepAliveWorker.cancel(this)
            KeepAliveAlarm.cancel(this)
        }
        registerNetworkCallbackSafe()
        ioExecutor.execute {
            try { db.markOldPrune() } catch (e: Exception) {
                android.util.Log.w("PushPush", "prune failed: ${e.javaClass.simpleName}: ${e.message}")
            }
        }

        if (store.isBound()) {
            mainHandler.post { connectSocket() }
        } else {
            statusText = "未绑定设备"
            updateServiceNotification("未绑定设备，请打开 App 配对")
        }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        // 配对成功重新拉起服务时允许清除凭证失效状态；普通系统重启不重置
        if (intent?.getBooleanExtra(EXTRA_RESET_AUTH, false) == true) authInvalid = false
        // 根据当前“通知保活”开关实时决定进入前台（常驻通知）或纯后台无通知模式
        applyKeepAliveMode()
        if (store.isBound()) {
            KeepAliveAlarm.scheduleNext(this)
        }
        if (store.isBound() && ws == null && !authInvalid) {
            mainHandler.post { connectSocket() }
        }
        return START_STICKY
    }

    fun isAuthInvalid(): Boolean = authInvalid

    /** 有新消息入库时通知前台界面按需刷新，避免界面定时全量轮询数据库。 */
    private fun notifyMessagesUpdated() {
        try {
            applicationContext.sendBroadcast(Intent(ACTION_MESSAGES_UPDATED).setPackage(packageName))
        } catch (e: Exception) {
            android.util.Log.w("PushPush", "notify UI update failed: ${e.message}")
        }
    }

    /** 设置变更时立即热生效：关闭通知保活时直接退出前台并移除常驻通知，现有 WSS 连接不中断。 */
    fun applyKeepAliveSettings() {
        mainHandler.post { applyKeepAliveMode() }
    }

    private fun applyKeepAliveMode() {
        KeepAliveAccessibilityService.sync(this)
        if (store.isFgKeepAlive()) {
            try {
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                    startForeground(
                        NOTIF_SERVICE_ID,
                        buildServiceNotification(statusText),
                        android.content.pm.ServiceInfo.FOREGROUND_SERVICE_TYPE_REMOTE_MESSAGING
                    )
                } else {
                    startForeground(NOTIF_SERVICE_ID, buildServiceNotification(statusText))
                }
            } catch (e: Exception) {
                android.util.Log.w("PushPush", "startForeground failed: ${e.javaClass.simpleName}: ${e.message}")
            }
        } else {
            try {
                // STOP_FOREGROUND_REMOVE = 1：退出前台并移除通知，Service 与当前 WS 连接继续运行
                stopForeground(Service.STOP_FOREGROUND_REMOVE)
            } catch (_: Exception) {
                try { @Suppress("DEPRECATION") stopForeground(true) } catch (_: Exception) {}
            }
            try {
                getSystemService(NotificationManager::class.java)?.cancel(NOTIF_SERVICE_ID)
            } catch (_: Exception) {}
        }
    }

    /** 供 KeepAliveWorker 调用：在主线程上检查连接状态，仅在无连接且无进行中握手时尝试重连。 */
    fun healthCheckFromWorker() {
        if (authInvalid) return
        mainHandler.post {
            if (authInvalid || !store.isBound() || !isNetworkAvailable()) return@post
            if (ws == null && !connecting) {
                connectSocket()
            }
        }
    }

    override fun onBind(intent: Intent?): IBinder? = null

    fun reconnectNow() {
        mainHandler.post {
            authInvalid = false
            backoffAttempt = 0
            mainHandler.removeCallbacks(reconnectRunnable)
            connectSocket()
        }
    }

    /** 延迟类事件（如滑掉通知）先进本地库，30 秒内合并搭车通过现有 WSS 发送，不为它单独唤醒射频。 */
    fun onDeferredAck(seq: Long, flags: Int, via: Int) {
        if (seq <= 0) return
        ioExecutor.execute {
            try {
                db.upsertPendingAck(seq, flags, via)
            } catch (e: Exception) {
                android.util.Log.w("PushPush", "deferred ack save failed: ${e.javaClass.simpleName}: ${e.message}")
                return@execute
            }
            mainHandler.post {
                if (flags and FLAG_DISMISSED != 0) {
                    mainHandler.removeCallbacks(deferredFlushRunnable)
                    mainHandler.postDelayed(deferredFlushRunnable, 30_000L)
                }
            }
        }
    }

    /** 用户点击通知等即时事件：WS 在线直接搭车发，离线落本地队列。 */
    fun onImmediateAck(seq: Long, flags: Int, via: Int) {
        if (seq <= 0) return
        mainHandler.post {
            val sent = sendWsAck(seq, flags, via)
            if (!sent) {
                ioExecutor.execute {
                    try { db.upsertPendingAck(seq, flags, via) } catch (e: Exception) {
                        android.util.Log.w("PushPush", "ack save failed: ${e.javaClass.simpleName}: ${e.message}")
                    }
                }
            }
        }
    }

    override fun onTaskRemoved(rootIntent: Intent?) {
        super.onTaskRemoved(rootIntent)
        // 划掉最近任务后按当前保活模式短延时拉起，并补充 WorkManager 兜底巡检
        if (!store.isBound()) return
        KeepAliveWorker.enqueueNow(this)
        KeepAliveAlarm.scheduleNext(this, 3_000L)
    }

    override fun onDestroy() {
        super.onDestroy()
        instance = null
        mainHandler.removeCallbacksAndMessages(null)
        closeSocketQuietly()
        unregisterNetworkCallbackSafe()
        ioExecutor.shutdownNow()
        isOnline = false
        if (!store.isA11yKeepAlive() || !store.isBound()) KeepAliveAccessibilityService.sync(applicationContext)
    }

    // ---------------- 网络与连接状态机 ----------------

    private fun isNetworkAvailable(): Boolean {
        return try {
            val cm = getSystemService(ConnectivityManager::class.java) ?: return true
            val n = cm.activeNetwork ?: return false
            val caps = cm.getNetworkCapabilities(n) ?: return false
            caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
        } catch (_: SecurityException) {
            true
        }
    }

    private fun registerNetworkCallbackSafe() {
        try {
            val cm = getSystemService(ConnectivityManager::class.java) ?: return
            cm.registerDefaultNetworkCallback(networkCallback)
            networkCallbackRegistered = true
        } catch (_: Exception) {}
    }

    private fun unregisterNetworkCallbackSafe() {
        if (!networkCallbackRegistered) return
        try {
            (getSystemService(ConnectivityManager::class.java))?.unregisterNetworkCallback(networkCallback)
        } catch (_: Exception) {}
        networkCallbackRegistered = false
    }

    private fun closeSocketQuietly() {
        connectGen++
        connecting = false
        val old = ws
        ws = null
        // 直接 cancel 立即释放底层连接与 OkHttp 关闭定时任务；延迟回调均由 connectGen 丢弃
        try { old?.cancel() } catch (_: Exception) {}
    }

    private fun connectSocket() {
        mainHandler.removeCallbacks(reconnectRunnable)
        if (authInvalid) return
        if (!store.isBound()) {
            statusText = "未绑定设备"
            updateServiceNotification(statusText)
            return
        }
        if (!isNetworkAvailable()) {
            isOnline = false
            statusText = "无网络，等待网络恢复"
            updateServiceNotification(statusText)
            return // 无网时不启动重连定时器，等网络回调
        }

        closeSocketQuietly()
        connecting = true
        val gen = connectGen
        val pingSec = store.getPingIntervalSec()
        if (pingClient == null || clientPingSec != pingSec) {
            pingClient = api.http.newBuilder().pingInterval(pingSec.toLong(), TimeUnit.SECONDS).build()
            clientPingSec = pingSec
        }
        val client = pingClient!!
        val server = (store.getServerUrl() ?: return).trimEnd('/')
        val wsUrl = when {
            server.startsWith("https://") -> server.replaceFirst("https://", "wss://")
            server.startsWith("http://") -> server.replaceFirst("http://", "ws://")
            else -> server
        }

        statusText = "连接中…"
        isOnline = false
        updateServiceNotification(statusText)

        try {
            val req = Request.Builder()
                .url("$wsUrl/v1/ws")
                .header("Authorization", "Bearer ${store.getToken()}")
                .build()
            connecting = true
            ws = client.newWebSocket(req, object : WebSocketListener() {
                override fun onOpen(webSocket: WebSocket, response: Response) {
                    mainHandler.post {
                        if (gen != connectGen) return@post
                        connecting = false
                        isOnline = true
                        backoffAttempt = 0
                        statusText = "已连接"
                        updateServiceNotification(statusText)
                    }
                }

                override fun onMessage(webSocket: WebSocket, text: String) {
                    mainHandler.post {
                        if (gen != connectGen) return@post
                        handleFrame(text)
                    }
                }

                override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
                    mainHandler.post {
                        if (gen != connectGen) return@post
                        try { webSocket.close(code, null) } catch (_: Exception) {}
                        handleSocketEnded(gen, "服务端关闭连接 ($code)")
                    }
                }

                override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                    mainHandler.post {
                        if (gen != connectGen) return@post
                        handleSocketEnded(gen, "连接已关闭 ($code)")
                    }
                }

                override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                    android.util.Log.w("PushPush", "ws failure: ${t.javaClass.simpleName}: ${t.message}, http=${response?.code}")
                    mainHandler.post {
                        if (gen != connectGen) return@post
                        val code = response?.code ?: 0
                        if (code == 401 || code == 403) {
                            markAuthInvalid()
                            return@post
                        }
                        handleSocketEnded(gen, "连接异常，准备重连")
                    }
                }
            })
        } catch (e: Exception) {
            android.util.Log.w("PushPush", "ws connect failed: ${e.javaClass.simpleName}: ${e.message}")
            handleSocketEnded(gen, "连接异常，准备重连")
        }
    }

    private fun handleSocketEnded(gen: Int, reason: String) {
        if (gen != connectGen) return
        if (ws == null && !connecting && !isOnline) return // 同一轮连接的结束回调只处理一次
        ws = null
        connecting = false
        isOnline = false
        statusText = reason
        updateServiceNotification(reason)
        scheduleReconnect()
    }

    private fun markAuthInvalid() {
        authInvalid = true
        mainHandler.removeCallbacks(reconnectRunnable)
        closeSocketQuietly()
        isOnline = false
        statusText = "凭证已失效，请重新配对"
        updateServiceNotification(statusText)
    }

    private fun scheduleReconnect() {
        if (authInvalid || !store.isBound()) return
        if (!isNetworkAvailable()) {
            statusText = "无网络，等待网络恢复"
            updateServiceNotification(statusText)
            return
        }
        mainHandler.removeCallbacks(reconnectRunnable)
        val exp = backoffAttempt.coerceIn(0, 6)
        val capMs = minOf(60_000L, 1000L shl exp) // 1s,2s,4s,8s,16s,32s,60s 封顶
        // Full Jitter 全随机退避
        val delayMs = if (capMs <= 1000L) random.nextInt(500, 1000).toLong() else random.nextLong(capMs / 3, capMs)
        backoffAttempt++
        statusText = "断线，${(delayMs + 500) / 1000}s 后重连"
        updateServiceNotification(statusText)
        mainHandler.postDelayed(reconnectRunnable, delayMs)
    }

    // ---------------- 帧处理与消息入库/通知 ----------------

    private fun handleFrame(text: String) {
        try {
            val obj = JSONObject(text)
            when (obj.optString("type")) {
                "hello" -> {
                    val latest = obj.optLong("latest_seq", 0L)
                    val pingSec = obj.optInt("ping_interval_sec", store.getPingIntervalSec())
                    store.setPopupPerMin(obj.optInt("popup_per_min", 30))
                    // 新配对设备以服务端当前 latest_seq 为起点，只收新消息、不给历史消息补报到达
                    if (!store.isCursorInitialized()) store.setLastSeq(latest)
                    triggerSyncAndFlush(latest)
                    if (pingSec in 30..3600 && pingSec != store.getPingIntervalSec()) {
                        store.setPingIntervalSec(pingSec)
                        // 心跳参数变化需要重建带新 pingInterval 的 WS 客户端
                        mainHandler.removeCallbacks(reconnectRunnable)
                        mainHandler.postDelayed({ connectSocket() }, 500L)
                    }
                }
                "config" -> {
                    store.setPopupPerMin(obj.optInt("popup_per_min", store.getPopupPerMin()))
                    val pingSec = obj.optInt("ping_interval_sec", store.getPingIntervalSec())
                    if (pingSec in 30..3600 && pingSec != store.getPingIntervalSec()) {
                        store.setPingIntervalSec(pingSec)
                        mainHandler.removeCallbacks(reconnectRunnable)
                        mainHandler.postDelayed({ connectSocket() }, 500L)
                    }
                }
                "msg" -> {
                    val m = api.parseRemote(obj)
                    handleIncoming(m, via = 1)
                }
            }
        } catch (e: Exception) {
            android.util.Log.w("PushPush", "handle frame failed: ${e.javaClass.simpleName}: ${e.message}")
        }
    }

    private fun handleIncoming(m: LocalMessage, via: Int) {
        val lock = acquireShortWakeLock()
        try {
            ioExecutor.execute {
                try {
                    val isNew = db.insertMessageIfAbsent(m)
                    store.setLastSeq(m.seq)
                    if (isNew) notifyMessagesUpdated()
                    mainHandler.post {
                        try {
                            if (isNew) {
                                val shown = showMessageNotification(m, via)
                                val flags = FLAG_ARRIVED or (if (shown) FLAG_DISPLAYED else 0)
                                val saveOffline = {
                                    ioExecutor.execute {
                                        try { db.upsertPendingAck(m.seq, flags, via) } catch (e: Exception) {
                                            android.util.Log.w("PushPush", "ack save failed: ${e.javaClass.simpleName}: ${e.message}")
                                        }
                                    }
                                }
                                if (via == 1) {
                                    // 在已唤醒的 WSS 上立刻回 ACK，零额外射频唤醒
                                    if (!sendWsAck(m.seq, flags, via)) saveOffline()
                                } else {
                                    saveOffline()
                                }
                            }
                        } catch (e: Exception) {
                            android.util.Log.w("PushPush", "incoming post failed: ${e.javaClass.simpleName}: ${e.message}")
                        } finally {
                            releaseWakeLock(lock)
                        }
                    }
                } catch (e: Exception) {
                    android.util.Log.w("PushPush", "incoming db failed: ${e.javaClass.simpleName}: ${e.message}")
                    releaseWakeLock(lock)
                }
            }
        } catch (e: Exception) {
            android.util.Log.w("PushPush", "incoming schedule failed: ${e.javaClass.simpleName}: ${e.message}")
            releaseWakeLock(lock)
        }
    }

    private fun sendWsAck(seq: Long, flags: Int, via: Int): Boolean {
        val socket = ws ?: return false
        val frame = JSONObject()
            .put("type", "ack")
            .put("seq", seq)
            .put("flags", flags)
            .put("via", via)
            .toString()
        return try { socket.send(frame) } catch (_: Exception) { false }
    }

    private fun flushDeferredOverWs() {
        if (authInvalid || ws == null) return
        ioExecutor.execute {
            val rows = try {
                db.getPendingAcks(200)
            } catch (e: Exception) {
                android.util.Log.w("PushPush", "read deferred acks failed: ${e.javaClass.simpleName}: ${e.message}")
                return@execute
            }
            if (rows.isEmpty()) return@execute
            mainHandler.post {
                try {
                    val socket = ws ?: return@post
                    if (authInvalid) return@post
                    val items = JSONArray()
                    for (r in rows) {
                        items.put(JSONObject().put("seq", r.seq).put("flags", r.flags).put("via", r.via))
                    }
                    val payload = JSONObject().put("type", "ack_batch").put("items", items).toString()
                    val sent = try { socket.send(payload) } catch (_: Exception) { false }
                    if (sent) {
                        // ws.send 仅表示进入 OkHttp 发送队列；保留 60 秒且期间 WS 仍在线才清理，
                        // 若连接断开或服务销毁则保留重发（服务端 ACK 幂等合并，重发安全）。
                        mainHandler.postDelayed({
                            if (ws === socket && isOnline && !authInvalid) {
                                try {
                                    ioExecutor.execute {
                                        try { db.deletePendingAcks(rows.map { it.seq }) } catch (e: Exception) {
                                            android.util.Log.w("PushPush", "delete deferred acks failed: ${e.message}")
                                        }
                                    }
                                } catch (_: Exception) {}
                            }
                        }, 60_000L)
                    }
                } catch (e: Exception) {
                    android.util.Log.w("PushPush", "flush deferred failed: ${e.javaClass.simpleName}: ${e.message}")
                }
            }
        }
    }

    /**
     * 连接成功后补齐断线期间遗漏的消息，并分批 HTTP 确认暂存与补拉统计（服务端幂等合并，重发安全）。
     * knownLatestSeq >= 0 时（来自 WS hello 的 latest_seq）若本地游标已追平则跳过空 HTTP 拉取，减少射频唤醒；
     * 本地暂存 ACK 上报不受跳过影响照常执行。
     */
    private fun triggerSyncAndFlush(knownLatestSeq: Long = -1L) {
        if (authInvalid || !syncing.compareAndSet(false, true)) return
        try {
            ioExecutor.execute {
                val merged = LinkedHashMap<Long, PendingAck>()
                try {
                    val server = store.getServerUrl() ?: return@execute
                    val token = store.getToken() ?: return@execute

                    // 分批游标读取离线期间暂存的 ACK（上限 5 万条）
                    var afterSeq = 0L
                    var readCount = 0
                    while (readCount < 50_000) {
                        val rows = db.getPendingAcks(1000, afterSeq)
                        if (rows.isEmpty()) break
                        for (p in rows) {
                            val prev = merged[p.seq]
                            merged[p.seq] = if (prev != null) prev.copy(flags = prev.flags or p.flags) else p
                        }
                        afterSeq = rows.last().seq
                        readCount += rows.size
                        if (rows.size < 1000) break
                    }

                    // 2. 分页拉取本地游标之后的消息（游标已追平服务端 hello 已知 latest_seq 时直接跳过，省一次空 HTTP）
                    var pages = 0
                    var authFailed = false
                    var insertedNew = 0
                    var latestBound = knownLatestSeq
                    while (pages < 15 && !authInvalid) {
                        val cur = store.getLastSeq()
                        if (latestBound >= 0L && cur >= latestBound) break
                        val res = try {
                            api.sync(server, token, cur, 200)
                        } catch (e: ApiException) {
                            if (e.httpCode == 401 || e.httpCode == 403) {
                                authFailed = true
                                mainHandler.post { markAuthInvalid() }
                            } else {
                                android.util.Log.w("PushPush", "sync http ${e.httpCode}")
                            }
                            break
                        } catch (e: Exception) {
                            android.util.Log.w("PushPush", "sync failed: ${e.javaClass.simpleName}: ${e.message}")
                            break
                        }
                        pages++
                        latestBound = maxOf(latestBound, res.latestSeq)
                        for (rm in res.messages) {
                            val isNew = db.insertMessageIfAbsent(rm)
                            store.setLastSeq(rm.seq)
                            if (isNew) {
                                insertedNew++
                                // 超过 10 分钟的离线旧消息只静默入库，不连续响铃轰炸
                                val shown = try {
                                    if (System.currentTimeMillis() - rm.createdAt < 10 * 60_000L) {
                                        showMessageNotification(rm, via = 2)
                                    } else false
                                } catch (_: Exception) { false }
                                val flags = FLAG_ARRIVED or (if (shown) FLAG_DISPLAYED else 0)
                                val prev = merged[rm.seq]
                                merged[rm.seq] = if (prev != null) {
                                    prev.copy(flags = prev.flags or flags, via = 1)
                                } else PendingAck(rm.seq, flags, 2)
                            }
                        }
                        val nowLast = store.getLastSeq()
                        if (nowLast >= res.latestSeq || res.messages.size < 200) break
                    }
                    if (insertedNew > 0) notifyMessagesUpdated()

                    // 每批最多 500 条循环 HTTP ACK；失败批次及未发送批次回存 outbox 后终止本轮
                    if (!authFailed && !authInvalid && merged.isNotEmpty()) {
                        val all = merged.values.toList()
                        var index = 0
                        while (index < all.size) {
                            val batch = all.subList(index, minOf(index + 500, all.size))
                            val ok = try {
                                api.postAck(server, token, batch)
                            } catch (_: Exception) { false }
                            if (ok) {
                                db.deletePendingAcks(batch.map { it.seq })
                            } else {
                                persistPendingAcks(all.subList(index, all.size))
                                break
                            }
                            index += batch.size
                        }
                    }
                } catch (e: Exception) {
                    android.util.Log.w("PushPush", "sync flush error: ${e.javaClass.simpleName}: ${e.message}")
                    // 异常中断时把已合并的统计尽力回存，重发由服务端幂等合并保证安全
                    persistPendingAcks(merged.values)
                } finally {
                    syncing.set(false)
                }
            }
        } catch (e: Exception) {
            syncing.set(false)
            android.util.Log.w("PushPush", "sync schedule failed: ${e.javaClass.simpleName}: ${e.message}")
        }
    }

    private fun persistPendingAcks(acks: Iterable<PendingAck>) {
        for (p in acks) {
            try {
                db.upsertPendingAck(p.seq, p.flags, p.via)
            } catch (e: Exception) {
                android.util.Log.w("PushPush", "persist ack failed: ${e.javaClass.simpleName}: ${e.message}")
                break
            }
        }
    }

    // ---------------- 通知构建 ----------------

    private fun showMessageNotification(m: LocalMessage, via: Int): Boolean {
        return showPushMessageNotification(this, store, m, via)
    }

    private fun acquireShortWakeLock(): PowerManager.WakeLock? {
        return try {
            (getSystemService(POWER_SERVICE) as PowerManager)
                .newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "PushPush:msg")
                .apply { acquire(30_000L) } // 30 秒硬超时兜底自动释放
        } catch (_: Exception) { null }
    }

    private fun releaseWakeLock(lock: PowerManager.WakeLock?) {
        try {
            if (lock != null && lock.isHeld) lock.release()
        } catch (_: Exception) {}
    }

    // ---------------- 前台常驻通知 ----------------

    private fun buildServiceNotification(text: String): Notification {
        val pi = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        return NotificationCompat.Builder(this, CHANNEL_SERVICE)
            .setSmallIcon(R.drawable.ic_stat_bell)
            .setContentTitle(getString(R.string.service_running))
            .setContentText(text)
            .setOnlyAlertOnce(true)
            .setOngoing(true)
            .setContentIntent(pi)
            .build()
    }

    private fun updateServiceNotification(text: String) {
        if (!store.isFgKeepAlive()) return
        if (text == lastNotifText) return
        lastNotifText = text
        try {
            val nm = getSystemService(NotificationManager::class.java)
            nm?.notify(NOTIF_SERVICE_ID, buildServiceNotification(text))
        } catch (_: Exception) {}
    }
}
