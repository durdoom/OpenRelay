package io.openrelay.android

import android.util.Log
import io.openrelay.mobile.Injector

/**
 * Bridges the Go Injector seam to the two Android services (ADR-006 §1):
 * gestures go to [ControlAccessibilityService], text to [OpenRelayIme].
 * Every call surfaces a Go error when the seam is not armed — never a
 * silent drop.
 */
object AndroidInjector : Injector {

    private const val TAG = "OpenRelayInject"

    private fun control(): ControlAccessibilityService =
        ControlAccessibilityService.instance
            ?: throw IllegalStateException("control service is off (wizard step 2)")

    private fun ime(): OpenRelayIme =
        OpenRelayIme.instance ?: throw IllegalStateException("typing keyboard is off (wizard step 2)")

    override fun tap(x: Int, y: Int) {
        control().tap(x, y)
    }

    override fun longClick(x: Int, y: Int) {
        control().longClick(x, y)
    }

    override fun swipe(x1: Int, y1: Int, x2: Int, y2: Int, durationMs: Int) {
        control().swipe(x1, y1, x2, y2, durationMs)
    }

    override fun scroll(x: Int, y: Int, dy: Int) {
        control().scroll(x, y, dy)
    }

    override fun pinch(cx: Int, cy: Int, startRadius: Int, endRadius: Int, durationMs: Int) {
        control().pinch(cx, cy, startRadius, endRadius, durationMs)
    }

    override fun commitText(text: String?) {
        ime().commit(text ?: "")
    }

    override fun deleteBackward() {
        ime().deleteBackward()
    }

    override fun textReady(): Boolean = try {
        OpenRelayIme.instance?.ready() ?: false
    } catch (e: Exception) {
        Log.w(TAG, "textReady failed", e)
        false
    }
}
