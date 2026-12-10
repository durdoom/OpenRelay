package io.openrelay.android

import android.Manifest
import android.content.Intent
import android.media.projection.MediaProjectionManager
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.provider.Settings
import android.text.TextUtils
import android.view.View
import android.widget.Button
import android.widget.TextView
import android.widget.Toast
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatActivity

/**
 * Home screen (ADR-006 §3): shows the three things a helper needs (the
 * code, the connection state, the two switches), plus the big Share
 * button. Plain words, large type.
 */
class MainActivity : AppCompatActivity() {

    companion object {
        const val EXTRA_INSTALL_SESSION = "install_session"
    }

    private lateinit var statusView: TextView
    private lateinit var shareRow: TextView
    private lateinit var controlRow: TextView
    private lateinit var keyboardRow: TextView
    private lateinit var shareButton: Button
    private lateinit var stopButton: Button

    private val projectionLauncher =
        registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { result ->
            val data = result.data
            if (result.resultCode == RESULT_OK && data != null) {
                val service = Intent(this, ShareService::class.java)
                    .setAction(ShareService.ACTION_START)
                    .putExtra(ShareService.EXTRA_RESULT_CODE, result.resultCode)
                    .putExtra(ShareService.EXTRA_RESULT_DATA, data)
                startForegroundService(service)
                HostHolder.onShareStarted()
            } else {
                Toast.makeText(this, R.string.error_generic, Toast.LENGTH_LONG).show()
            }
        }

    private val notifPermissionLauncher =
        registerForActivityResult(ActivityResultContracts.RequestPermission()) { refresh() }

    private val uiTick = { refresh() }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        HostHolder.init(applicationContext)
        setContentView(R.layout.activity_main)

        statusView = findViewById(R.id.status_connection)
        shareRow = findViewById(R.id.row_sharing)
        controlRow = findViewById(R.id.row_control)
        keyboardRow = findViewById(R.id.row_keyboard)
        shareButton = findViewById(R.id.btn_share)
        stopButton = findViewById(R.id.btn_stop)

        findViewById<Button>(R.id.btn_setup).setOnClickListener {
            startActivity(Intent(this, SetupWizardActivity::class.java))
        }
        findViewById<Button>(R.id.btn_connect).setOnClickListener {
            val field = findViewById<TextView>(R.id.server_url)
            HostHolder.setServerUrl(this, field.text.toString())
            HostHolder.startHost()
            refresh()
        }
        shareButton.setOnClickListener {
            if (!HostHolder.wizardState(this).completed) {
                startActivity(Intent(this, SetupWizardActivity::class.java))
                return@setOnClickListener
            }
            val pm = getSystemService(MEDIA_PROJECTION_SERVICE) as MediaProjectionManager
            projectionLauncher.launch(pm.createScreenCaptureIntent())
        }
        stopButton.setOnClickListener {
            HostHolder.stopSharing(this)
            refresh()
        }

        handleInstallResult(intent)

        if (Build.VERSION.SDK_INT >= 33 &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) !=
            android.content.pm.PackageManager.PERMISSION_GRANTED
        ) {
            notifPermissionLauncher.launch(Manifest.permission.POST_NOTIFICATIONS)
        }
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        handleInstallResult(intent)
    }

    /** install-apk result lands here via the PackageInstaller callback. */
    private fun handleInstallResult(intent: Intent?) {
        if (intent?.hasExtra(EXTRA_INSTALL_SESSION) != true) return
        Toast.makeText(this, R.string.wizard_s4_title, Toast.LENGTH_LONG).show()
    }

    override fun onResume() {
        super.onResume()
        HostHolder.UiBus.register(uiTick)
        refresh()
    }

    override fun onPause() {
        super.onPause()
        HostHolder.UiBus.unregister(uiTick)
    }

    private fun refresh() {
        val h = HostHolder.host ?: return
        val sharing = HostHolder.sharing

        shareRow.visibility = if (sharing) View.VISIBLE else View.GONE
        shareButton.visibility = if (sharing) View.GONE else View.VISIBLE
        stopButton.visibility = if (sharing) View.VISIBLE else View.GONE

        statusView.text = when (HostHolder.lastStatus) {
            "online" -> getText(R.string.status_connected)
            "connecting" -> getText(R.string.status_connecting)
            else -> getText(R.string.status_disconnected)
        }

        controlRow.text = getString(
            R.string.status_control,
            if (controlServiceOn()) getText(R.string.status_on) else getText(R.string.status_off),
        )
        keyboardRow.text = getString(
            R.string.status_keyboard,
            if (imeOn()) getText(R.string.status_on) else getText(R.string.status_off),
        )

        findViewById<TextView>(R.id.my_password).text =
            getString(R.string.my_password, h.password())
        findViewById<TextView>(R.id.my_device).text =
            getString(R.string.my_device, h.deviceID())
        findViewById<TextView>(R.id.server_url).setText(HostHolder.serverUrl(this))
    }

    private fun controlServiceOn(): Boolean {
        val expected = "$packageName/${ControlAccessibilityService::class.java.name}"
        val enabled = Settings.Secure.getString(
            contentResolver, Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES,
        ) ?: return false
        val splitter = TextUtils.SimpleStringSplitter(':')
        splitter.setString(enabled)
        for (entry in splitter) {
            if (entry.equals(expected, ignoreCase = true)) return true
        }
        return false
    }

    private fun imeOn(): Boolean {
        val id = Settings.Secure.getString(contentResolver, Settings.Secure.DEFAULT_INPUT_METHOD)
        return id?.contains(packageName) == true
    }
}
