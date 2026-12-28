package com.pushpush.app.ui

import android.Manifest
import android.app.NotificationManager
import android.content.ActivityNotFoundException
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Color
import android.graphics.drawable.ColorDrawable
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.PowerManager
import android.provider.Settings
import android.view.LayoutInflater
import android.view.View
import android.view.ViewGroup
import android.widget.Button
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AlertDialog
import androidx.core.content.ContextCompat
import com.google.android.material.dialog.MaterialAlertDialogBuilder
import androidx.appcompat.app.AppCompatActivity
import androidx.recyclerview.widget.LinearLayoutManager
import androidx.recyclerview.widget.RecyclerView
import com.journeyapps.barcodescanner.ScanContract
import com.journeyapps.barcodescanner.ScanOptions
import com.pushpush.app.R
import com.pushpush.app.data.ApiClient
import com.pushpush.app.data.DbHelper
import com.pushpush.app.data.LocalMessage
import com.pushpush.app.data.TokenStore
import com.pushpush.app.service.KeepAliveAlarm
import com.pushpush.app.service.KeepAliveAccessibilityService
import com.pushpush.app.service.KeepAliveWorker
import com.pushpush.app.service.SubscriberService
import org.json.JSONObject
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import java.util.concurrent.ExecutorService
import java.util.concurrent.Executors

class MainActivity : AppCompatActivity() {

    private lateinit var store: TokenStore
    private lateinit var db: DbHelper
    private val api = ApiClient()
    private val executor: ExecutorService = Executors.newSingleThreadExecutor()
    private val uiHandler = Handler(Looper.getMainLooper())

    private lateinit var pairPanel: com.google.android.material.card.MaterialCardView
    private lateinit var statusPanel: com.google.android.material.card.MaterialCardView
    private lateinit var serverInput: EditText
    private lateinit var codeInput: EditText
    private lateinit var nameInput: EditText
    private lateinit var pairBtn: Button
    private lateinit var scanBtn: Button
    private lateinit var statusText: TextView
    private lateinit var serverText: TextView
    private lateinit var reconnectBtn: Button
    private lateinit var batteryBtn: Button
    private lateinit var unbindBtn: Button
    private lateinit var notifPermBtn: Button
    private lateinit var emptyText: TextView
    private lateinit var adapter: MessageAdapter

    private val statusTick = object : Runnable {
        override fun run() {
            refreshStatusUi()
            uiHandler.postDelayed(this, 10_000L)
        }
    }

    private val messageUpdateReceiver = object : android.content.BroadcastReceiver() {
        override fun onReceive(context: android.content.Context?, intent: Intent?) {
            refreshListAsync()
            refreshStatusUi()
        }
    }

    private val scanLauncher = registerForActivityResult(ScanContract()) { result ->
        result?.contents?.let { handleQrResult(it) }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_main)
        applySystemBarInsets(findViewById(R.id.mainRoot))

        store = TokenStore(this)
        db = DbHelper(this)

        pairPanel = findViewById(R.id.pairPanel)
        statusPanel = findViewById(R.id.statusPanel)
        serverInput = findViewById(R.id.serverInput)
        codeInput = findViewById(R.id.codeInput)
        nameInput = findViewById(R.id.nameInput)
        pairBtn = findViewById(R.id.pairBtn)
        scanBtn = findViewById(R.id.scanBtn)
        statusText = findViewById(R.id.statusText)
        serverText = findViewById(R.id.serverText)
        reconnectBtn = findViewById(R.id.reconnectBtn)
        batteryBtn = findViewById(R.id.batteryBtn)
        unbindBtn = findViewById(R.id.unbindBtn)
        notifPermBtn = findViewById(R.id.notifPermBtn)
        emptyText = findViewById(R.id.emptyText)

        val listView = findViewById<RecyclerView>(R.id.msgList)
        adapter = MessageAdapter { m -> onMessageClicked(m) }
        listView.layoutManager = LinearLayoutManager(this)
        listView.adapter = adapter

        nameInput.setText("${Build.MANUFACTURER} ${Build.MODEL}".trim())
        store.getServerUrl()?.let { serverInput.setText(it) }

        pairBtn.setOnClickListener {
            val code = codeInput.text.toString().trim()
            val server = serverInput.text.toString().trim()
            if (code.isEmpty()) {
                toast("请输入配对码或点击扫码配对")
                return@setOnClickListener
            }
            val name = nameInput.text.toString().trim().ifEmpty { "我的手机" }
            doPair(server, code, name)
        }
        scanBtn.setOnClickListener { startQrScan() }

