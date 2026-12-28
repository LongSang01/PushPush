package com.pushpush.app

import android.app.Application
import android.app.NotificationChannel
import android.app.NotificationManager
import android.media.AudioAttributes
import android.os.Build
import com.pushpush.app.data.TokenStore
import com.pushpush.app.service.KeepAliveAlarm
import com.pushpush.app.service.KeepAliveWorker
import com.pushpush.app.service.SubscriberService

class App : Application() {
    override fun onCreate() {
        ThemeHelper.applySaved(this)
        super.onCreate()
        createChannels()
        if (TokenStore(this).isBound()) {
            KeepAliveWorker.schedule(this)
            KeepAliveAlarm.scheduleNext(this)
        } else {
            KeepAliveWorker.cancel(this)
            KeepAliveAlarm.cancel(this)
        }
    }

    private fun createChannels() {
        val nm = getSystemService(NotificationManager::class.java) ?: return

        val serviceCh = NotificationChannel(
            SubscriberService.CHANNEL_SERVICE,
            getString(R.string.service_channel_name),
            NotificationManager.IMPORTANCE_LOW
        ).apply { setShowBadge(false) }

        val lowCh = NotificationChannel("msg_low", "低优先级通知", NotificationManager.IMPORTANCE_LOW)
        val defCh = NotificationChannel("msg_default", "普通通知", NotificationManager.IMPORTANCE_DEFAULT)
        val highCh = NotificationChannel("msg_high", "高优先级通知", NotificationManager.IMPORTANCE_HIGH).apply {
            enableVibration(true)
            lockscreenVisibility = android.app.Notification.VISIBILITY_PUBLIC
        }
        val urgentCh = NotificationChannel("msg_urgent", "紧急通知", NotificationManager.IMPORTANCE_HIGH).apply {
            enableVibration(true)
            setBypassDnd(false)
        }

        nm.createNotificationChannels(listOf(serviceCh, lowCh, defCh, highCh, urgentCh))
    }
}
