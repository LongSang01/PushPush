package com.pushpush.app.service

import android.accessibilityservice.AccessibilityService
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.graphics.Color
import android.graphics.PixelFormat
import android.os.Handler
import android.os.Looper
import android.provider.Settings
import android.view.Gravity
import android.view.View
import android.view.WindowManager
import android.view.accessibility.AccessibilityEvent
import android.widget.FrameLayout
import com.pushpush.app.data.TokenStore

/**
 * 无障碍保活（最小权限：不读取窗口内容、不模拟手势）：
 * 1) 无障碍服务被系统绑定后，宿主进程获得高于普通后台服务的存活优先级；
 * 2) 窗口使用 TYPE_ACCESSIBILITY_OVERLAY 类型挂载 1x1 透明 View，不需要 SYSTEM_ALERT_WINDOW 权限，
 *    也不会触发普通悬浮窗（TYPE_APPLICATION_OVERLAY）对应的系统常驻提醒 AlertWindowNotification。
 */
class KeepAliveAccessibilityService : AccessibilityService() {

    @Volatile
    private var attachedView: View? = null

    override fun onServiceConnected() {
        super.onServiceConnected()
        instance = this
        syncOverlay()
        val store = TokenStore(applicationContext)
        if (store.isBound() && store.isA11yKeepAlive()) {
            SubscriberService.start(applicationContext)
        }
    }

    override fun onAccessibilityEvent(event: AccessibilityEvent?) {
        // 纯保活用途，不消费任何界面事件
    }

    override fun onInterrupt() = Unit

    override fun onDestroy() {
        removeOverlay()
        if (instance === this) instance = null
        super.onDestroy()
    }

    override fun onUnbind(intent: Intent?): Boolean {
        removeOverlay()
        if (instance === this) instance = null
        return super.onUnbind(intent)
    }

    fun syncOverlay() {
        val store = TokenStore(applicationContext)
        val want = store.isBound() && store.isA11yKeepAlive()
        if (!want) {
            removeOverlay()
            return
        }
        if (attachedView != null) return
        try {
            val view = FrameLayout(this).apply { setBackgroundColor(Color.TRANSPARENT) }
            val lp = WindowManager.LayoutParams(
                1, 1,
                WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
                WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE or WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE,
                PixelFormat.TRANSLUCENT
            ).apply {
                gravity = Gravity.TOP or Gravity.START
                x = 0
                y = 0
                alpha = 0f
            }
            getSystemService(WindowManager::class.java).addView(view, lp)
            attachedView = view
        } catch (e: Exception) {
            android.util.Log.w("PushPush", "attach a11y overlay failed: ${e.javaClass.simpleName}: ${e.message}")
        }
    }

    private fun removeOverlay() {
        val v = attachedView ?: return
        attachedView = null
        try { getSystemService(WindowManager::class.java).removeView(v) } catch (_: Exception) {}
    }

    companion object {
        @Volatile
        var instance: KeepAliveAccessibilityService? = null
            private set

        fun isServiceEnabled(context: Context): Boolean {
            val enabled = Settings.Secure.getString(
                context.contentResolver,
                Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES
            ) ?: return false
            val expected = ComponentName(context, KeepAliveAccessibilityService::class.java).flattenToString()
            return enabled.split(':').any { it.equals(expected, ignoreCase = true) }
        }

        /** 按当前开关与绑定状态同步 1x1 窗口（未开启或未绑定时移除窗口）。 */
        fun sync(context: Context) {
            val appCtx = context.applicationContext
            Handler(Looper.getMainLooper()).post {
                instance?.syncOverlay()
            }
        }
    }
}
