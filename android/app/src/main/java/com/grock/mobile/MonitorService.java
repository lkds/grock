package com.grock.mobile;

import android.app.Notification;
import android.app.Service;
import android.content.Context;
import android.content.Intent;
import android.content.pm.ServiceInfo;
import android.os.Build;
import android.os.IBinder;
import android.util.Log;

import java.util.Collections;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Locale;
import java.util.Set;

/**
 * Lightweight foreground service that polls the gateway for pending permission
 * requests and running -> idle session transitions, then raises high-priority
 * Android notifications that deep-link into the affected session.
 */
public class MonitorService extends Service {

    private static final String TAG = "GrockMonitor";
    private static final long FOREGROUND_POLL_INTERVAL_MS = 8000L;
    private static final long BACKGROUND_POLL_INTERVAL_MS = 15000L;
    private static final long BACKOFF_INTERVAL_MS = 20000L;

    private volatile boolean running = false;
    private Thread worker;

    private final Set<String> notifiedPermissions =
            Collections.synchronizedSet(new HashSet<String>());
    private final Map<String, String> lastSessionStatus = new HashMap<>();

    public static void start(Context ctx) {
        Intent intent = new Intent(ctx.getApplicationContext(), MonitorService.class);
        try {
            if (Build.VERSION.SDK_INT >= 26) {
                ctx.startForegroundService(intent);
            } else {
                ctx.startService(intent);
            }
        } catch (Throwable t) {
            Log.w(TAG, "Unable to start monitor service: " + t.getMessage());
        }
    }

    public static void stop(Context ctx) {
        try {
            ctx.stopService(new Intent(ctx.getApplicationContext(), MonitorService.class));
        } catch (Throwable ignored) {
        }
    }

    @Override
    public void onCreate() {
        super.onCreate();
        NotificationHelper.createChannels(this);
    }

    @Override
    public int onStartCommand(Intent intent, int flags, int startId) {
        if (!Prefs.monitorEnabled(this)) {
            stopSelf();
            return START_NOT_STICKY;
        }

        Notification notification = NotificationHelper.buildServiceNotification(this);
        try {
            if (Build.VERSION.SDK_INT >= 34) {
                startForeground(NotificationHelper.NOTIF_ID_SERVICE, notification,
                        ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC);
            } else {
                startForeground(NotificationHelper.NOTIF_ID_SERVICE, notification);
            }
        } catch (Throwable t) {
            Log.w(TAG, "startForeground failed: " + t.getMessage());
            stopSelf();
            return START_NOT_STICKY;
        }

        if (worker == null || !worker.isAlive()) {
            running = true;
            worker = new Thread(this::pollLoop, "grock-monitor");
            worker.setDaemon(true);
            worker.start();
        }
        return START_STICKY;
    }

    private void pollLoop() {
        while (running) {
            long delay = currentPollIntervalMs();
            try {
                if (!Prefs.monitorEnabled(this)) {
                    break;
                }
                pollOnce();
            } catch (Throwable t) {
                delay = BACKOFF_INTERVAL_MS;
                Log.w(TAG, "poll failed, backing off: " + t.getMessage());
            }
            try {
                Thread.sleep(delay);
            } catch (InterruptedException e) {
                break;
            }
        }
        running = false;
        stopSelf();
    }

    private static long currentPollIntervalMs() {
        return MainActivity.isForeground
                ? FOREGROUND_POLL_INTERVAL_MS
                : BACKGROUND_POLL_INTERVAL_MS;
    }

    private void pollOnce() throws Exception {
        String base = Prefs.serverUrl(this);
        String token = Prefs.token(this);

        Throwable failure = null;
        boolean anySuccess = false;

        // 1) Pending permission approvals.
        try {
            String body = Net.get(base + "/api/permissions", token, 9000);
            List<Net.PermissionItem> permissions = Net.parsePermissions(body);
            anySuccess = true;
            for (Net.PermissionItem p : permissions) {
                if (p.id == null || p.id.isEmpty()) {
                    continue;
                }
                if (notifiedPermissions.size() > 800) {
                    notifiedPermissions.clear();
                }
                if (notifiedPermissions.add(p.id)) {
                    String title = "请求权限审批: " + p.title;
                    String bodyText = "会话 " + Net.shortId(p.sessionId)
                            + " · 点击立即查看并处理";
                    NotificationHelper.notifyAlert(this, title, bodyText, p.sessionId,
                            NotificationHelper.alertId("perm:" + p.id));
                    Log.i(TAG, "permission alert for " + p.id);
                }
            }
        } catch (Throwable t) {
            failure = t;
        }

        // 2) Session running -> idle transitions.
        try {
            String body = Net.get(base + "/api/sessions", token, 9000);
            List<Net.SessionItem> sessions = Net.parseSessions(body);
            anySuccess = true;
            synchronized (lastSessionStatus) {
                if (lastSessionStatus.size() > 1200) {
                    lastSessionStatus.clear();
                }
                for (Net.SessionItem s : sessions) {
                    String status = s.status == null ? "" : s.status.toLowerCase(Locale.ROOT);
                    String previous = lastSessionStatus.put(s.id, status);
                    if (!MainActivity.isForeground
                            && "idle".equals(status)
                            && ("running".equals(previous) || "waiting_permission".equals(previous))) {
                        String title = "任务已完成: " + s.title;
                        String bodyText = "会话 " + Net.shortId(s.id)
                                + " 已空闲，点击查看结果";
                        NotificationHelper.notifyAlert(this, title, bodyText, s.id,
                                NotificationHelper.alertId("done:" + s.id));
                        Log.i(TAG, "completion alert for " + s.id);
                    }
                }
            }
        } catch (Throwable t) {
            if (failure == null) {
                failure = t;
            }
        }

        if (!anySuccess) {
            if (failure instanceof Exception) {
                throw (Exception) failure;
            }
            throw new Exception(failure == null ? "网络请求失败" : failure.getMessage());
        }
    }

    @Override
    public IBinder onBind(Intent intent) {
        return null;
    }

    @Override
    public void onDestroy() {
        running = false;
        if (worker != null) {
            worker.interrupt();
            worker = null;
        }
        super.onDestroy();
    }
}
