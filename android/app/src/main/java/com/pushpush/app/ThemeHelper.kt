package com.pushpush.app

import android.content.Context
import androidx.appcompat.app.AppCompatDelegate

object ThemeHelper {
    const val MODE_SYSTEM = "system"
    const val MODE_LIGHT = "light"
    const val MODE_DARK = "dark"

    private const val PREF_FILE = "ui_settings"
    private const val KEY_THEME = "theme_mode"

    fun getMode(context: Context): String {
        val raw = context.getSharedPreferences(PREF_FILE, Context.MODE_PRIVATE)
            .getString(KEY_THEME, MODE_SYSTEM)
        return when (raw) {
            MODE_LIGHT, MODE_DARK -> raw
            else -> MODE_SYSTEM
        }
    }

    fun applySaved(context: Context) {
        AppCompatDelegate.setDefaultNightMode(toNightMode(getMode(context)))
    }

    fun setMode(context: Context, mode: String) {
        context.getSharedPreferences(PREF_FILE, Context.MODE_PRIVATE)
            .edit()
            .putString(KEY_THEME, mode)
            .apply()
        AppCompatDelegate.setDefaultNightMode(toNightMode(mode))
    }

    fun labelFor(mode: String): String = when (mode) {
        MODE_LIGHT -> "浅色模式"
        MODE_DARK -> "深色模式"
        else -> "跟随系统"
    }

    private fun toNightMode(mode: String): Int = when (mode) {
        MODE_LIGHT -> AppCompatDelegate.MODE_NIGHT_NO
        MODE_DARK -> AppCompatDelegate.MODE_NIGHT_YES
        else -> AppCompatDelegate.MODE_NIGHT_FOLLOW_SYSTEM
    }
}
