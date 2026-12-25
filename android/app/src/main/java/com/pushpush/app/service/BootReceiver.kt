package com.pushpush.app.service

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import com.pushpush.app.data.TokenStore

class BootReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != Intent.ACTION_BOOT_COMPLETED) return
        if (!TokenStore(context.applicationContext).isBound()) return
        KeepAliveAlarm.scheduleNext(context.applicationContext)
        KeepAliveWorker.schedule(context.applicationContext)
        try {
            SubscriberService.start(context.applicationContext)
        } catch (_: Exception) {
            // Android 12+ 后台 FGS 启动限制下由用户下次打开 App 恢复
        }
    }
}
