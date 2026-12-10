package io.openrelay.android.logic

/**
 * State machine for the four-step setup wizard (ADR-006 §3). Pure
 * Kotlin so it unit-tests on the JVM; persistence is a compact bit
 * string in SharedPreferences.
 *
 * Steps: (1) what this app does, (2) enable the two Android switches
 * (accessibility control + IME), (3) a hands-on self test of both
 * seams, (4) done. The user can always redo the wizard.
 */
class WizardState(
    var introSeen: Boolean = false,
    var controlOn: Boolean = false,
    var keyboardOn: Boolean = false,
    var controlTested: Boolean = false,
    var typingTested: Boolean = false,
    var completed: Boolean = false,
) {

    /** Both Android switches are on; step 3 can run. */
    fun readyForTest(): Boolean = controlOn && keyboardOn

    /** Both seams proved themselves in step 3. */
    fun allTested(): Boolean = controlTested && typingTested

    /** The step the wizard should show (1..4). */
    fun currentStep(): Int = when {
        !introSeen -> 1
        !readyForTest() -> 2
        !allTested() -> 3
        else -> 4
    }

    /** Encode as a 6-char bit string, oldest field first. */
    fun encode(): String =
        listOf(introSeen, controlOn, keyboardOn, controlTested, typingTested, completed)
            .joinToString("") { if (it) "1" else "0" }

    override fun toString(): String = "WizardState(${encode()})"

    companion object {
        const val ENCODED_LENGTH = 6

        /** Decode tolerantly: anything malformed yields a fresh state. */
        fun decode(raw: String?): WizardState {
            val s = raw ?: return WizardState()
            if (s.length != ENCODED_LENGTH || s.any { it != '0' && it != '1' }) {
                return WizardState()
            }
            return WizardState(
                introSeen = s[0] == '1',
                controlOn = s[1] == '1',
                keyboardOn = s[2] == '1',
                controlTested = s[3] == '1',
                typingTested = s[4] == '1',
                completed = s[5] == '1',
            )
        }
    }
}
