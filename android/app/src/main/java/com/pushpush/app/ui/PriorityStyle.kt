package com.pushpush.app.ui

import android.content.Context
import android.graphics.drawable.GradientDrawable
import androidx.core.content.ContextCompat
import com.pushpush.app.R

data class PriorityStyle(
    val label: String,
    val accent: Int,
    val badgeBg: Int,
    val border: Int
) {
    fun pillBackground(radiusPx: Float): GradientDrawable = GradientDrawable().apply {
        shape = GradientDrawable.RECTANGLE
        cornerRadius = radiusPx
        setColor(badgeBg)
    }

    fun cardBackground(context: Context): GradientDrawable {
        val dp = context.resources.displayMetrics.density
        return GradientDrawable().apply {
            shape = GradientDrawable.RECTANGLE
            cornerRadius = 16f * dp
            setColor(ContextCompat.getColor(context, R.color.surface))
        }
    }

    companion object {
        fun of(context: Context, priority: Int): PriorityStyle {
            fun color(res: Int) = ContextCompat.getColor(context, res)
            return when {
                priority <= 1 -> PriorityStyle("低优先级", color(R.color.prio_low_text), color(R.color.prio_low_bg), color(R.color.prio_low_border))
                priority == 2 -> PriorityStyle("较低", color(R.color.prio_lower_text), color(R.color.prio_lower_bg), color(R.color.prio_lower_border))
                priority == 3 -> PriorityStyle("普通", color(R.color.prio_normal_text), color(R.color.prio_normal_bg), color(R.color.prio_normal_border))
                priority == 4 -> PriorityStyle("高优先级", color(R.color.prio_high_text), color(R.color.prio_high_bg), color(R.color.prio_high_border))
                else -> PriorityStyle("紧急", color(R.color.prio_urgent_text), color(R.color.prio_urgent_bg), color(R.color.prio_urgent_border))
            }
        }
    }
}
