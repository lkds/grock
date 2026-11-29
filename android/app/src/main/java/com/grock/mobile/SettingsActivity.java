package com.grock.mobile;

import android.Manifest;
import android.app.Activity;
import android.content.pm.PackageManager;
import android.graphics.Color;
import android.os.Build;
import android.os.Bundle;
import android.os.SystemClock;
import android.text.TextUtils;
import android.view.View;
import android.view.Window;
import android.widget.Button;
import android.widget.EditText;
import android.widget.ImageButton;
import android.widget.Switch;
import android.widget.TextView;
import android.widget.Toast;

import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

/** Native dark-themed server configuration screen. */
public class SettingsActivity extends Activity {

    private static final int REQ_NOTIFICATIONS = 4101;

    private EditText etServer;
    private EditText etToken;
    private Switch switchMonitor;
    private TextView tvTestResult;
    private Button btnTest;
    private Button btnSave;

    private ExecutorService executor;

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        Window w = getWindow();
        w.setStatusBarColor(Color.parseColor("#09090B"));
        w.setNavigationBarColor(Color.parseColor("#09090B"));
        if (Build.VERSION.SDK_INT >= 28) {
            w.setNavigationBarDividerColor(Color.parseColor("#09090B"));
        }

        setContentView(R.layout.activity_settings);

        executor = Executors.newSingleThreadExecutor();

        etServer = findViewById(R.id.et_server);
        etToken = findViewById(R.id.et_token);
        switchMonitor = findViewById(R.id.switch_monitor);
        tvTestResult = findViewById(R.id.tv_test_result);
        btnTest = findViewById(R.id.btn_test);
        btnSave = findViewById(R.id.btn_save);
        ImageButton btnBack = findViewById(R.id.btn_back);

        etServer.setText(Prefs.serverUrl(this));
        etToken.setText(Prefs.token(this));
        switchMonitor.setChecked(Prefs.monitorEnabled(this));

        btnBack.setOnClickListener(v -> finish());
        btnTest.setOnClickListener(v -> testConnection());
        btnSave.setOnClickListener(v -> saveAndConnect());

        requestNotificationPermissionIfNeeded();
    }

    private void testConnection() {
        String server = Prefs.normalize(etServer.getText().toString());
        if (!Prefs.isHttpUrl(server)) {
            showResult(false, "地址格式无效：需要以 http:// 或 https:// 开头");
            return;
        }
        etServer.setText(server);
        final String token = etToken.getText().toString().trim();

        btnTest.setEnabled(false);
        btnTest.setText("正在测试连接…");
        btnSave.setEnabled(false);
        tvTestResult.setVisibility(View.GONE);

        final long start = SystemClock.elapsedRealtime();
        executor.execute(() -> {
            Net.HealthInfo info = null;
            String error = null;
            long elapsed = 0;
            try {
                String body = Net.get(server + "/api/health", token, 9000);
                elapsed = SystemClock.elapsedRealtime() - start;
                info = Net.parseHealth(body);
            } catch (Exception e) {
                elapsed = SystemClock.elapsedRealtime() - start;
                error = describeError(e);
            }

            final Net.HealthInfo finalInfo = info;
            final String finalError = error;
            final long finalElapsed = elapsed;
            runOnUiThread(() -> {
                if (isFinishing() || isDestroyed()) {
                    return;
                }
                btnTest.setEnabled(true);
                btnTest.setText("测试连接");
                btnSave.setEnabled(true);
                if (finalError != null) {
                    showResult(false, "连接失败 · " + finalElapsed + " ms\n" + finalError
                            + "\n请确认地址、端口与网关运行状态。");
                    return;
                }
                StringBuilder sb = new StringBuilder();
                sb.append("连接成功 · ").append(finalElapsed).append(" ms");
                if (finalInfo != null && !TextUtils.isEmpty(finalInfo.version)) {
                    sb.append("\n服务器版本：").append(finalInfo.version);
                }
                String agents = (finalInfo == null || finalInfo.agents.isEmpty())
                        ? "未报告可用 Agent"
                        : TextUtils.join(" · ", finalInfo.agents);
                sb.append("\n可用 Agent：").append(agents);
                showResult(true, sb.toString());
            });
        });
    }

    private void saveAndConnect() {
        String raw = etServer.getText().toString().trim();
        if (raw.isEmpty()) {
            showResult(false, "请填写服务器地址");
            return;
        }
        String server = Prefs.normalize(raw);
        if (!Prefs.isHttpUrl(server)) {
            showResult(false, "地址格式无效：需要以 http:// 或 https:// 开头");
            return;
        }
        etServer.setText(server);
        String token = etToken.getText().toString().trim();
        boolean monitor = switchMonitor.isChecked();

        Prefs.save(this, server, token, monitor);
        if (monitor) {
            MonitorService.start(this);
        } else {
            MonitorService.stop(this);
        }
        requestNotificationPermissionIfNeeded();

        Toast.makeText(this, "已保存，正在连接服务器…", Toast.LENGTH_SHORT).show();
        setResult(RESULT_OK);
        finish();
    }

    private void requestNotificationPermissionIfNeeded() {
        if (Build.VERSION.SDK_INT >= 33
                && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS)
                != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, REQ_NOTIFICATIONS);
        }
    }

    @Override
    public void onRequestPermissionsResult(int requestCode, String[] permissions, int[] grantResults) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults);
        if (requestCode == REQ_NOTIFICATIONS) {
            boolean granted = grantResults.length > 0
                    && grantResults[0] == PackageManager.PERMISSION_GRANTED;
            if (granted) {
                Toast.makeText(this, "通知权限已开启", Toast.LENGTH_SHORT).show();
            } else {
                Toast.makeText(this, "未授予通知权限，审批提醒将无法弹出", Toast.LENGTH_LONG).show();
            }
        }
    }

    private void showResult(boolean ok, String text) {
        tvTestResult.setVisibility(View.VISIBLE);
        tvTestResult.setText(text);
        tvTestResult.setTextColor(ok ? Color.parseColor("#10B981") : Color.parseColor("#F43F5E"));
        tvTestResult.setBackgroundResource(ok ? R.drawable.bg_status_ok : R.drawable.bg_status_error);
    }

    private String describeError(Exception e) {
        String msg = e.getMessage();
        if (msg == null || msg.trim().isEmpty()) {
            msg = e.getClass().getSimpleName();
        }
        if (msg.contains("Failed to connect") || msg.contains("ECONNREFUSED")) {
            return "无法建立连接（连接被拒绝或网关未启动）";
        }
        if (msg.contains("timeout") || msg.contains("timed out")) {
            return "连接超时，请检查网络或服务器地址";
        }
        if (msg.contains("Unable to resolve host") || msg.contains("UnknownHost")) {
            return "无法解析服务器域名/地址";
        }
        return msg;
    }

    @Override
    protected void onDestroy() {
        if (executor != null) {
            executor.shutdownNow();
        }
        super.onDestroy();
    }
}
