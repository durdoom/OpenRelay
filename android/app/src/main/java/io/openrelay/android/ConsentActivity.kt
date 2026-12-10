package io.openrelay.android

import android.content.Intent
import android.media.projection.MediaProjectionManager
import android.os.Bundle
import android.widget.Button
import android.widget.TextView
import android.widget.Toast
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatActivity

/**
 * Incoming-request prompt (ADR-006 §4). Shown as a full-screen intent
 * (works on the lock screen). Accept runs the system projection dialog;
 * only after BOTH consents does the share start. Decline — or denying
 * the projection dialog — ends the request with no share.
 */
class ConsentActivity : AppCompatActivity() {

    companion object {
        const val EXTRA_NONCE = "nonce"
        const val EXTRA_FROM = "from"
        const val NOTIF_ID = 7
    }

    private var nonce: String? = null

    private val projectionLauncher =
        registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { result ->
            val n = nonce
            val data = result.data
            when {
                n == null -> finish()
                result.resultCode == RESULT_OK && data != null -> {
                    HostHolder.accept(this, n)
                    HostHolder.onShareStarted()
                    val service = Intent(this, ShareService::class.java)
                        .setAction(ShareService.ACTION_START)
                        .putExtra(ShareService.EXTRA_RESULT_CODE, result.resultCode)
                        .putExtra(ShareService.EXTRA_RESULT_DATA, data)
                    startForegroundService(service)
                    finish()
                }
                else -> {
                    // Projection denied: end the request with no share.
                    HostHolder.decline(this, n)
                    finish()
                }
            }
        }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        HostHolder.dismissPromptNotification(this)
        setContentView(R.layout.activity_consent)

        val from = intent?.getStringExtra(EXTRA_FROM) ?: "Unknown device"
        nonce = intent?.getStringExtra(EXTRA_NONCE) ?: run {
            // Prompt expired while the system dialog was up.
            setContentView(R.layout.activity_consent)
            findViewById<TextView>(R.id.prompt_from).text = getString(R.string.prompt_expired)
            findViewById<Button>(R.id.btn_accept).isEnabled = false
            findViewById<Button>(R.id.btn_decline).isEnabled = false
            return
        }

        findViewById<TextView>(R.id.prompt_from).text = getString(R.string.prompt_body, from)
        findViewById<Button>(R.id.btn_accept).setOnClickListener {
            val n = nonce ?: return@setOnClickListener
            val pm = getSystemService(MEDIA_PROJECTION_SERVICE) as MediaProjectionManager
            projectionLauncher.launch(pm.createScreenCaptureIntent())
        }
        findViewById<Button>(R.id.btn_decline).setOnClickListener {
            nonce?.let { HostHolder.decline(this, it) }
            finish()
        }
    }
}
