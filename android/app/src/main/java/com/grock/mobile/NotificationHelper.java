package com.grock.mobile;

import android.Manifest;
import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.content.Context;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.graphics.Color;
import android.media.AudioAttributes;
import android.net.Uri;
import android.os.Build;
import android.provider.Settings;

/** Central place for Grock's two notification channels and their builders. */
public final class NotificationHelper {

    public static final String CHANNEL_SERVICE = "grock_service";
    public static final String CHANNEL_ALERTS = "grock_alerts";

    public static final int NOTIF_ID_SERVICE = 1001;

    private NotificationHelper() {
    }

    public static void createChannels(Context ctx) {
        NotificationManager nm = ctx.getSystemService(NotificationManager.class);
        if (nm == null) {
            return;
        }

        NotificationChannel service = new NotificationChannel(
                CHANNEL_SERVICE,
                "Grock 后台服务",
                NotificationManager.IMPORTANCE_LOW);
        service.setDescription("Grock 常驻后台，监听权限审批与任务完成状态");
        service.setShowBadge(false);
        service.setLockscreenVisibility(Notification.VISIBILITY_SECRET);
        nm.createNotificationChannel(service);

        NotificationChannel alerts = new NotificationChannel(
                CHANNEL_ALERTS,
                "审批与任务提醒",
                NotificationManager.IMPORTANCE_HIGH);
        alerts.setDescription("权限审批请求与 Agent 任务完成的高优先级提醒");
        alerts.enableVibration(true);
        alerts.setVibrationPattern(new long[]{0, 260, 140, 260});
        alerts.enableLights(true);
        alerts.setLightColor(Color.parseColor("#10B981"));
        alerts.setLockscreenVisibility(Notification.VISIBILITY_PUBLIC);
        alerts.setSound(Settings.System.DEFAULT_NOTIFICATION_URI,
                new AudioAttributes.Builder()
                        .setUsage(AudioAttributes.USAGE_NOTIFICATION)
                        .setContentType(AudioAttributes.CONTENT_TYPE_SONIFICATION)
                        .build());
        nm.createNotificationChannel(alerts);
    }

    public static Notification buildServiceNotification(Context ctx) {
        PendingIntent contentIntent = launchIntent(ctx, null, 7001);
        Notification.Builder b = new Notification.Builder(ctx, CHANNEL_SERVICE)
                .setSmallIcon(R.drawable.ic_stat_grock)
                .setContentTitle("Grock 后台运行中")
                .setContentText("监听权限审批与任务完成提醒")
                .setContentIntent(contentIntent)
                .setOngoing(true)
                .setOnlyAlertOnce(true)
                .setShowWhen(false)
                .setCategory(Notification.CATEGORY_SERVICE)
                .setPriority(Notification.PRIORITY_LOW)
                .setColor(Color.parseColor("#10B981"));
        if (Build.VERSION.SDK_INT >= 31) {
            b.setForegroundServiceBehavior(Notification.FOREGROUND_SERVICE_IMMEDIATE);
        }
        return b.build();
    }

    /** Posts a high-priority alert. Returns false when notification permission is missing. */
    public static boolean notifyAlert(Context ctx, String title, String body, String sessionId, int id) {
        if (!canPostNotifications(ctx)) {
            return false;
        }
        NotificationManager nm = ctx.getSystemService(NotificationManager.class);
        if (nm == null) {
            return false;
        }
        createChannels(ctx);

        Notification.Builder b = new Notification.Builder(ctx, CHANNEL_ALERTS)
                .setSmallIcon(R.drawable.ic_stat_grock)
                .setContentTitle(title == null ? "Grock" : title)
                .setContentText(body == null ? "" : body)
                .setStyle(new Notification.BigTextStyle().bigText(body == null ? "" : body))
                .setContentIntent(launchIntent(ctx, sessionId, id))
                .setAutoCancel(true)
                .setShowWhen(true)
                .setWhen(System.currentTimeMillis())
                .setCategory(Notification.CATEGORY_MESSAGE)
                .setPriority(Notification.PRIORITY_HIGH)
                .setVisibility(Notification.VISIBILITY_PUBLIC)
                .setGroup("grock_alerts")
                .setColor(Color.parseColor("#10B981"));
        try {
            nm.notify(id, b.build());
            return true;
        } catch (SecurityException e) {
            return false;
        }
    }

    public static boolean canPostNotifications(Context ctx) {
        if (Build.VERSION.SDK_INT < 33) {
            return true;
        }
        return ctx.checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS)
                == PackageManager.PERMISSION_GRANTED;
    }

    private static PendingIntent launchIntent(Context ctx, String sessionId, int requestCode) {
        Intent intent = new Intent(ctx, MainActivity.class);
        intent.setAction(Intent.ACTION_MAIN);
        intent.addCategory(Intent.CATEGORY_LAUNCHER);
        intent.addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP | Intent.FLAG_ACTIVITY_CLEAR_TOP);
        if (sessionId != null && !sessionId.isEmpty()) {
            intent.putExtra(MainActivity.EXTRA_SESSION_ID, sessionId);
            intent.setData(Uri.parse("grock://session/" + Uri.encode(sessionId)));
        } else {
            intent.setData(Uri.parse("grock://home"));
        }
        int flags = PendingIntent.FLAG_UPDATE_CURRENT;
        if (Build.VERSION.SDK_INT >= 23) {
            flags |= PendingIntent.FLAG_IMMUTABLE;
        }
        return PendingIntent.getActivity(ctx, requestCode, intent, flags);
    }

    public static int alertId(String seed) {
        int h = seed == null ? 0 : seed.hashCode() & 0x7fffffff;
        return 20000 + (h % 100000);
    }
}