        reconnectBtn.setOnClickListener {
            try {
                if (SubscriberService.instance != null) {
                    SubscriberService.instance?.reconnectNow()
                } else {
                    SubscriberService.start(this, resetAuth = true)
                }
                toast("正在重新连接…")
            } catch (e: Exception) {
                android.util.Log.w("PushPush", "manual reconnect start failed: ${e.message}")
                toast("启动推送服务失败，请稍后重试")
            }
        }
        batteryBtn.setOnClickListener { openBatterySettings() }
        unbindBtn.setOnClickListener { confirmUnbind() }
        androidx.core.content.ContextCompat.registerReceiver(
            this,
            messageUpdateReceiver,
            android.content.IntentFilter(SubscriberService.ACTION_MESSAGES_UPDATED),
            androidx.core.content.ContextCompat.RECEIVER_NOT_EXPORTED
        )
        notifPermBtn.setOnClickListener { requestNotificationPermission() }
        findViewById<Button>(R.id.settingsBtn).setOnClickListener {
            startActivity(Intent(this, SettingsActivity::class.java))
        }

        requestNotificationPermissionIfNeeded()
        if (store.isBound()) {
            try {
                SubscriberService.start(this)
            } catch (e: Exception) {
                android.util.Log.w("PushPush", "auto start service failed: ${e.message}")
            }
        }
        handleNotificationIntent(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        handleNotificationIntent(intent)
    }

    override fun onResume() {
        super.onResume()
        refreshStatusUi()
        refreshListAsync()
        uiHandler.postDelayed(statusTick, 10_000L)
    }

    override fun onPause() {
        super.onPause()
        uiHandler.removeCallbacks(statusTick)
    }

    override fun onDestroy() {
        super.onDestroy()
        try { unregisterReceiver(messageUpdateReceiver) } catch (_: Exception) {}
        uiHandler.removeCallbacks(statusTick)
        executor.shutdown()
    }

    private fun handleNotificationIntent(intent: Intent?) {
        intent ?: return
        if (intent.action != SubscriberService.ACTION_OPEN_MSG) return
        val nonce = intent.getStringExtra(SubscriberService.EXTRA_INTENT_NONCE)
        if (nonce == null || nonce != store.getIntentNonce()) return
        val seq = intent.getLongExtra("seq", 0L)
        if (seq <= 0) return
        intent.removeExtra("seq")
        intent.removeExtra(SubscriberService.EXTRA_INTENT_NONCE)

        executor.execute {
            try {
                val m = db.getMessageBySeq(seq) ?: return@execute
                val svc = SubscriberService.instance
                if (svc != null) {
                    svc.onImmediateAck(seq, SubscriberService.FLAG_CLICKED, 1)
                } else {
                    db.upsertPendingAck(seq, SubscriberService.FLAG_CLICKED, 1)
                }
                runOnUiThread {
                    if (!isFinishing && !isDestroyed) showMessageDialog(m)
                }
            } catch (e: Exception) {
                android.util.Log.w("PushPush", "open msg failed: ${e.javaClass.simpleName}: ${e.message}")
            }
        }
    }

    private fun onMessageClicked(m: LocalMessage) {
        val svc = SubscriberService.instance
        if (svc != null) {
            svc.onImmediateAck(m.seq, SubscriberService.FLAG_CLICKED, 1)
        } else {
            executor.execute { db.upsertPendingAck(m.seq, SubscriberService.FLAG_CLICKED, 1) }
        }
        showMessageDialog(m)
    }

