package com.pushpush.app.ui

import android.content.Context
import android.graphics.Color
import android.graphics.drawable.GradientDrawable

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
            cornerRadius = 12f * dp
            setColor(Color.WHITE)
            setStroke((1f * dp).toInt().coerceAtLeast(1), border)
        }
    }

    companion object {
        private val LOW = PriorityStyle(
            "低优先级", Color.parseColor("#64748B"), Color.parseColor("#F1F5F9"), Color.parseColor("#E2E8F0")
        )
        private val LOWER = PriorityStyle(
            "较低", Color.parseColor("#0284C7"), Color.parseColor("#E0F2FE"), Color.parseColor("#BAE6FD")
        )
        private val NORMAL = PriorityStyle(
            "普通", Color.parseColor("#2563EB"), Color.parseColor("#DBEAFE"), Color.parseColor("#BFDBFE")
        )
        private val HIGH = PriorityStyle(
            "高优先级", Color.parseColor("#EA580C"), Color.parseColor("#FFEDD5"), Color.parseColor("#FED7AA")
        )
        private val URGENT = PriorityStyle(
            "紧急", Color.parseColor("#DC2626"), Color.parseColor("#FEE2E2"), Color.parseColor("#FCA5A5")
        )

        fun of(priority: Int): PriorityStyle = when {
            priority <= 1 -> LOW
            priority == 2 -> LOWER
            priority == 3 -> NORMAL
            priority == 4 -> HIGH
            else -> URGENT
        }
    }
}
