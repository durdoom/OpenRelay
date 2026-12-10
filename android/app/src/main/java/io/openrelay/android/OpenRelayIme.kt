package io.openrelay.android

import android.inputmethodservice.InputMethodService
import android.view.inputmethod.EditorInfo
import android.view.inputmethod.InputConnection

/**
 * Text seam (ADR-006 §1): a minimal IME with no keyboard UI of its own.
 * The Go core commits remote text through it into whatever field is
 * focused; it types nothing on its own.
 */
class OpenRelayIme : InputMethodService() {

    companion object {
        @Volatile
        var instance: OpenRelayIme? = null
            private set
    }

    override fun onStartInputView(info: EditorInfo?, restarting: Boolean) {
        super.onStartInputView(info, restarting)
        instance = this
    }

    override fun onFinishInputView(finishingInput: Boolean) {
        if (instance === this) instance = null
        super.onFinishInputView(finishingInput)
    }

    /** Commit remote text into the focused field. */
    fun commit(text: String) {
        val ic: InputConnection = currentInputConnection
            ?: throw IllegalStateException("no focused text field")
        ic.commitText(text, 1)
    }

    /** Delete one character before the cursor. */
    fun deleteBackward() {
        val ic = currentInputConnection
            ?: throw IllegalStateException("no focused text field")
        ic.deleteSurroundingText(1, 0)
    }

    /** True while a field is focused and the IME can type. */
    fun ready(): Boolean = instance === this && currentInputConnection != null
}
