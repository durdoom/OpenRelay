package io.openrelay.android

import io.openrelay.android.logic.WizardState
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class WizardStateTest {

    @Test
    fun `fresh state starts at step 1`() {
        val s = WizardState()
        assertEquals(1, s.currentStep())
        assertFalse(s.readyForTest())
        assertFalse(s.allTested())
        assertFalse(s.completed)
    }

    @Test
    fun `progression through the four steps`() {
        val s = WizardState()
        s.introSeen = true
        assertEquals(2, s.currentStep())
        s.controlOn = true
        assertEquals(2, s.currentStep()) // keyboard still off
        s.keyboardOn = true
        assertEquals(3, s.currentStep())
        assertTrue(s.readyForTest())
        s.controlTested = true
        assertEquals(3, s.currentStep()) // typing untested
        assertFalse(s.allTested())
        s.typingTested = true
        assertEquals(4, s.currentStep())
        assertTrue(s.allTested())
    }

    @Test
    fun `encode-decode round trip`() {
        val s = WizardState(
            introSeen = true, controlOn = false, keyboardOn = true,
            controlTested = true, typingTested = false, completed = false,
        )
        val decoded = WizardState.decode(s.encode())
        assertEquals(s.introSeen, decoded.introSeen)
        assertEquals(s.controlOn, decoded.controlOn)
        assertEquals(s.keyboardOn, decoded.keyboardOn)
        assertEquals(s.controlTested, decoded.controlTested)
        assertEquals(s.typingTested, decoded.typingTested)
        assertEquals(s.completed, decoded.completed)
    }

    @Test
    fun `decode rejects malformed strings`() {
        for (bad in listOf(null, "", "101", "1111111", "abcdef", "11011 ")) {
            val s = WizardState.decode(bad)
            assertFalse("bad input $bad must not decode completed", s.completed)
            assertFalse(s.introSeen)
        }
    }

    @Test
    fun `decode of all-off and all-on`() {
        assertFalse(WizardState.decode("000000").introSeen)
        assertTrue(WizardState.decode("111111").completed)
    }
}