    private fun showMessageDialog(m: LocalMessage) {
        val safeUrl = if (m.clickUrl.startsWith("https://")) m.clickUrl else ""
        val view = LayoutInflater.from(this).inflate(R.layout.dialog_message, null, false)
        val st = PriorityStyle.of(this, m.priority)
        val dp = resources.displayMetrics.density

        val badge = view.findViewById<TextView>(R.id.dlgBadge)
        badge.text = st.label
        badge.setTextColor(st.accent)
        badge.background = st.pillBackground(10f * dp)
        badge.setPadding((10 * dp).toInt(), (4 * dp).toInt(), (10 * dp).toInt(), (4 * dp).toInt())

        view.findViewById<TextView>(R.id.dlgTime).text =
            SimpleDateFormat("MM-dd HH:mm:ss", Locale.getDefault()).format(Date(m.createdAt))

        val scroll = view.findViewById<ScrollView>(R.id.dlgScroll)
        view.findViewById<TextView>(R.id.dlgBody).text = m.body.ifEmpty { "（无正文）" }

        val urlView = view.findViewById<TextView>(R.id.dlgUrl)
        if (safeUrl.isNotEmpty()) {
            urlView.text = safeUrl
            urlView.visibility = View.VISIBLE
            (urlView.parent as? View)?.visibility = View.VISIBLE
            val copyLink = View.OnLongClickListener {
                val cm = getSystemService(android.content.Context.CLIPBOARD_SERVICE) as android.content.ClipboardManager
                cm.setPrimaryClip(android.content.ClipData.newPlainText("下载链接", safeUrl))
                if (Build.VERSION.SDK_INT < 33) {
                    Toast.makeText(this, "链接已复制", Toast.LENGTH_SHORT).show()
                }
                true
            }
            urlView.setOnLongClickListener(copyLink)
            (urlView.parent as? View)?.setOnLongClickListener(copyLink)
        } else {
            urlView.visibility = View.GONE
            (urlView.parent as? View)?.visibility = View.GONE
        }

        val builder = MaterialAlertDialogBuilder(this)
            .setTitle(m.title.ifEmpty { "推送通知" })
            .setView(view)
            .setNegativeButton("关闭", null)
        if (safeUrl.isNotEmpty()) {
            builder.setPositiveButton("打开链接") { _, _ ->
                try {
                    startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(safeUrl)))
                } catch (_: ActivityNotFoundException) {
                    toast("未找到可打开链接的应用")
                } catch (_: Exception) {
                    toast("无法打开该链接")
                }
            }
        }
        val dialog = builder.create()
        dialog.setOnShowListener {
            val maxBody = (resources.displayMetrics.heightPixels * 0.36f).toInt()
            if (scroll.height > maxBody) {
                val lp = scroll.layoutParams
                lp.height = maxBody
                scroll.layoutParams = lp
            }
        }
        if (!isFinishing && !isDestroyed) {
            try {
                dialog.show()
            } catch (e: Exception) {
                android.util.Log.w("PushPush", "show msg dialog failed: ${e.message}")
            }
        }
    }

    private fun startQrScan() {
        val opts = ScanOptions().apply {
            setDesiredBarcodeFormats(ScanOptions.QR_CODE)
            setPrompt("对准管理网页上的配对二维码")
            setBeepEnabled(false)
            setCaptureActivity(PortraitCaptureActivity::class.java)
            setOrientationLocked(true)
        }
        scanLauncher.launch(opts)
    }

    private fun handleQrResult(text: String) {
        try {
            val o = JSONObject(text)
            val server = o.optString("server")
            val code = o.optString("code")
            if (server.isNotEmpty() && code.isNotEmpty()) {
                serverInput.setText(server)
                codeInput.setText(code)
                val name = nameInput.text.toString().trim().ifEmpty { "我的手机" }
                doPair(server, code, name)
                return
            }
        } catch (_: Exception) {}
        // 纯配对码文本则填入输入框
        codeInput.setText(text.trim())
        toast("已填入配对码，请确认服务器地址后点击连接")
    }

    private fun normalizeServerInput(raw: String): String? {
        var s = raw.trim().trimEnd('/')
        if (s.isEmpty()) return null
        if (!s.contains("://")) s = "https://$s"
        val parsed = Uri.parse(s)
        if (parsed.query != null || parsed.fragment != null) return null
        if (s.startsWith("http://")) {
            val isDebuggable = (applicationInfo.flags and android.content.pm.ApplicationInfo.FLAG_DEBUGGABLE) != 0
            if (!isDebuggable) return null
        } else if (!s.startsWith("https://")) {
            return null
        }
        return s
    }

    private fun doPair(serverRaw: String, code: String, name: String) {
        val server = normalizeServerInput(serverRaw)
        if (server == null) {
            toast("服务器地址无效：必须使用 https:// 地址")
            return
        }
        pairBtn.isEnabled = false
        pairBtn.text = "配对中…"
        executor.execute {
            try {
                val res = api.pair(server, code, name)
                store.saveSession(server, res.deviceToken, res.name)
                store.setPingIntervalSec(res.pingIntervalSec)
                store.setPopupPerMin(res.popupPerMin)
                runOnUiThread {
                    pairBtn.isEnabled = true
                    pairBtn.text = "连接配对"
                    codeInput.setText("")
                    toast("配对成功，已加密保存设备凭证")
                    try {
                        KeepAliveWorker.schedule(this)
                        SubscriberService.start(this, resetAuth = true)
                    } catch (e: Exception) {
                        android.util.Log.w("PushPush", "start after pair failed: ${e.javaClass.simpleName}: ${e.message}")
                        toast("已保存配对信息，但启动后台服务失败，请稍后点击重新连接")
                    }
                    refreshStatusUi()
                }
            } catch (e: Exception) {
                android.util.Log.w("PushPush", "pair failed: ${e.javaClass.simpleName}: ${e.message}")
                runOnUiThread {
                    pairBtn.isEnabled = true
                    pairBtn.text = "连接配对"
                    toast("配对失败：" + (e.message ?: "网络错误"))
                }
            }
        }
    }

    private fun confirmUnbind() {
        if (isFinishing || isDestroyed) return
        val dialog = MaterialAlertDialogBuilder(this)
            .setTitle("解绑此设备？")
            .setMessage("将清除本机加密保存的设备凭证并停止后台推送服务。服务器端可在管理后台彻底删除该设备。")
            .setNegativeButton("取消", null)
            .setPositiveButton("解绑") { _, _ ->
                KeepAliveWorker.cancel(this)
                KeepAliveAlarm.cancel(this)
                stopService(Intent(this, SubscriberService::class.java))
                store.clear()
                KeepAliveAccessibilityService.sync(this)
                executor.execute { db.clearAll() }
                toast("已解绑")
                refreshStatusUi()
                refreshListAsync()
            }
            .create()
        dialog.setOnShowListener {
            dialog.getButton(AlertDialog.BUTTON_POSITIVE).setTextColor(
                ContextCompat.getColor(this, R.color.error_red)
            )
        }
        try {
            dialog.show()
        } catch (e: Exception) {
            android.util.Log.w("PushPush", "show unbind dialog failed: ${e.message}")
        }
    }

    private fun openBatterySettings() {
        try {
            val intent = Intent(
                Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS,
                Uri.parse("package:$packageName")
            )
            startActivity(intent)
        } catch (_: Exception) {
            try {
                startActivity(Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS))
            } catch (_: Exception) {
                toast("请在系统设置中手动允许本应用后台运行")
            }
        }
    }

    private fun requestNotificationPermissionIfNeeded() {
        if (Build.VERSION.SDK_INT >= 33) {
            if (checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
                requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 42)
            }
        }
        updatePermButton()
    }

    private fun requestNotificationPermission() {
        if (Build.VERSION.SDK_INT >= 33) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 43)
        } else {
            try {
                startActivity(Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS)
                    .putExtra(Settings.EXTRA_APP_PACKAGE, packageName))
            } catch (_: Exception) {}
        }
    }

    override fun onRequestPermissionsResult(requestCode: Int, permissions: Array<out String>, grantResults: IntArray) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        updatePermButton()
    }

    private fun updatePermButton() {
        val nm = getSystemService(NotificationManager::class.java)
        notifPermBtn.visibility = if (nm != null && !nm.areNotificationsEnabled()) View.VISIBLE else View.GONE
    }

    private fun refreshStatusUi() {
        val bound = store.isBound()
        pairPanel.visibility = if (bound) View.GONE else View.VISIBLE
        statusPanel.visibility = if (bound) View.VISIBLE else View.GONE
        if (bound) {
            statusText.text = SubscriberService.statusText
            serverText.text = "${store.getDeviceName()} · ${store.getServerUrl()} · 心跳=${store.getPingIntervalSec()}s"
            val pm = getSystemService(PowerManager::class.java)
            val ignored = pm?.isIgnoringBatteryOptimizations(packageName) == true
            batteryBtn.text = if (ignored) "已免优化" else "省电白名单"
            batteryBtn.isEnabled = !ignored
        }
        updatePermButton()
    }

    private fun refreshListAsync() {
        executor.execute {
            val list = db.listMessages(200)
            runOnUiThread {
                if (isFinishing || isDestroyed) return@runOnUiThread
                adapter.submit(list)
                emptyText.visibility = if (list.isEmpty()) View.VISIBLE else View.GONE
            }
        }
    }

    private fun toast(msg: String) {
        Toast.makeText(this, msg, Toast.LENGTH_LONG).show()
    }
}
