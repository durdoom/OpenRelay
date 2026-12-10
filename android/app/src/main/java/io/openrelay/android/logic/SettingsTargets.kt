package io.openrelay.android.logic

/**
 * Allowlisted Android settings screens for the open-intent "settings"
 * target (ADR-006 §5). The Go core holds the same allowlist
 * (mobile/actions.go) and validates every request BEFORE this mapping
 * runs; the two lists must change together.
 *
 * Values are the android.provider.Settings action strings, spelled out
 * so this file stays pure Kotlin and unit-tests on the JVM.
 */
object SettingsTargets {

    const val WIFI = "wifi"
    const val BLUETOOTH = "bluetooth"
    const val DISPLAY = "display"
    const val APPS = "apps"
    const val BATTERY = "battery"

    private val actions = mapOf(
        WIFI to "android.settings.WIFI_SETTINGS",
        BLUETOOTH to "android.settings.BLUETOOTH_SETTINGS",
        DISPLAY to "android.settings.DISPLAY_SETTINGS",
        APPS to "android.settings.APPLICATION_SETTINGS",
        BATTERY to "android.settings.BATTERY_SAVER_SETTINGS",
    )

    /** All allowlisted target names, sorted (for error text). */
    fun names(): List<String> = actions.keys.sorted()

    /** True if [name] is on the allowlist. */
    fun isValid(name: String): Boolean = actions.containsKey(name)

    /** The Settings intent action for [name], or null when not allowlisted. */
    fun action(name: String): String? = actions[name]
}
