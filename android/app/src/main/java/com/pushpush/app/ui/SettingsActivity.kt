package com.pushpush.app.ui

import android.content.Intent
import android.os.Bundle
import android.provider.Settings
import android.widget.Button
import android.widget.Toast
import androidx.appcompat.app.AppCompatActivity
import androidx.appcompat.widget.SwitchCompat
import com.pushpush.app.R
import com.pushpush.app.data.TokenStore
import com.pushpush.app.service.KeepAliveAccessibilityService
import com.pushpush.app.service.SubscriberService

class SettingsActivity : AppCompatActivity() {

    private lateinit var store: TokenStore
    private lateinit var fgSwitch: SwitchCompat
    private lateinit var a11ySwitch: SwitchCompat
    private var suppressCallbacks = false
    private var a11ySettingsRequested = false

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_settings)
        applySystemBarInsets(findViewById(R.id.settingsRoot))
        store = TokenStore(this)
        fgSwitch = findViewById(R.id.fgKeepAliveSwitch)
        a11ySwitch = findViewById(R.id.a11yKeepAliveSwitch)

        findViewById<Button>(R.id.backBtn).setOnClickListener { finish() }

        syncSwitchState()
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
            // 用户在系统设置里手动关闭了本 App 的无障碍，回来时同步关闭开关
            store.setA11yKeepAlive(false)
        }
        syncSwitchState()
        KeepAliveAccessibilityService.sync(this)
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
