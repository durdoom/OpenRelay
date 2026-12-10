package io.openrelay.android

import android.app.Application
import android.app.NotificationChannel
import android.app.NotificationManager
import android.content.Context

/**
 * Application: creates the notification channels (ADR-006 §2/§5) and
 * owns the process-wide Go host through [HostHolder].
 */
class OpenRelayApp : Application() {

    override fun onCreate() {
        super.onCreate()
        createChannels(this)
        HostHolder.init(this)
    }

    companion object {
        /** Visible ongoing screen-share notification (ADR-006 §2). */
        const val CHANNEL_SHARE = "screen_share"

        /** Owner messages from the helper (actions API, ADR-006 §5). */
        const val CHANNEL_OWNER_MESSAGES = "owner_messages"

        private fun createChannels(ctx: Context) {
            val nm = ctx.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
            // The share bar MUST be visible but never disruptive; it
            // cannot be silent-only because Android requires
            // non-silent channels for media-projection notices (ADR-006 §2).
            nm.createNotificationChannel(
                NotificationChannel(
                    CHANNEL_SHARE,
                    ctx.getString(R.string.share_notif_channel),
                    NotificationManager.IMPORTANCE_LOW,
                )
            )
            // Owner messages are never silent (ADR-006 §5).
            nm.createNotificationChannel(
                NotificationChannel(
                    CHANNEL_OWNER_MESSAGES,
                    ctx.getString(R.string.msg_notif_channel),
                    NotificationManager.IMPORTANCE_HIGH,
                )
            )
        }
    }
}
