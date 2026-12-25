package com.pushpush.app.service

import android.content.Context
import android.util.Log
import androidx.work.BackoffPolicy
import androidx.work.Constraints
import androidx.work.CoroutineWorker
import androidx.work.ExistingPeriodicWorkPolicy
import androidx.work.ExistingWorkPolicy
import androidx.work.NetworkType
import androidx.work.OneTimeWorkRequestBuilder
import androidx.work.PeriodicWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters
import com.pushpush.app.data.ApiClient
import com.pushpush.app.data.ApiException
import com.pushpush.app.data.DbHelper
import com.pushpush.app.data.PendingAck
import com.pushpush.app.data.TokenStore
import java.util.LinkedHashMap
import java.util.concurrent.TimeUnit

/**
 * 保活兜底（事件驱动与低频系统调度结合，避免常驻轮询耗电）：
 * - 平时只靠系统统一调度的低频巡检与网络约束唤醒，不持锁、不轮询；
 * - 开启“通知保活”时：发现前台服务未存活或 WSS 掉线则拉起前台服务并触发重连；
 * - 关闭“通知保活”时：优先拉起普通后台服务；若后台受限无法拉起普通服务，Worker 本进程直接做一次
 *   HTTP 补拉与 ACK 上报并发通知，确保无通知保活下消息最迟在一个巡检周期内送达，绝不丢消息。
 */
class KeepAliveWorker(appContext: Context, params: WorkerParameters) : CoroutineWorker(appContext, params) {
    override suspend fun doWork(): Result {
        return try {
            val store = TokenStore(applicationContext)
            if (!store.isBound()) {
                KeepAliveAlarm.cancel(applicationContext)
                KeepAliveAccessibilityService.sync(applicationContext)
                return Result.success()
            }
            KeepAliveAlarm.scheduleNext(applicationContext)

            val svc = SubscriberService.instance
            if (svc != null && svc.isAuthInvalid()) return Result.success()

            val needRevive = svc == null || !SubscriberService.isOnline
            if (!needRevive) return Result.success()

            Log.i("PushPush", "keepalive check: service=${svc != null} online=${SubscriberService.isOnline} fg=${store.isFgKeepAlive()}")
            if (svc == null) {
                SubscriberService.start(applicationContext)
            } else {
                svc.healthCheckFromWorker()
            }

            if (store.isFgKeepAlive()) {
                // 前台保活模式：尚未在线则让 WorkManager 指数退避继续拉活
                return if (SubscriberService.instance != null && SubscriberService.isOnline) Result.success() else Result.retry()
            }

            // 关闭通知保活模式：给刚拉起的后台服务短暂机会连接；仍不在线则由 Worker 直接补拉一次兜底
            if (!SubscriberService.isOnline) {
                kotlinx.coroutines.delay(2_500L)
            }
            if (!SubscriberService.isOnline) {
                val ok = performStandaloneSync(store)
                return if (ok) Result.success() else Result.retry()
            }
            Result.success()
        } catch (e: kotlinx.coroutines.CancellationException) {
            throw e
        } catch (e: Exception) {
            Log.w("PushPush", "keepalive failed: ${e.javaClass.simpleName}: ${e.message}")
            Result.retry()
        }
    }

