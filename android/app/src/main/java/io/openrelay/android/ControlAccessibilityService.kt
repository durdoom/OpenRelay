package io.openrelay.android

import android.accessibilityservice.AccessibilityService
import android.accessibilityservice.GestureDescription
import android.graphics.Path
import android.util.Log
import android.view.ViewConfiguration
import io.openrelay.android.logic.StrokeMath

/**
 * Control seam (ADR-006 §1/§3): the ONLY privileged thing this service
 * does is dispatchGesture. It reads no window content
 * (canRetrieveWindowContent=false), starts nothing, and does nothing
 * unless the Go core asks for a gesture while a share is active.
 */
class ControlAccessibilityService : AccessibilityService() {

    companion object {
        private const val TAG = "OpenRelayControl"

        @Volatile
        var instance: ControlAccessibilityService? = null
            private set
    }

    override fun onServiceConnected() {
        super.onServiceConnected()
        instance = this
    }

    override fun onAccessibilityEvent(event: android.view.accessibility.AccessibilityEvent?) {
        // Intentionally empty: no monitoring (ADR-006 §3).
    }

    override fun onInterrupt() {}

    override fun onDestroy() {
        if (instance === this) instance = null
        super.onDestroy()
    }

    // ---- gesture primitives (called via AndroidInjector) ----

    /** Quick still press. */
    fun tap(x: Int, y: Int) {
        stroke(x.toLong(), y.toLong(), x.toLong(), y.toLong(), StrokeMath.TAP_MS)
    }

    /**
     * Replay of a remote long-press: the Go mapper already waited out
     * the user's hold, so hold longer than the system long-press
     * timeout to trigger the target's own long-click behavior.
     */
    fun longClick(x: Int, y: Int) {
        stroke(
            x.toLong(), y.toLong(), x.toLong(), y.toLong(),
            ViewConfiguration.getLongPressTimeout() + 150,
        )
    }

    fun swipe(x1: Int, y1: Int, x2: Int, y2: Int, durationMs: Int) {
        stroke(x1.toLong(), y1.toLong(), x2.toLong(), y2.toLong(), durationMs)
    }

    /** Wheel scroll: finger moves opposite the wheel delta. */
    fun scroll(x: Int, y: Int, dy: Int) {
        val fingerDy = StrokeMath.scrollFingerDy(dy)
        stroke(x.toLong(), y.toLong(), x.toLong(), (y + fingerDy).toLong(), StrokeMath.swipeDurationMs(Math.abs(fingerDy).toFloat()))
    }

    /**
     * Pinch: two mirrored strokes dispatched in one gesture so they run
     * simultaneously (zoom in when the radius grows).
     */
    fun pinch(cx: Int, cy: Int, startRadius: Int, endRadius: Int, durationMs: Int) {
        val svc = this
        val metrics = resources.displayMetrics
        val maxDim = minOf(metrics.widthPixels, metrics.heightPixels).toFloat()
        val r0 = StrokeMath.clampRadius(startRadius.toFloat(), maxDim)
        val r1 = StrokeMath.clampRadius(endRadius.toFloat(), maxDim)
        val dur = StrokeMath.pinchDurationMs(Math.abs(endRadius - startRadius).toFloat())

        val p1 = Path().apply {
            moveTo((cx - r0).toLong().toFloat(), cy.toFloat())
            lineTo((cx - r1).toLong().toFloat(), cy.toFloat())
        }
        val p2 = Path().apply {
            moveTo((cx + r0).toLong().toFloat(), cy.toFloat())
            lineTo((cx + r1).toLong().toFloat(), cy.toFloat())
        }
        val s1 = GestureDescription.StrokeDescription(p1, 0L, dur.toLong())
        val s2 = GestureDescription.StrokeDescription(p2, 0L, dur.toLong())
        val gesture = GestureDescription.Builder()
            .addStroke(s1)
            .addStroke(s2)
            .build()
        val started = svc.dispatchGesture(gesture, callback(), null)
        if (!started) Log.w(TAG, "pinch rejected")
    }

    private fun stroke(x1: Long, y1: Long, x2: Long, y2: Long, durationMs: Int) {
        val path = Path().apply {
            moveTo(x1.toFloat(), y1.toFloat())
            lineTo(x2.toFloat(), y2.toFloat())
        }
        val gesture = GestureDescription.Builder()
            .addStroke(GestureDescription.StrokeDescription(path, 0L, durationMs.toLong()))
            .build()
        val started = dispatchGesture(gesture, callback(), null)
        if (!started) Log.w(TAG, "gesture rejected")
    }

    private fun callback() = object : AccessibilityService.GestureResultCallback() {
        override fun onCompleted(gestureDescription: GestureDescription?) {}

        override fun onCancelled(gestureDescription: GestureDescription?) {
            Log.w(TAG, "gesture cancelled by system")
        }
    }

    /**
     * Wizard self-test (ADR-006 §3): inject one tap at the given screen
     * point. The wizard places a tappable target exactly there; when it
     * wiggles, real gesture injection is proven.
     */
    fun selfTestTap(x: Int, y: Int) = tap(x, y)
}
