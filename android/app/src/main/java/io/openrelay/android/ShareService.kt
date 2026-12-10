package io.openrelay.android

import android.app.Notification
import android.app.PendingIntent
import android.app.Service
import android.content.Intent
import android.content.res.Configuration
import android.graphics.PixelFormat
import android.hardware.display.DisplayManager
import android.hardware.display.VirtualDisplay
import android.media.projection.MediaProjection
import android.media.projection.MediaProjectionManager
import android.os.Handler
import android.os.HandlerThread
import android.os.IBinder
import android.util.DisplayMetrics
import android.util.Log
import android.media.ImageReader

/**
 * Capture seam (ADR-006 §1/§2): a media-projection foreground service
 * that mirrors the screen into an ImageReader and hands RGBA_8888
 * frames to the Go core via Host.frame. The Go side runs its existing
 * capture/session pipeline unchanged (latest-wins at the configured
 * fps).
 *
 * Lifecycle: started with the projection consent result; the visible
 * notification (with Stop) is the §2 white bar; stopWithTask + explicit
 * Stop/bye paths all funnel into teardown.
 */
class ShareService : Service() {

    companion object {
        private const val TAG = "OpenRelayShare"
        const val ACTION_START = "io.openrelay.android.START_SHARE"
        const val ACTION_STOP = "io.openrelay.android.STOP_SHARE"
        const val EXTRA_RESULT_CODE = "result_code"
        const val EXTRA_RESULT_DATA = "result_data"
        const val NOTIF_ID = 42
        private const val VD_NAME = "openrelay-mirror"
    }

    private var projection: MediaProjection? = null
    private var virtualDisplay: VirtualDisplay? = null
    private var imageReader: ImageReader? = null
    private var frameThread: HandlerThread? = null
    private val main = Handler(android.os.Looper.getMainLooper())

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_STOP -> {
                stopSharing()
                return START_NOT_STICKY
            }
            ACTION_START -> startCapture(intent)
            else -> return START_NOT_STICKY
        }
        return START_NOT_STICKY
    }

    private fun startCapture(intent: Intent) {
        val resultCode = intent.getIntExtra(EXTRA_RESULT_CODE, Int.MIN_VALUE)
        @Suppress("DEPRECATION")
        val resultData = intent.getParcelableExtra<Intent>(EXTRA_RESULT_DATA) ?: run {
            Log.e(TAG, "missing projection consent data")
            stopSelf()
            return
        }
        if (HostHolder.host == null) {
            Log.e(TAG, "host not initialized")
            stopSelf()
            return
        }

        val metrics = resources.displayMetrics
        val width = metrics.widthPixels
        val height = metrics.heightPixels
        val dpi = metrics.densityDpi

        val pm = getSystemService(MEDIA_PROJECTION_SERVICE) as MediaProjectionManager
        val proj = try {
            pm.getMediaProjection(resultCode, resultData)
        } catch (e: Exception) {
            Log.e(TAG, "getMediaProjection failed", e)
            stopSelf()
            return
        } ?: run {
            stopSelf()
            return
        }
        projection = proj

        startForeground(
            NOTIF_ID, buildNotification(),
            android.content.pm.ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION,
        )

        proj.registerCallback(object : MediaProjection.Callback() {
            override fun onStop() {
                // User pressed "stop casting" in the system dialog.
                main.post { stopSharing() }
            }
        }, main)

        frameThread = HandlerThread("openrelay-frames").apply { start() }
        val handler = Handler(frameThread!!.looper)

        imageReader = ImageReader.newInstance(width, height, PixelFormat.RGBA_8888, 2)
        imageReader!!.setOnImageAvailableListener({ reader ->
            val image = try {
                reader.acquireLatestImage()
            } catch (e: Exception) {
                null
            } ?: return@setOnImageAvailableListener
            try {
                val plane = image.planes[0]
                val buf = plane.buffer
                val bytes = ByteArray(buf.remaining())
                buf.get(bytes)
                try {
                    HostHolder.host?.frame(
                        image.width, image.height,
                        plane.rowStride, plane.pixelStride, bytes,
                    )
                } catch (e: Exception) {
                    Log.w(TAG, "frame rejected: ${e.message}")
                }
            } finally {
                image.close()
            }
        }, handler)

        virtualDisplay = proj.createVirtualDisplay(
            VD_NAME, width, height, dpi,
            DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR,
            imageReader!!.surface, null, handler,
        )
        Log.i(TAG, "screen sharing started ($width x $height)")
    }

    private fun buildNotification(): Notification {
        val content = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val stop = PendingIntent.getService(
            this, 2,
            Intent(this, ShareService::class.java).setAction(ACTION_STOP),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        return androidx.core.app.NotificationCompat.Builder(this, OpenRelayApp.CHANNEL_SHARE)
            .setSmallIcon(R.drawable.ic_stat_openrelay)
            .setContentTitle(getText(R.string.share_notif_title))
            .setContentText(getText(R.string.share_notif_text).toString())
            .setPriority(androidx.core.app.NotificationCompat.PRIORITY_LOW)
            .setOngoing(true)
            .setContentIntent(content)
            .addAction(0, getText(R.string.share_notif_stop), stop)
            .build()
    }

    private fun stopSharing() {
        HostHolder.stopSharing(this)
        stopSelf()
    }

    override fun onDestroy() {
        try {
            virtualDisplay?.release()
        } catch (e: Exception) {
            Log.w(TAG, "virtual display release", e)
        }
        virtualDisplay = null
        try {
            imageReader?.close()
        } catch (e: Exception) {
            Log.w(TAG, "image reader close", e)
        }
        imageReader = null
        try {
            projection?.stop()
        } catch (e: Exception) {
            Log.w(TAG, "projection stop", e)
        }
        projection = null
        frameThread?.quitSafely()
        frameThread = null
        super.onDestroy()
    }

    override fun onConfigurationChanged(newConfig: Configuration) {
        super.onConfigurationChanged(newConfig)
        // Rotation mid-share: the Go core scales controller coordinates
        // from the frame size, so restart the mirror at the new size.
        if (projection == null) return
        main.post {
            try {
                virtualDisplay?.release()
                imageReader?.close()
                val metrics = resources.displayMetrics
                val width = metrics.widthPixels
                val height = metrics.heightPixels
                val dpi = metrics.densityDpi
                imageReader = ImageReader.newInstance(width, height, PixelFormat.RGBA_8888, 2)
                imageReader!!.setOnImageAvailableListener({ reader ->
                    val image = reader.acquireLatestImage() ?: return@setOnImageAvailableListener
                    try {
                        val plane = image.planes[0]
                        val buf = plane.buffer
                        val bytes = ByteArray(buf.remaining())
                        buf.get(bytes)
                        HostHolder.host?.frame(image.width, image.height, plane.rowStride, plane.pixelStride, bytes)
                    } finally {
                        image.close()
                    }
                }, Handler(frameThread?.looper ?: android.os.Looper.getMainLooper()))
                virtualDisplay = projection!!.createVirtualDisplay(
                    VD_NAME, width, height, dpi,
                    DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR,
                    imageReader!!.surface, null,
                    Handler(frameThread?.looper ?: android.os.Looper.getMainLooper()),
                )
            } catch (e: Exception) {
                Log.w(TAG, "rotation re-mirror failed", e)
            }
        }
    }
}
