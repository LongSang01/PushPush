package com.pushpush.app.service

import android.annotation.SuppressLint
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import androidx.core.app.NotificationCompat
import com.pushpush.app.R
import com.pushpush.app.data.LocalMessage
import com.pushpush.app.data.TokenStore
import com.pushpush.app.ui.MainActivity

/**
 * 供 SubscriberService 与 KeepAliveWorker（无通知模式下的独立补拉兜底）共用的通知展示入口。
 * 内置防轰炸窗口计数，返回值表示是否真正弹出系统通知（决定是否上报 FLAG_DISPLAYED）。
 */
@SuppressLint("MissingPermission")
fun showPushMessageNotification(context: Context, store: TokenStore, m: LocalMessage, via: Int): Boolean {
    val nm = context.getSystemService(NotificationManager::class.java) ?: return false
    if (!nm.areNotificationsEnabled()) return false

    val guardPrefs = context.getSharedPreferences("popup_guard", Context.MODE_PRIVATE)
    val now = System.currentTimeMillis()
    var winStart = guardPrefs.getLong("win_start", 0L)
    var cnt = guardPrefs.getInt("cnt", 0)
    if (now - winStart > 60_000L) { winStart = now; cnt = 0 }
    if (cnt >= store.getPopupPerMin()) {
        // 超出上限：静默留在 App 列表里，不弹横幅不响铃（flags 里不上报 displayed）
        return false
    }
    guardPrefs.edit().putLong("win_start", winStart).putInt("cnt", cnt + 1).apply()

    val channel = when {
        m.priority <= 2 -> "msg_low"
        m.priority == 3 -> "msg_default"
        m.priority == 4 -> "msg_high"
        else -> "msg_urgent"
    }

    val baseId = if (m.tag.isNotEmpty()) 1 else m.seq.coerceIn(1, Int.MAX_VALUE.toLong()).toInt()
    val reqCode = (m.seq xor (m.seq ushr 32)).toInt()

    val tapIntent = Intent(context, MainActivity::class.java).apply {
        action = SubscriberService.ACTION_OPEN_MSG
        putExtra("seq", m.seq)
        putExtra(SubscriberService.EXTRA_INTENT_NONCE, store.getIntentNonce())
        flags = Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP
    }
    val contentPi = PendingIntent.getActivity(
        context, reqCode, tapIntent,
        PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
    )

    val dismissIntent = Intent(context, NotificationActionReceiver::class.java).apply {
        action = "com.pushpush.app.action.DISMISS"
        putExtra("seq", m.seq)
        putExtra("via", via)
    }
    val deletePi = PendingIntent.getBroadcast(
        context, reqCode, dismissIntent,
        PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
    )

    val notif = NotificationCompat.Builder(context, channel)
        .setSmallIcon(R.drawable.ic_stat_bell)
        .setContentTitle(m.title)
        .setContentText(m.body)
        .setStyle(NotificationCompat.BigTextStyle().bigText(m.body))
        .setAutoCancel(true)
        .setOnlyAlertOnce(true)
        .setWhen(m.createdAt)
        .setContentIntent(contentPi)
        .setDeleteIntent(deletePi)
        .build()

    if (m.tag.isNotEmpty()) {
        nm.notify(m.tag, 1, notif)
    } else {
        nm.notify(baseId, notif)
    }
    return true
}
