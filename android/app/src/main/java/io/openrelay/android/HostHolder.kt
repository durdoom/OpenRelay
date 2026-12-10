package io.openrelay.android

import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.os.Handler
import android.os.Looper
import android.util.Log
import io.openrelay.mobile.Host
import io.openrelay.mobile.EventListener
import java.io.File

/**
 * Process-wide owner of the Go [Host] (the gomobile-bound openrelay/mobile
 * core). Routes Go callbacks onto the Android main thread and shows the
 * incoming-request prompt (ADR-006 §4).
 *
 * Threading contract: the Go side invokes EventListener callbacks
 * outside its own mutex, so it is safe for these handlers to call back
 * into the Host synchronously — we still hop to the main thread so
 * everything Android-side stays serialized.
 */
object HostHolder {

    private const val TAG = "OpenRelay"
    const val PREFS = "openrelay"
    const val KEY_SERVER_URL = "server_url"
    const val KEY_WIZARD = "wizard_state"

    /** How long the Accept/Decline prompt stays up (ADR-006 §4: 30 s). */
    private const val PROMPT_TIMEOUT_MS = 30_000L

    private val main = Handler(Looper.getMainLooper())

    @Volatile
    var host: Host? = null
        private set

    @Volatile
    var lastStatus: String = ""

    /** Nonce of the currently displayed prompt, if any. */
    @Volatile
    var pendingNonce: String? = null
        private set

    /** True while a screen share is active (drives the Share/Stop UI). */
    @Volatile
    var sharing: Boolean = false
        private set

    fun init(appContext: Context) {
        if (host != null) return
        val ctx = appContext.applicationContext
        val state = File(ctx.filesDir, "openrelay-state").apply { mkdirs() }
        val name = android.os.Build.MODEL?.takeIf { it.isNotBlank() } ?: "Android device"
        val h = Host(prefs(ctx).getString(KEY_SERVER_URL, "") ?: "", state.absolutePath, name)
        h.setEventListener(GoListener(ctx))
        h.setInjector(AndroidInjector)
        h.setActionExecutor(ActionsExecutor(ctx))
        host = h
    }

    fun prefs(ctx: Context) = ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE)

    /** Persist the server URL; the host picks it up on next Start. */
    fun setServerUrl(ctx: Context, url: String) {
        prefs(ctx).edit().putString(KEY_SERVER_URL, url.trim()).apply()
    }

    fun serverUrl(ctx: Context): String = prefs(ctx).getString(KEY_SERVER_URL, "") ?: ""

    // ---- wizard persistence (ADR-006 §3) ----

    fun wizardState(ctx: Context) = io.openrelay.android.logic.WizardState.decode(
        prefs(ctx).getString(KEY_WIZARD, null)
    )

    fun saveWizardState(ctx: Context, state: io.openrelay.android.logic.WizardState) {
        prefs(ctx).edit().putString(KEY_WIZARD, state.encode()).apply()
    }

    /** Connect to the helper server (idempotent). */
    fun startHost() {
        val h = host ?: return
        try {
            h.start()
        } catch (e: Exception) {
            Log.e(TAG, "host start failed", e)
        }
    }

    fun stopHost() {
        host?.stop()
    }

    private class GoListener(private val ctx: Context) : EventListener {
        override fun onStatus(state: String?) {
            lastStatus = state ?: ""
            main.post { UiBus.notifyStatus() }
        }

        override fun onShareRequested(nonce: String?, from: String?) {
            if (nonce == null) return
            main.post { showPrompt(ctx, nonce, from ?: "Unknown device") }
        }

        override fun onSharingChanged(active: Boolean) {
            sharing = active
            main.post {
                UiBus.notifySharing()
                if (!active) {
                    ctx.stopService(Intent(ctx, ShareService::class.java))
                    cancelPromptTimeout()
                }
            }
        }
    }

    // ---- incoming-request prompt (ADR-006 §4) ----

    private var promptTimeout: Runnable? = null

    private fun showPrompt(ctx: Context, nonce: String, from: String) {
        pendingNonce = nonce
        val nm = ctx.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        val tap = PendingIntent.getActivity(
            ctx, 1,
            Intent(ctx, ConsentActivity::class.java)
                .setFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP)
                .putExtra(ConsentActivity.EXTRA_NONCE, nonce)
                .putExtra(ConsentActivity.EXTRA_FROM, from),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val n = androidx.core.app.NotificationCompat.Builder(ctx, OpenRelayApp.CHANNEL_OWNER_MESSAGES)
            .setSmallIcon(R.drawable.ic_stat_openrelay)
            .setContentTitle(ctx.getString(R.string.prompt_title))
            .setContentText(ctx.getString(R.string.prompt_body, from))
            .setStyle(androidx.core.app.NotificationCompat.BigTextStyle()
                .bigText(ctx.getString(R.string.prompt_body, from)))
            .setPriority(androidx.core.app.NotificationCompat.PRIORITY_HIGH)
            .setCategory(androidx.core.app.NotificationCompat.CATEGORY_CALL)
            .setFullScreenIntent(tap, true)
            .setContentIntent(tap)
            .setAutoCancel(true)
            .setOngoing(true)
            .build()
        nm.notify(ConsentActivity.NOTIF_ID, n)
        schedulePromptTimeout(ctx, nonce)
    }

    private fun schedulePromptTimeout(ctx: Context, nonce: String) {
        cancelPromptTimeout()
        promptTimeout = Runnable { if (pendingNonce == nonce) decline(ctx, nonce) }
            .also { main.postDelayed(it, PROMPT_TIMEOUT_MS) }
    }

    private fun cancelPromptTimeout() {
        promptTimeout?.let { main.removeCallbacks(it) }
        promptTimeout = null
    }

    /** User tapped Accept on the prompt (projection dialog follows). */
    fun accept(ctx: Context, nonce: String) {
        if (pendingNonce != nonce) return
        pendingNonce = null
        cancelPromptTimeout()
        dismissPromptNotification(ctx)
        host?.grantConsent(nonce)
    }

    /** User tapped Decline, the prompt expired, or projection was denied. */
    fun decline(ctx: Context, nonce: String) {
        if (pendingNonce != nonce) return
        pendingNonce = null
        cancelPromptTimeout()
        dismissPromptNotification(ctx)
        host?.denyConsent(nonce)
    }

    fun dismissPromptNotification(ctx: Context) {
        val nm = ctx.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        nm.cancel(ConsentActivity.NOTIF_ID)
    }

    /** A user-initiated share (Share button): no prompt involved. */
    fun onShareStarted() {
        sharing = true
        UiBus.notifySharing()
    }

    /** Stop from the notification or the app: tear down everything. */
    fun stopSharing(ctx: Context) {
        host?.stopSharing()
        ctx.stopService(Intent(ctx, ShareService::class.java))
    }

    /** Simple UI event bus for MainActivity/ConsentActivity refreshes. */
    object UiBus {
        private val listeners = mutableListOf<() -> Unit>()

        fun register(l: () -> Unit) {
            listeners.add(l)
        }

        fun unregister(l: () -> Unit) {
            listeners.removeAll { it === l }
        }

        fun notifyStatus() {
            listeners.forEach { it() }
        }

        fun notifySharing() {
            listeners.forEach { it() }
        }
    }
}
