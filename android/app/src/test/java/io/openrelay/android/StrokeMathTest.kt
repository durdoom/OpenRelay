package io.openrelay.android

import io.openrelay.android.logic.StrokeMath
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

/** Gesture math bounds (ADR-006 §1 replay feel). */
class StrokeMathTest {

    @Test
    fun `swipe duration scales with distance within bounds`() {
        assertEquals(StrokeMath.MIN_SWIPE_MS, StrokeMath.swipeDurationMs(0f))
        assertEquals(StrokeMath.MIN_SWIPE_MS, StrokeMath.swipeDurationMs(3f))
        assertTrue(StrokeMath.swipeDurationMs(400f) > StrokeMath.swipeDurationMs(50f))
        assertEquals(StrokeMath.MAX_SWIPE_MS, StrokeMath.swipeDurationMs(5000f))
        assertEquals(StrokeMath.MIN_SWIPE_MS, StrokeMath.swipeDurationMs(-100f)) // clamped
    }

    @Test
    fun `wheel delta inverts to finger direction`() {
        // Wheel DOWN (positive, content scrolls up) → finger moves UP (negative).
        assertEquals(-120, StrokeMath.scrollFingerDy(120))
        assertEquals(120, StrokeMath.scrollFingerDy(-120))
    }

    @Test
    fun `pinch duration bounded`() {
        assertEquals(StrokeMath.MIN_SWIPE_MS, StrokeMath.pinchDurationMs(0f))
        assertTrue(StrokeMath.pinchDurationMs(2000f) <= 600)
    }

    @Test
    fun `pinch radius stays on screen`() {
        assertEquals(1f, StrokeMath.clampRadius(0f, 1080f))
        assertEquals(524f, StrokeMath.clampRadius(5000f, 1080f)) // 1080/2 - 16
        assertEquals(50f, StrokeMath.clampRadius(50f, 1080f))
        assertEquals(1f, StrokeMath.clampRadius(-5f, 100f))
        assertEquals(1f, StrokeMath.clampRadius(10f, 10f)) // tiny screen still sane
    }
}