    /**
     * 在服务进程被系统限制无法后台运行时，由 Worker 自身完成一轮轻量同步与暂存 ACK 上报。
     * 与 SubscriberService.triggerSyncAndFlush 对齐：游标读全 outbox、flags 按位合并、
     * 上报前先落盘 outbox、成功后删除对应批次，避免游标推进后 Worker 中断或上报失败导致 ACK 永久丢失。
     */
    private fun performStandaloneSync(store: TokenStore): Boolean {
        val server = store.getServerUrl()?.trimEnd('/') ?: return true
        val token = store.getToken() ?: return true
        val api = ApiClient()
        val db = DbHelper(applicationContext)
        val merged = LinkedHashMap<Long, PendingAck>()
        try {
            var afterSeq = 0L
            while (true) {
                val rows = db.getPendingAcks(1000, afterSeq)
                if (rows.isEmpty()) break
                for (p in rows) {
                    val prev = merged[p.seq]
                    merged[p.seq] = if (prev != null) prev.copy(flags = prev.flags or p.flags) else p
                }
                afterSeq = rows.last().seq
                if (rows.size < 1000) break
            }

            var syncOk = true
            var authFailed = false
            var pageCount = 0
            while (pageCount < 5 && !authFailed) {
                val res = try {
                    api.sync(server, token, store.getLastSeq(), 200)
                } catch (e: ApiException) {
                    Log.w("PushPush", "worker standalone sync http ${e.httpCode}")
                    if (e.httpCode == 401 || e.httpCode == 403) authFailed = true else syncOk = false
                    break
                } catch (e: Exception) {
                    Log.w("PushPush", "worker standalone sync failed: ${e.message}")
                    syncOk = false
                    break
                }
                pageCount++
                for (rm in res.messages) {
                    val isNew = db.insertMessageIfAbsent(rm)
                    store.setLastSeq(rm.seq)
                    if (isNew) {
                        val shown = try {
                            if (System.currentTimeMillis() - rm.createdAt < 10 * 60_000L) {
                                showPushMessageNotification(applicationContext, store, rm, via = 2)
                            } else false
                        } catch (_: Exception) { false }
                        val flags = FLAG_ARRIVED or (if (shown) FLAG_DISPLAYED else 0)
                        val prev = merged[rm.seq]
                        merged[rm.seq] = if (prev != null) prev.copy(flags = prev.flags or flags) else PendingAck(rm.seq, flags, 2)
                    }
                }
                if (res.messages.size < 200 || store.getLastSeq() >= res.latestSeq) break
            }

            for (p in merged.values) {
                try { db.upsertPendingAck(p.seq, p.flags, p.via) } catch (_: Exception) {}
            }

            var ackOk = true
            if (!authFailed && merged.isNotEmpty()) {
                val all = merged.values.toList()
                var index = 0
                while (index < all.size) {
                    val batch = all.subList(index, minOf(index + 500, all.size))
                    val ok = try { api.postAck(server, token, batch) } catch (_: Exception) { false }
                    if (ok) {
                        try { db.deletePendingAcks(batch.map { it.seq }) } catch (_: Exception) {}
                    } else {
                        ackOk = false
                        break
                    }
                    index += batch.size
                }
            }
            Log.i("PushPush", "worker standalone sync finished, merged=${merged.size}, syncOk=$syncOk, ackOk=$ackOk")
            return authFailed || (syncOk && ackOk)
        } catch (e: Exception) {
            Log.w("PushPush", "worker standalone sync error: ${e.javaClass.simpleName}: ${e.message}")
            for (p in merged.values) {
                try { db.upsertPendingAck(p.seq, p.flags, p.via) } catch (_: Exception) {}
            }
            return false
        } finally {
            try { db.close() } catch (_: Exception) {}
        }
    }

    companion object {
        private const val PERIODIC_WORK = "pushpush_keepalive_periodic"
        private const val ONE_SHOT_WORK = "pushpush_keepalive_once"
        private const val FLAG_ARRIVED = SubscriberService.FLAG_ARRIVED
        private const val FLAG_DISPLAYED = SubscriberService.FLAG_DISPLAYED

        private fun constraints() = Constraints.Builder()
            .setRequiredNetworkType(NetworkType.CONNECTED)
            .build()

        fun schedule(ctx: Context) {
            val req = PeriodicWorkRequestBuilder<KeepAliveWorker>(15, TimeUnit.MINUTES)
                .setConstraints(constraints())
                .setBackoffCriteria(BackoffPolicy.EXPONENTIAL, 10, TimeUnit.MINUTES)
                .build()
            WorkManager.getInstance(ctx.applicationContext).enqueueUniquePeriodicWork(
                PERIODIC_WORK, ExistingPeriodicWorkPolicy.UPDATE, req
            )
        }

        fun enqueueNow(ctx: Context) {
            val req = OneTimeWorkRequestBuilder<KeepAliveWorker>()
                .setConstraints(constraints())
                .build()
            WorkManager.getInstance(ctx.applicationContext).enqueueUniqueWork(
                ONE_SHOT_WORK, ExistingWorkPolicy.REPLACE, req
            )
        }

        fun cancel(ctx: Context) {
            val wm = WorkManager.getInstance(ctx.applicationContext)
            wm.cancelUniqueWork(PERIODIC_WORK)
            wm.cancelUniqueWork(ONE_SHOT_WORK)
        }
    }
}
