package com.pushpush.app.service

import android.app.AlarmManager
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import com.pushpush.app.data.TokenStore

/**
 * 非精确看门狗闹钟（AlarmManager.setAndAllowWhileIdle）：
 * - 穿透 Doze 但不需要 SCHEDULE_EXACT_ALARM 精确闹钟权限，省电模式下也不频繁唤醒；
 * - 每次触发后续订下一次，形成低频自愈拉活链路，弥补关闭通知保活后普通后台服务被系统回收的场景。
 */
object KeepAliveAlarm {
    private const val ACTION_TICK = "com.pushpush.app.action.KEEPALIVE_TICK"
    private const val REQUEST_CODE = 8801
    const val INTERVAL_MS: Long = 15 * 60_000L

    fun scheduleNext(context: Context, delayMs: Long = INTERVAL_MS) {
        try {
            val appCtx = context.applicationContext
            if (!TokenStore(appCtx).isBound()) return
            val am = appCtx.getSystemService(AlarmManager::class.java) ?: return
            am.setAndAllowWhileIdle(
                AlarmManager.RTC_WAKEUP,
                System.currentTimeMillis() + delayMs,
                pendingIntent(appCtx)
            )
        } catch (e: Exception) {
            android.util.Log.w("PushPush", "keepalive alarm schedule failed: ${e.message}")
        }
    }

    fun cancel(context: Context) {
        try {
            val appCtx = context.applicationContext
            appCtx.getSystemService(AlarmManager::class.java)?.cancel(pendingIntent(appCtx))
        } catch (_: Exception) {}
    }

    private fun pendingIntent(ctx: Context): PendingIntent {
        val i = Intent(ctx, KeepAliveReceiver::class.java).setAction(ACTION_TICK)
        return PendingIntent.getBroadcast(ctx, REQUEST_CODE, i, PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
    }
}

class KeepAliveReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        val store = TokenStore(context.applicationContext)
        if (!store.isBound()) {
            KeepAliveAlarm.cancel(context.applicationContext)
            return
        }
        KeepAliveAlarm.scheduleNext(context.applicationContext)

        val svc = SubscriberService.instance
        if (svc == null || !SubscriberService.isOnline) {
            // 先尝试直接拉起（关闭通知保活时走普通 startService，开启时走 FGS），同时入队 Worker 做兜底同步
            try { SubscriberService.start(context.applicationContext) } catch (_: Exception) {}
            KeepAliveWorker.enqueueNow(context.applicationContext)
        } else {
            svc.healthCheckFromWorker()
        }
    }
}
