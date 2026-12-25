package com.pushpush.app.service

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.util.Log
import com.pushpush.app.data.DbHelper

class NotificationActionReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != "com.pushpush.app.action.DISMISS") return
        val seq = intent.getLongExtra("seq", 0L)
        val via = intent.getIntExtra("via", 1)
        if (seq <= 0) return

        val svc = SubscriberService.instance
        if (svc != null) {
            svc.onDeferredAck(seq, SubscriberService.FLAG_DISMISSED, via)
        } else {
            // 服务未存活时先落本地 SQLite，下次启动同步时补报
            val pending = goAsync()
            Thread {
                val db = DbHelper(context.applicationContext)
                try {
                    db.upsertPendingAck(seq, SubscriberService.FLAG_DISMISSED, via)
                } catch (e: Exception) {
                    Log.w("PushPush", "dismiss ack save failed: ${e.javaClass.simpleName}: ${e.message}")
                } finally {
                    try { db.close() } catch (_: Exception) {}
                    pending.finish()
                }
            }.start()
        }
    }
}
