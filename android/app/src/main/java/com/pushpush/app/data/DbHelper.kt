package com.pushpush.app.data

import android.content.ContentValues
import android.content.Context
import android.database.sqlite.SQLiteDatabase
import android.database.sqlite.SQLiteOpenHelper

data class LocalMessage(
    val seq: Long,
    val id: String,
    val title: String,
    val body: String,
    val priority: Int,
    val tag: String,
    val clickUrl: String,
    val createdAt: Long
)

data class PendingAck(val seq: Long, val flags: Int, val via: Int)

class DbHelper(context: Context) : SQLiteOpenHelper(context, "push_local.db", null, 1) {

    override fun onCreate(db: SQLiteDatabase) {
        db.execSQL(
            """CREATE TABLE messages(
                seq INTEGER PRIMARY KEY,
                id TEXT NOT NULL UNIQUE,
                title TEXT NOT NULL,
                body TEXT NOT NULL,
                priority INTEGER NOT NULL,
                tag TEXT NOT NULL,
                click_url TEXT NOT NULL,
                created_at INTEGER NOT NULL
            )"""
        )
        // 离线或延迟上报的 ACK 暂存队列（有界，配合定期清理）
        db.execSQL("CREATE TABLE ack_outbox(seq INTEGER PRIMARY KEY, flags INTEGER NOT NULL, via INTEGER NOT NULL)")
    }

    override fun onUpgrade(db: SQLiteDatabase, oldVersion: Int, newVersion: Int) {
        if (oldVersion < 1) onCreate(db)
    }

    fun insertMessageIfAbsent(m: LocalMessage): Boolean {
        val cv = ContentValues().apply {
            put("seq", m.seq)
            put("id", m.id)
            put("title", m.title)
            put("body", m.body)
            put("priority", m.priority)
            put("tag", m.tag)
            put("click_url", m.clickUrl)
            put("created_at", m.createdAt)
        }
        val row = writableDatabase.insertWithOnConflict("messages", null, cv, SQLiteDatabase.CONFLICT_IGNORE)
        return row != -1L
    }

    fun listMessages(limit: Int = 200): List<LocalMessage> {
        val list = ArrayList<LocalMessage>()
        readableDatabase.rawQuery(
            "SELECT seq,id,title,body,priority,tag,click_url,created_at FROM messages ORDER BY created_at DESC, seq DESC LIMIT ?",
            arrayOf(limit.toString())
        ).use { c ->
            while (c.moveToNext()) {
                list.add(
                    LocalMessage(
                        c.getLong(0), c.getString(1), c.getString(2), c.getString(3),
                        c.getInt(4), c.getString(5), c.getString(6), c.getLong(7)
                    )
                )
            }
        }
        return list
    }

    fun getMessageBySeq(seq: Long): LocalMessage? {
        readableDatabase.rawQuery(
            "SELECT seq,id,title,body,priority,tag,click_url,created_at FROM messages WHERE seq=? LIMIT 1",
            arrayOf(seq.toString())
        ).use { c ->
            if (!c.moveToFirst()) return null
            return LocalMessage(
                c.getLong(0), c.getString(1), c.getString(2), c.getString(3),
                c.getInt(4), c.getString(5), c.getString(6), c.getLong(7)
            )
        }
    }

    fun markOldPrune() {
        val cutoff = System.currentTimeMillis() - 14L * 24 * 3600 * 1000
        writableDatabase.execSQL("DELETE FROM messages WHERE created_at < ?", arrayOf(cutoff))
        writableDatabase.execSQL("DELETE FROM ack_outbox WHERE seq NOT IN (SELECT seq FROM messages) AND seq < (SELECT COALESCE(MAX(seq),0)-100000 FROM messages)")
    }

    // 兼容 Android 7/8（SQLite < 3.24）的幂等合并：先 IGNORE 再按位或 flags
    fun upsertPendingAck(seq: Long, flags: Int, via: Int) {
        val db = writableDatabase
        db.beginTransaction()
        try {
            val cv = ContentValues().apply {
                put("seq", seq); put("flags", flags); put("via", via)
            }
            db.insertWithOnConflict("ack_outbox", null, cv, SQLiteDatabase.CONFLICT_IGNORE)
            db.execSQL(
                "UPDATE ack_outbox SET flags = flags | ?, via = ? WHERE seq = ?",
                arrayOf<Any>(flags, via, seq)
            )
            db.setTransactionSuccessful()
        } finally {
            db.endTransaction()
        }
    }

    fun getPendingAcks(limit: Int = 400, afterSeq: Long = 0L): List<PendingAck> {
        val out = ArrayList<PendingAck>()
        readableDatabase.rawQuery(
            "SELECT seq, flags, via FROM ack_outbox WHERE seq > ? ORDER BY seq ASC LIMIT ?",
            arrayOf(afterSeq.toString(), limit.toString())
        ).use { c ->
            while (c.moveToNext()) out.add(PendingAck(c.getLong(0), c.getInt(1), c.getInt(2)))
        }
        return out
    }

    fun deletePendingAcks(seqs: Collection<Long>) {
        if (seqs.isEmpty()) return
        val db = writableDatabase
        db.beginTransaction()
        try {
            val stmt = db.compileStatement("DELETE FROM ack_outbox WHERE seq=?")
            stmt.use { s ->
                for (seq in seqs) {
                    s.bindLong(1, seq)
                    s.executeUpdateDelete()
                }
            }
            db.setTransactionSuccessful()
        } finally {
            db.endTransaction()
        }
    }

    fun countMessages(): Int {
        readableDatabase.rawQuery("SELECT COUNT(*) FROM messages", null).use { c ->
            return if (c.moveToFirst()) c.getInt(0) else 0
        }
    }

    fun clearAllMessages() {
        writableDatabase.execSQL("DELETE FROM messages")
    }

    fun clearAll() {
        writableDatabase.execSQL("DELETE FROM messages")
        writableDatabase.execSQL("DELETE FROM ack_outbox")
    }
}
