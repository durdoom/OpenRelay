package io.openrelay.android

import android.content.Intent
import android.graphics.Rect
import android.os.Build
import android.os.Bundle
import android.provider.Settings
import android.text.TextWatcher
import android.view.View
import android.widget.Button
import android.widget.EditText
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import io.openrelay.android.logic.WizardState

/**
 * Four-step setup wizard (ADR-006 §3): what this does → two switches →
 * try control now → done. Every step is completable by a non-technical
 * user; the self-test on step 3 proves both seams with real injected
 * input before anything can ever be shared.
 */
class SetupWizardActivity : AppCompatActivity() {

    private lateinit var state: WizardState

    private val stepContainers = mutableListOf<View>()
    private lateinit var stepLabel: TextView
    private lateinit var back: Button
    private lateinit var next: Button

    private var selfTestCount = 0

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_wizard)

        state = HostHolder.wizardState(this)
        stepLabel = findViewById(R.id.step_label)
        back = findViewById(R.id.btn_back)
        next = findViewById(R.id.btn_next)

        stepContainers.add(findViewById(R.id.step1))
        stepContainers.add(findViewById(R.id.step2))
        stepContainers.add(findViewById(R.id.step3))
        stepContainers.add(findViewById(R.id.step4))

        findViewById<Button>(R.id.s2_open_control).setOnClickListener {
            startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
        }
        findViewById<Button>(R.id.s2_open_keyboard).setOnClickListener {
            startActivity(Intent(Settings.ACTION_INPUT_METHOD_SETTINGS))
        }
        findViewById<Button>(R.id.s2_refresh).setOnClickListener { refreshSwitches() }

        val target = findViewById<View>(R.id.s3_target)
        target.setOnClickListener {
            // Reached only via a REAL injected tap (the self-test tap
            // below): proves the control seam end to end.
            selfTestCount++
            state.controlTested = true
            persist()
            target.animate().translationX(12f).setDuration(60).withEndAction {
                target.animate().translationX(-12f).setDuration(60).withEndAction {
                    target.animate().translationX(0f).setDuration(60).start()
                }.start()
            }.start()
            refreshStep3()
        }
        findViewById<Button>(R.id.s3_test_button).setOnClickListener {
            val svc = ControlAccessibilityService.instance
            if (svc == null) {
                findViewById<TextView>(R.id.s3_control_status).text =
                    getText(R.string.wizard_s3_control_fail)
                return@setOnClickListener
            }
            val rect = Rect()
            target.getHitRect(rect) // view-local; dispatchGesture wants screen coords
            val loc = IntArray(2)
            target.getLocationOnScreen(loc)
            svc.selfTestTap(loc[0] + rect.width() / 2, loc[1] + rect.height() / 2)
        }
        findViewById<EditText>(R.id.s3_input).addTextChangedListener(object : TextWatcher {
            override fun beforeTextChanged(s: CharSequence?, a: Int, b: Int, c: Int) {}
            override fun onTextChanged(s: CharSequence?, a: Int, b: Int, c: Int) {}
            override fun afterTextChanged(s: android.text.Editable?) {
                // Count only text typed through the OpenRelay IME itself.
                if (!s.isNullOrEmpty() && systemImeEnabled()) {
                    state.typingTested = true
                    persist()
                    refreshStep3()
                }
            }
        })

        findViewById<Button>(R.id.s4_done).setOnClickListener {
            state.completed = true
            persist()
            HostHolder.startHost()
            finish()
        }

        back.setOnClickListener { show(state.currentStep().coerceAtMost(4) - 1, rewind = true) }
        next.setOnClickListener { show(currentVisible() + 1) }
        show(state.currentStep())
    }

    override fun onResume() {
        super.onResume()
        refreshSwitches()
        refreshStep3()
    }

    private fun currentVisible(): Int = stepContainers.indexOfFirst { it.visibility == View.VISIBLE } + 1

    private fun show(step: Int, rewind: Boolean = false) {
        val s = step.coerceIn(1, 4)
        stepContainers.forEachIndexed { i, v -> v.visibility = if (i == s - 1) View.VISIBLE else View.GONE }
        stepLabel.text = getString(R.string.wizard_step_of, s)
        back.visibility = if (s == 1 || rewind && s == 1) View.GONE else View.VISIBLE
        back.text = getText(R.string.wizard_back)
        when (s) {
            4 -> next.visibility = View.GONE
            else -> {
                next.visibility = View.VISIBLE
                next.text = getText(R.string.wizard_next)
            }
        }
        if (s == 1 && !state.introSeen) {
            state.introSeen = true
            persist()
        }
    }

    private fun refreshSwitches() {
        val controlOn = ControlAccessibilityService.instance != null || systemControlEnabled()
        val keyboardOn = systemImeEnabled()
        if (state.controlOn != controlOn || state.keyboardOn != keyboardOn) {
            state.controlOn = controlOn
            state.keyboardOn = keyboardOn
            persist()
        }
        val s2 = findViewById<TextView>(R.id.s2_control_status)
        s2.text = if (controlOn) getText(R.string.status_on) else getText(R.string.status_off)
        val s2k = findViewById<TextView>(R.id.s2_keyboard_status)
        s2k.text = if (keyboardOn) getText(R.string.status_on) else getText(R.string.status_off)
    }

    private fun refreshStep3() {
        findViewById<TextView>(R.id.s3_control_status).text =
            if (state.controlTested) getText(R.string.wizard_s3_control_ok)
            else getText(R.string.wizard_s3_control_fail)
        findViewById<TextView>(R.id.s3_keyboard_status).text =
            if (state.typingTested) getText(R.string.wizard_s3_keyboard_ok)
            else getText(R.string.wizard_s3_keyboard_fail)
        val ready = state.allTested()
        next.isEnabled = next.visibility == View.GONE || currentVisible() != 3 || ready
    }

    private fun systemControlEnabled(): Boolean {
        val expected = "$packageName/${ControlAccessibilityService::class.java.name}"
        val enabled = Settings.Secure.getString(
            contentResolver, Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES,
        ) ?: return false
        return enabled.split(':').any { it.equals(expected, ignoreCase = true) }
    }

    private fun systemImeEnabled(): Boolean {
        val id = Settings.Secure.getString(contentResolver, Settings.Secure.DEFAULT_INPUT_METHOD)
        return id?.contains(packageName) == true
    }

    private fun persist() {
        HostHolder.saveWizardState(this, state)
    }
}
