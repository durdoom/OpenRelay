package io.openrelay.android

import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.os.Environment
import android.os.StatFs
import android.telecom.TelecomManager
import android.util.Log
import io.openrelay.mobile.ActionExecutor
import io.openrelay.mobile.DeviceInfoResult
import io.openrelay.mobile.Mobile
import io.openrelay.android.logic.SettingsTargets

/**
 * Actions seam (ADR-006 В§5): the platform side of device-info,
 * open-intent, show-notification, and install-apk. The Go core
 * validates every argument against the В§5 table BEFORE calling in, so
 * these methods trust-but-recheck cheaply and focus on Android
 * mechanics. Errors travel back to the controller as action-result
 * error strings.
 */
class ActionsExecutor(private val ctx: Context) : ActionExecutor {

    private val tag = "OpenRelayActions"

    // ---- device-info ----

    override fun deviceInfo(): DeviceInfoResult {
        val info = DeviceInfoResult()
        info.androidRelease = Build.VERSION.RELEASE ?: "?"
        info.storageFreeMB = try {
            StatFs(Environment.getDataDirectory().path).availableBytes / (1024L * 1024L)
        } catch (e: Exception) {
            -1
        }
        try {
            val battery = ctx.registerReceiver(null, android.content.IntentFilter(Intent.ACTION_BATTERY_CHANGED))
            if (battery != null) {
                val level = battery.getIntExtra("level", -1)
                val scale = battery.getIntExtra("scale", 100)
                val plugged = battery.getIntExtra("plugged", 0)
                if (level >= 0 && scale > 0) {
                    info.batteryPct = (level * 100 / scale)
                }
                val status = battery.getIntExtra("status", -1)
                info.charging = plugged != 0 ||
                    status == android.os.BatteryManager.BATTERY_STATUS_CHARGING ||
                    status == android.os.BatteryManager.BATTERY_STATUS_FULL
            }
        } catch (e: Exception) {
            Log.w(tag, "battery probe failed", e)
        }
        info.defaultBrowser = try {
            val pm = ctx.packageManager
            val intent = Intent(Intent.ACTION_VIEW, Uri.parse("https://example.com"))
            pm.resolveActivity(intent, PackageManager.MATCH_DEFAULT_ONLY)
                ?.activityInfo?.packageName ?: "?"
        } catch (e: Exception) {
            "?"
        }
        info.defaultDialer = try {
            val tm = ctx.getSystemService(Context.TELECOM_SERVICE) as TelecomManager
            tm.defaultDialerPackage ?: "?"
        } catch (e: Exception) {
            "?"
        }
        info.defaultSMS = try {
            android.provider.Telephony.Sms.getDefaultSmsPackage(ctx) ?: "?"
        } catch (e: Exception) {
            "?"
        }
        return info
    }

    // ---- open-intent ----

    override fun openIntent(target: String?, value: String?) {
        val t = target ?: throw IllegalArgumentException("missing target")
        val intent: Intent = when (t) {
            io.openrelay.mobile.Mobile.IntentTargetURL -> {
                Intent(Intent.ACTION_VIEW, Uri.parse(value)).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            }
            io.openrelay.mobile.Mobile.IntentTargetApp -> {
                val launch = ctx.packageManager.getLaunchIntentForPackage(value ?: "")
                    ?: throw IllegalArgumentException("app not installed: $value")
                launch.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            }
            io.openrelay.mobile.Mobile.IntentTargetSettings -> {
                // Go validated the name against the same allowlist; the
                // Kotlin map is the source of the actual action string.
                val action = SettingsTargets.action(value ?: "")
                    ?: throw IllegalArgumentException("settings target not allowed: $value")
                Intent(action).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            }
            else -> throw IllegalArgumentException("unknown target: $t")
        }
        ctx.startActivity(intent)
    }

    // ---- show-notification ----

    override fun showNotification(title: String?, body: String?) {
        if (Build.VERSION.SDK_INT >= 33 &&
            ctx.checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS) !=
            PackageManager.PERMISSION_GRANTED
        ) {
            throw IllegalStateException("notification permission is off")
        }
        val n = androidx.core.app.NotificationCompat.Builder(ctx, OpenRelayApp.CHANNEL_OWNER_MESSAGES)
            .setSmallIcon(R.drawable.ic_stat_openrelay)
            .setContentTitle(title ?: "OpenRelay")
            .setContentText(body ?: "")
            .setStyle(androidx.core.app.NotificationCompat.BigTextStyle().bigText(body ?: ""))
            .setPriority(androidx.core.app.NotificationCompat.PRIORITY_HIGH)
            .setAutoCancel(true)
            .build()
        val nm = ctx.getSystemService(Context.NOTIFICATION_SERVICE) as android.app.NotificationManager
        nm.notify(1001, n)
    }

    // ---- install-apk ----

    /**
     * Streams the verified APK (Go checked the В§5 sha256 manifest before
     * calling in) into a PackageInstaller session and commits; the
     * SYSTEM confirmation dialog decides (ADR-006 В§5). The install
     * result lands in MainActivity as extras.
     */
    override fun installAPK(apkPath: String?) {
        val path = apkPath ?: throw IllegalArgumentException("missing apk path")
        val file = java.io.File(path)
        if (!file.isFile) throw IllegalArgumentException("apk cache file missing")
        if (!ctx.packageManager.canRequestPackageInstalls()) {
            throw IllegalStateException("install-permission is off; allow installs for OpenRelay in settings")
        }

        val installer = ctx.packageManager.packageInstaller
        val params = android.content.pm.PackageInstaller.SessionParams(
            android.content.pm.PackageInstaller.SessionParams.MODE_FULL_INSTALL,
        )
        val sessionId = installer.createSession(params)
        val session = installer.openSession(sessionId)
        try {
            session.openWrite("openrelay-apk", 0, file.length()).use { out ->
                file.inputStream().use { it.copyTo(out) }
                session.fsync(out)
            }
            val done = PendingIntent.getActivity(
                ctx, 3,
                Intent(ctx, MainActivity::class.java)
                    .setFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                    .putExtra(MainActivity.EXTRA_INSTALL_SESSION, sessionId),
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
            )
            session.commit(done.intentSender)
            Log.i(tag, "install session $sessionId committed; system dialog shown")
        } catch (e: Exception) {
            try {
                session.abandon()
            } catch (ignored: Exception) {
            }
            throw e
        } finally {
            session.close()
        }
    }
}
