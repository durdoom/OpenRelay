package io.openrelay.android.logic

import kotlin.math.max
import kotlin.math.min

/**
 * Pure math for replayed gestures (ADR-006 §1). The Go mapper decides
 * WHICH gesture to perform; this decides HOW it feels on screen
 * (durations scale with distance, radii stay on screen). Unit-tested on
 * the JVM; the accessibility service only applies the results.
 */
object StrokeMath {

    /** Gesture speed bounds, milliseconds (mirrors mobile/gesture.go). */
    const val MIN_SWIPE_MS = 120
    const val MAX_SWIPE_MS = 400

    /** Pixels traversed per millisecond at mid-speed. */
    const val PX_PER_MS = 6.0f

    /** A long-press replay needs to exceed the system long-press timeout. */
    const val LONG_PRESS_MS = 650

    /** Tap: a short still press. */
    const val TAP_MS = 60

    /**
     * Duration for a swipe of [distPx] pixels: fast flicks for short
     * moves, capped for long ones. Sub-[PX_PER_MS] jitters stay at the
     * minimum (they are effectively still presses).
     */
    fun swipeDurationMs(distPx: Float): Int {
        val d = max(0f, distPx)
        if (d < PX_PER_MS) return MIN_SWIPE_MS
        return (MIN_SWIPE_MS + d / PX_PER_MS).toInt().coerceIn(MIN_SWIPE_MS, MAX_SWIPE_MS)
    }

    /**
     * Finger travel direction for a wheel notch: browser wheel deltas
     * are positive scrolling DOWN (content moves up), so the replayed
     * finger moves the opposite way (a downward finger swipe scrolls
     * content up).
     */
    fun scrollFingerDy(wheelDy: Int): Int = -wheelDy

    /**
     * Pinch duration from the radius change: bigger moves get more time.
     */
    fun pinchDurationMs(radiusDeltaPx: Float): Int {
        val d = max(0f, radiusDeltaPx)
        return (MIN_SWIPE_MS + d / PX_PER_MS).toInt().coerceIn(MIN_SWIPE_MS, 600)
    }

    /**
     * Clamp a pinch radius so both touch points stay on a screen of
     * [maxDim] pixels (radii are measured from the pinch center).
     */
    fun clampRadius(radiusPx: Float, maxDim: Float): Float =
        min(max(1f, radiusPx), max(1f, maxDim / 2f - 16f))
}
