package com.pushpush.app.ui

import android.app.NotificationManager
import android.content.Intent
import android.net.Uri
import android.os.Bundle
import android.os.PowerManager
import android.provider.Settings
import android.widget.TextView
import android.widget.Toast
import androidx.appcompat.app.AppCompatActivity
import androidx.appcompat.widget.SwitchCompat
import androidx.core.content.ContextCompat
import com.google.android.material.appbar.MaterialToolbar
import com.google.android.material.dialog.MaterialAlertDialogBuilder
import com.pushpush.app.R
import com.pushpush.app.ThemeHelper
import com.pushpush.app.data.DbHelper
import com.pushpush.app.data.TokenStore
import com.pushpush.app.service.KeepAliveAccessibilityService
import com.pushpush.app.service.SubscriberService

class SettingsActivity : AppCompatActivity() {

    private lateinit var store: TokenStore
    private lateinit var fgSwitch: SwitchCompat
    private lateinit var a11ySwitch: SwitchCompat
    private lateinit var themeValueText: TextView
    private lateinit var batterySummary: TextView
    private lateinit var notifSummary: TextView
    private lateinit var clearMessagesSummary: TextView
    private var suppressCallbacks = false
    private var a11ySettingsRequested = false

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_settings)
        applySystemBarInsets(findViewById(R.id.settingsRoot))
        store = TokenStore(this)
        fgSwitch = findViewById(R.id.fgKeepAliveSwitch)
        a11ySwitch = findViewById(R.id.a11yKeepAliveSwitch)
        themeValueText = findViewById(R.id.themeValueText)
        batterySummary = findViewById(R.id.batterySummary)
        notifSummary = findViewById(R.id.notifSummary)
        clearMessagesSummary = findViewById(R.id.clearMessagesSummary)

        findViewById<MaterialToolbar>(R.id.settingsToolbar).setNavigationOnClickListener { finish() }
        findViewById<android.view.View>(R.id.themeRow).setOnClickListener { showThemeDialog() }
        findViewById<android.view.View>(R.id.batteryRow).setOnClickListener { openBatterySettings() }
        findViewById<android.view.View>(R.id.notifRow).setOnClickListener { openNotificationSettings() }
        findViewById<android.view.View>(R.id.clearMessagesRow).setOnClickListener { confirmClearLocalMessages() }

        try {
            findViewById<TextView>(R.id.versionText).text =
                packageManager.getPackageInfo(packageName, 0).versionName ?: ""
        } catch (_: Exception) {}

        syncSwitchState()
        refreshSummaries()

        fgSwitch.setOnCheckedChangeListener { _, checked ->
            if (!suppressCallbacks) onFgKeepAliveChanged(checked)
        }
        a11ySwitch.setOnCheckedChangeListener { _, checked ->
            if (!suppressCallbacks) onA11yKeepAliveChanged(checked)
        }
    }

    override fun onResume() {
        super.onResume()
        val granted = KeepAliveAccessibilityService.isServiceEnabled(this)
        if (a11ySettingsRequested) {
            a11ySettingsRequested = false
            if (!granted) {
                store.setA11yKeepAlive(false)
                toast("未开启无障碍服务")
            } else {
                store.setA11yKeepAlive(true)
                SubscriberService.start(this)
            }
        } else if (store.isA11yKeepAlive() && !granted) {
            store.setA11yKeepAlive(false)
        }
        syncSwitchState()
        refreshSummaries()
        KeepAliveAccessibilityService.sync(this)
    }

    private fun refreshSummaries() {
        themeValueText.text = ThemeHelper.labelFor(ThemeHelper.getMode(this))
        val pm = getSystemService(PowerManager::class.java)
        val ignored = pm?.isIgnoringBatteryOptimizations(packageName) == true
        batterySummary.text = if (ignored) "已允许后台不受电池限制" else "未允许，点击加入电池优化白名单"
        val nm = getSystemService(NotificationManager::class.java)
        val enabled = nm?.areNotificationsEnabled() != false
        notifSummary.text = if (enabled) "已开启" else "未开启，点击前往系统设置开启"
        refreshClearSummary()
    }

    private fun refreshClearSummary() {
        Thread {
            val count = try {
                DbHelper(applicationContext).use { it.countMessages() }
            } catch (_: Exception) {
                -1
            }
            runOnUiThread {
                clearMessagesSummary.text = if (count >= 0) {
                    "已缓存 $count 条消息 · 不影响配对与服务端记录"
                } else {
                    "不影响配对与服务端记录"
                }
            }
        }.start()
    }

    private fun confirmClearLocalMessages() {
        Thread {
            val count = try {
                DbHelper(applicationContext).use { it.countMessages() }
            } catch (_: Exception) {
                0
            }
            runOnUiThread {
                if (count <= 0) {
                    toast("当前没有本地缓存消息")
                    refreshClearSummary()
                    return@runOnUiThread
                }
                val dialog = MaterialAlertDialogBuilder(this)
                    .setTitle("清理本地消息")
                    .setMessage("将删除本机缓存的 $count 条消息并清除通知栏推送，不会删除服务端记录，也不会退出配对。")
                    .setNegativeButton("取消", null)
                    .setPositiveButton("确认清理") { _, _ -> clearLocalMessagesAsync() }
                    .show()
                dialog.getButton(android.app.AlertDialog.BUTTON_POSITIVE)?.setTextColor(
                    ContextCompat.getColor(this, R.color.error_red)
                )
            }
        }.start()
    }

    private fun clearLocalMessagesAsync() {
        Thread {
            val deleted = try {
                DbHelper(applicationContext).use { db ->
                    val n = db.countMessages()
                    db.clearAllMessages()
                    n
                }
            } catch (_: Exception) {
                -1
            }
            if (deleted >= 0) {
                try {
                    val nm = getSystemService(NotificationManager::class.java)
                    if (nm != null) {
                        for (sbn in nm.activeNotifications) {
                            if (sbn.notification.flags and android.app.Notification.FLAG_ONGOING_EVENT == 0) {
                                nm.cancel(sbn.tag, sbn.id)
                            }
                        }
                    }
                } catch (_: Exception) {}
            }
            runOnUiThread {
                refreshClearSummary()
                if (deleted >= 0) {
                    applicationContext.sendBroadcast(
                        Intent(SubscriberService.ACTION_MESSAGES_UPDATED).setPackage(packageName)
                    )
                    toast("已清理 $deleted 条本地消息")
                } else {
                    toast("清理失败，请稍后重试")
                }
            }
        }.start()
    }

    private fun showThemeDialog() {
        val labels = arrayOf("跟随系统", "浅色模式", "深色模式")
        val modes = arrayOf(ThemeHelper.MODE_SYSTEM, ThemeHelper.MODE_LIGHT, ThemeHelper.MODE_DARK)
        val currentIdx = modes.indexOf(ThemeHelper.getMode(this)).coerceAtLeast(0)
        MaterialAlertDialogBuilder(this)
            .setTitle("主题模式")
            .setSingleChoiceItems(labels, currentIdx) { dialog, which ->
                dialog.dismiss()
                if (which != currentIdx) {
                    themeValueText.text = labels[which]
                    ThemeHelper.setMode(this, modes[which])
                }
            }
            .setNegativeButton("取消", null)
            .show()
    }

    private fun openBatterySettings() {
        try {
            startActivity(
                Intent(
                    Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS,
                    Uri.parse("package:$packageName")
                )
            )
        } catch (_: Exception) {
            try {
                startActivity(Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS))
            } catch (_: Exception) {
                toast("请在系统设置中手动允许本应用后台运行")
            }
        }
    }

    private fun openNotificationSettings() {
        try {
            startActivity(
                Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS)
                    .putExtra(Settings.EXTRA_APP_PACKAGE, packageName)
            )
        } catch (_: Exception) {
            try {
                startActivity(Intent(Settings.ACTION_SETTINGS))
            } catch (_: Exception) {
                toast("无法打开系统通知设置")
            }
        }
    }

    private fun syncSwitchState() {
        suppressCallbacks = true
        fgSwitch.isChecked = store.isFgKeepAlive()
        a11ySwitch.isChecked = store.isA11yKeepAlive()
        suppressCallbacks = false
    }

    private fun onFgKeepAliveChanged(enabled: Boolean) {
        if (store.isFgKeepAlive() != enabled) {
            store.setFgKeepAlive(enabled)
            SubscriberService.start(this)
        }
        SubscriberService.instance?.applyKeepAliveSettings()
    }

    private fun onA11yKeepAliveChanged(enabled: Boolean) {
        store.setA11yKeepAlive(enabled)
        if (enabled && !KeepAliveAccessibilityService.isServiceEnabled(this)) {
            a11ySettingsRequested = true
            toast("请在无障碍列表中找到 PushPush 并开启")
            try {
                startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
            } catch (_: Exception) {
                a11ySettingsRequested = false
                store.setA11yKeepAlive(false)
                syncSwitchState()
                toast("无法打开无障碍设置")
            }
            return
        }
        if (enabled) {
            SubscriberService.start(this)
        }
        KeepAliveAccessibilityService.sync(this)
        SubscriberService.instance?.applyKeepAliveSettings()
    }

    private fun toast(msg: String) {
        Toast.makeText(this, msg, Toast.LENGTH_SHORT).show()
    }
}
