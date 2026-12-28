package com.pushpush.app.ui

import android.view.LayoutInflater
import android.view.View
import android.view.ViewGroup
import android.widget.TextView
import androidx.recyclerview.widget.DiffUtil
import androidx.recyclerview.widget.RecyclerView
import com.pushpush.app.R
import com.pushpush.app.data.LocalMessage
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

class MessageAdapter(private val onClick: (LocalMessage) -> Unit) :
    RecyclerView.Adapter<MessageAdapter.VH>() {

    private val items = ArrayList<LocalMessage>()
    private val sdf = SimpleDateFormat("MM-dd HH:mm", Locale.getDefault())

    init {
        setHasStableIds(true)
    }

    class VH(v: View) : RecyclerView.ViewHolder(v) {
        val badge: TextView = v.findViewById(R.id.msgBadge)
        val tag: TextView = v.findViewById(R.id.msgTag)
        val title: TextView = v.findViewById(R.id.msgTitle)
        val time: TextView = v.findViewById(R.id.msgTime)
        val body: TextView = v.findViewById(R.id.msgBody)
        val meta: TextView = v.findViewById(R.id.msgMeta)
    }

    override fun getItemId(position: Int): Long = items[position].seq

    fun submit(list: List<LocalMessage>) {
        val sorted = list.sortedWith(compareByDescending<LocalMessage> { it.createdAt }.thenByDescending { it.seq })
        if (sorted == items) return
        val old = items.toList()
        val callback = object : DiffUtil.Callback() {
            override fun getOldListSize(): Int = old.size
            override fun getNewListSize(): Int = sorted.size
            override fun areItemsTheSame(oldPos: Int, newPos: Int): Boolean =
                old[oldPos].seq == sorted[newPos].seq
            override fun areContentsTheSame(oldPos: Int, newPos: Int): Boolean =
                old[oldPos] == sorted[newPos]
        }
        val diff = DiffUtil.calculateDiff(callback)
        items.clear()
        items.addAll(sorted)
        diff.dispatchUpdatesTo(this)
    }

    override fun onCreateViewHolder(parent: ViewGroup, viewType: Int): VH {
        val v = LayoutInflater.from(parent.context).inflate(R.layout.item_message, parent, false)
        return VH(v)
    }

    override fun getItemCount(): Int = items.size

    override fun onBindViewHolder(holder: VH, position: Int) {
        val m = items[position]
        val st = PriorityStyle.of(holder.itemView.context, m.priority)
        val dp = holder.itemView.resources.displayMetrics.density

        holder.itemView.background = st.cardBackground(holder.itemView.context)
        holder.itemView.setPadding((14 * dp).toInt(), (12 * dp).toInt(), (14 * dp).toInt(), (12 * dp).toInt())

        holder.badge.text = st.label
        holder.badge.setTextColor(st.accent)
        holder.badge.background = st.pillBackground(8f * dp)
        holder.badge.setPadding((9 * dp).toInt(), (3 * dp).toInt(), (9 * dp).toInt(), (3 * dp).toInt())

        holder.tag.text = m.tag
        holder.tag.visibility = if (m.tag.isNotEmpty()) View.VISIBLE else View.GONE

        holder.title.text = m.title.ifEmpty { "推送通知" }
        holder.body.text = m.body
        holder.body.visibility = if (m.body.isEmpty()) View.GONE else View.VISIBLE
        holder.time.text = sdf.format(Date(m.createdAt))

        if (m.clickUrl.isNotEmpty()) {
            holder.meta.text = "含跳转链接 · 点击查看详情"
            holder.meta.visibility = View.VISIBLE
        } else {
            holder.meta.visibility = View.GONE
        }
        holder.itemView.setOnClickListener { onClick(m) }
    }
}
