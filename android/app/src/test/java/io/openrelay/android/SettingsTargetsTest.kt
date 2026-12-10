package io.openrelay.android

import io.openrelay.android.logic.SettingsTargets
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * The Kotlin settings allowlist must stay in lockstep with the Go-side
 * allowlist in mobile/actions.go (ADR-006 §5).
 */
class SettingsTargetsTest {

    @Test
    fun `all five documented targets resolve`() {
        assertEquals(
            "android.settings.WIFI_SETTINGS",
            SettingsTargets.action("wifi"),
        )
        assertEquals(
            "android.settings.BLUETOOTH_SETTINGS",
            SettingsTargets.action("bluetooth"),
        )
        assertEquals(
            "android.settings.DISPLAY_SETTINGS",
            SettingsTargets.action("display"),
        )
        assertEquals(
            "android.settings.APPLICATION_SETTINGS",
            SettingsTargets.action("apps"),
        )
        assertEquals(
            "android.settings.BATTERY_SAVER_SETTINGS",
            SettingsTargets.action("battery"),
        )
    }

    @Test
    fun `unknown or hostile names are rejected`() {
        assertNull(SettingsTargets.action("location"))
        assertNull(SettingsTargets.action(""))
        assertNull(SettingsTargets.action("developer"))
        assertNull(SettingsTargets.action("wifi;rm -rf"))
        assertFalse(SettingsTargets.isValid("security"))
        assertFalse(SettingsTargets.isValid("WIFI")) // case-sensitive, Go side too
    }

    @Test
    fun `exactly five names are allowlisted`() {
        assertEquals(5, SettingsTargets.names().size)
        for (n in SettingsTargets.names()) {
            assertTrue(SettingsTargets.isValid(n))
            assertTrue(SettingsTargets.action(n)!!.startsWith("android.settings."))
        }
    }
}
