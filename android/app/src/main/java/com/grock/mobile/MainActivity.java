package com.grock.mobile;

import android.Manifest;
import android.app.Activity;
import android.app.DownloadManager;
import android.content.ActivityNotFoundException;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.Context;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.graphics.Color;
import android.net.ConnectivityManager;
import android.net.Network;
import android.net.NetworkCapabilities;
import android.net.Uri;
import android.net.http.SslError;
import android.os.Build;
import android.os.Bundle;
import android.os.Environment;
import android.os.Handler;
import android.os.Looper;
import android.os.SystemClock;
import android.os.VibrationEffect;
import android.os.Vibrator;
import android.os.VibratorManager;
import android.speech.RecognizerIntent;
import android.text.TextUtils;
import android.view.View;
import android.view.Window;
import android.webkit.CookieManager;
import android.webkit.JavascriptInterface;
import android.webkit.SslErrorHandler;
import android.webkit.URLUtil;
import android.webkit.ValueCallback;
import android.webkit.WebChromeClient;
import android.webkit.WebResourceError;
import android.webkit.WebResourceRequest;
import android.webkit.WebSettings;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.ProgressBar;
import android.widget.TextView;
import android.widget.Toast;

import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Locale;

/**
 * Full-screen WebView shell around the Grock gateway, plus the native bridge,
 * file chooser, voice input, deep links and a native offline error card.
 */
public class MainActivity extends Activity {

    /** True while the activity is visible in the foreground (drives monitor polling). */
    public static volatile boolean isForeground = false;

    public static final String EXTRA_SESSION_ID = "extra_session_id";

    private static final int REQ_FILE_CHOOSER = 1201;
    private static final int REQ_VOICE_INPUT = 1202;
    private static final int REQ_NOTIFICATIONS = 1203;

    private static final long DOUBLE_BACK_MS = 2000L;
    private static final long PAGE_TIMEOUT_MS = 20000L;

    private static final String JS_HANDLE_BACK =
            "(function(){try{"
                    + "if(typeof window.__grockHandleBack==='function'){return !!window.__grockHandleBack();}"
                    + "if(typeof window.__grockCloseDrawer==='function'){return !!window.__grockCloseDrawer();}"
                    + "return false;}catch(e){return false;}})()";

    private WebView webView;
    private View errorView;
    private TextView tvErrorUrl;
    private TextView tvErrorReason;
    private ProgressBar progress;

    private ValueCallback<Uri[]> filePathCallback;

    private String loadedServerUrl = "";
    private String loadedToken = "";
    private String loadedUrl = "";

    private String pendingSessionId;
    private boolean pendingViaHash;

    private boolean pageLoaded;
    private boolean hadMainFrameError;
    private int loadSequence;

    private long lastBackPress;

    private final Handler mainHandler = new Handler(Looper.getMainLooper());
    private Runnable pageTimeoutRunnable;

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);

        Window window = getWindow();
        window.setStatusBarColor(Color.parseColor("#09090B"));
        window.setNavigationBarColor(Color.parseColor("#09090B"));
        if (Build.VERSION.SDK_INT >= 28) {
            window.setNavigationBarDividerColor(Color.parseColor("#09090B"));
        }

        setContentView(R.layout.activity_main);
        NotificationHelper.createChannels(this);

        webView = findViewById(R.id.webview);
        errorView = findViewById(R.id.error_view);
        tvErrorUrl = findViewById(R.id.tv_error_url);
        tvErrorReason = findViewById(R.id.tv_error_reason);
        progress = findViewById(R.id.progress);

        findViewById(R.id.btn_retry).setOnClickListener(v -> retryConnection());
        findViewById(R.id.btn_edit_server).setOnClickListener(v -> openSettings());

        setupWebView();

        String initialSession = extractSessionId(getIntent());
        if (initialSession != null) {
            pendingSessionId = initialSession;
            pendingViaHash = true;
        }
        loadServer(initialSession);

        if (Prefs.monitorEnabled(this)) {
            MonitorService.start(this);
            requestNotificationPermissionIfNeeded();
        }
    }

    private void requestNotificationPermissionIfNeeded() {
        if (Build.VERSION.SDK_INT >= 33
                && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS)
                != PackageManager.PERMISSION_GRANTED) {
            try {
                requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, REQ_NOTIFICATIONS);
            } catch (Throwable ignored) {
            }
        }
    }

    @Override
    public void onRequestPermissionsResult(int requestCode, String[] permissions, int[] grantResults) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults);
        if (requestCode == REQ_NOTIFICATIONS && grantResults.length > 0
                && grantResults[0] == PackageManager.PERMISSION_GRANTED) {
            MonitorService.start(this);
        }
    }

    // ------------------------------------------------------------------
    // WebView setup
    // ------------------------------------------------------------------

    @SuppressWarnings("deprecation")
    private void setupWebView() {
        WebView.setWebContentsDebuggingEnabled(false);

        WebSettings s = webView.getSettings();
        s.setJavaScriptEnabled(true);
        s.setDomStorageEnabled(true);
        s.setDatabaseEnabled(true);
        s.setAllowFileAccess(true);
        s.setAllowContentAccess(true);
        s.setMixedContentMode(WebSettings.MIXED_CONTENT_ALWAYS_ALLOW);
        s.setUserAgentString(s.getUserAgentString() + " GrockAndroid/2.0");
        s.setLoadWithOverviewMode(true);
        s.setUseWideViewPort(true);
        s.setSupportZoom(false);
        s.setBuiltInZoomControls(false);
        s.setDisplayZoomControls(false);
        s.setMediaPlaybackRequiresUserGesture(false);
        s.setJavaScriptCanOpenWindowsAutomatically(true);
        s.setCacheMode(WebSettings.LOAD_DEFAULT);
        s.setTextZoom(100);

        CookieManager cookies = CookieManager.getInstance();
        cookies.setAcceptCookie(true);
        cookies.setAcceptThirdPartyCookies(webView, true);

        webView.setBackgroundColor(Color.parseColor("#09090B"));
        webView.addJavascriptInterface(new GrockBridge(), "GrockNative");
        webView.setWebViewClient(new GrockWebViewClient());
        webView.setWebChromeClient(new GrockChromeClient());
        webView.setDownloadListener((url, userAgent, contentDisposition, mimeType, contentLength) ->
                enqueueDownload(url, userAgent, contentDisposition, mimeType));
    }

    private void loadServer(String sessionForHash) {
        String base = Prefs.serverUrl(this);
        String token = Prefs.token(this);

        String url = base;
        if (!token.isEmpty()) {
            url += (url.contains("?") ? "&" : "?") + "token=" + Uri.encode(token);
        }
        if (sessionForHash != null && !sessionForHash.isEmpty()) {
            url += "#session=" + Uri.encode(sessionForHash);
        }

        loadedServerUrl = base;
        loadedToken = token;
        loadedUrl = url;
        pageLoaded = false;
        hadMainFrameError = false;
        loadSequence++;

        hideError();
        progress.setVisibility(View.VISIBLE);
        webView.loadUrl(url);

        schedulePageTimeout(loadSequence);
    }

    private void schedulePageTimeout(final int sequence) {
        if (pageTimeoutRunnable != null) {
            mainHandler.removeCallbacks(pageTimeoutRunnable);
        }
        pageTimeoutRunnable = () -> {
            if (sequence == loadSequence && !pageLoaded && !hadMainFrameError) {
                hadMainFrameError = true;
                progress.setVisibility(View.GONE);
                showError(loadedUrl, "连接超时（20 秒内服务器无响应）", -8);
            }
        };
        mainHandler.postDelayed(pageTimeoutRunnable, PAGE_TIMEOUT_MS);
    }

    private void retryConnection() {
        String session = pendingSessionId;
        if (session != null) {
            pendingViaHash = true;
        }
        loadServer(session);
    }

    // ------------------------------------------------------------------
    // Error card + status
    // ------------------------------------------------------------------

    private void showError(String url, String reason, int code) {
        progress.setVisibility(View.GONE);
        tvErrorUrl.setText("当前地址：" + displayUrl(url == null ? Prefs.serverUrl(this) : url));

        StringBuilder sb = new StringBuilder();
        if (!isNetworkAvailable()) {
            sb.append("手机当前无可用网络连接。\n");
        }
        sb.append(reason == null ? "未知错误" : reason);
        if (code != 0) {
            sb.append("\n错误代码：").append(code);
        }
        tvErrorReason.setText(sb.toString());
        errorView.setVisibility(View.VISIBLE);
    }

    private void hideError() {
        if (errorView != null) {
            errorView.setVisibility(View.GONE);
        }
    }

    private boolean isNetworkAvailable() {
        try {
            ConnectivityManager cm = (ConnectivityManager) getSystemService(Context.CONNECTIVITY_SERVICE);
            if (cm == null) {
                return true;
            }
            Network net = cm.getActiveNetwork();
            if (net == null) {
                return false;
            }
            NetworkCapabilities caps = cm.getNetworkCapabilities(net);
            return caps != null && (caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI)
                    || caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR)
                    || caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET)
                    || caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN));
        } catch (Throwable t) {
            return true;
        }
    }

    private static String displayUrl(String url) {
        try {
            Uri u = Uri.parse(url);
            if (u.getScheme() == null || u.getAuthority() == null) {
                return url;
            }
            StringBuilder sb = new StringBuilder();
            sb.append(u.getScheme()).append("://").append(u.getAuthority());
            if (u.getPath() != null && !u.getPath().isEmpty()) {
                sb.append(u.getPath());
            }
            return sb.toString();
        } catch (Throwable t) {
            return url;
        }
    }

    // ------------------------------------------------------------------
    // Deep links / session routing
    // ------------------------------------------------------------------

    private String extractSessionId(Intent intent) {
        if (intent == null) {
            return null;
        }
        String sid = intent.getStringExtra(EXTRA_SESSION_ID);
        if (sid == null) {
            sid = intent.getStringExtra("session_id");
        }
        Uri data = intent.getData();
        if (sid == null && data != null
                && "grock".equalsIgnoreCase(data.getScheme())
                && "session".equalsIgnoreCase(data.getHost())) {
            String path = data.getPath();
            if (path != null && path.length() > 1) {
                sid = path.substring(1);
            } else {
                sid = data.getLastPathSegment();
            }
        }
        if (sid == null) {
            return null;
        }
        sid = sid.trim();
        return sid.isEmpty() ? null : sid;
    }

    private void handleDeepLink(Intent intent) {
        String sid = extractSessionId(intent);
        if (sid == null) {
            return;
        }
        pendingSessionId = sid;
        if (pageLoaded && !hadMainFrameError) {
            pendingViaHash = false;
            pendingSessionId = null;
            dispatchOpenSession(sid);
        } else {
            pendingViaHash = true;
            loadServer(sid);
        }
    }

    private void dispatchOpenSession(String sid) {
        if (webView == null || sid == null) {
            return;
        }
        String quoted = JSONObject.quote(sid);
        String js = "(function(){try{"
                + "if(typeof window.__grockOpenSession==='function'){window.__grockOpenSession(" + quoted + ");}"
                + "else{location.hash='session='+encodeURIComponent(" + quoted + ");}"
                + "}catch(e){}})()";
        webView.evaluateJavascript(js, null);
    }

    @Override
    protected void onNewIntent(Intent intent) {
        super.onNewIntent(intent);
        setIntent(intent);
        handleDeepLink(intent);
    }

    @Override
    protected void onResume() {
        super.onResume();
        isForeground = true;
        if (webView == null) {
            return;
        }
        String currentUrl = Prefs.serverUrl(this);
        String currentToken = Prefs.token(this);
        if (!currentUrl.equals(loadedServerUrl) || !currentToken.equals(loadedToken)) {
            loadServer(pendingSessionId);
        }
        if (Prefs.monitorEnabled(this)) {
            MonitorService.start(this);
        } else {
            MonitorService.stop(this);
        }
    }

    @Override
    protected void onPause() {
        isForeground = false;
        super.onPause();
    }

    // ------------------------------------------------------------------
    // Native actions
    // ------------------------------------------------------------------

    private void openSettings() {
        try {
            startActivity(new Intent(this, SettingsActivity.class));
        } catch (Throwable t) {
            Toast.makeText(this, "无法打开设置页", Toast.LENGTH_SHORT).show();
        }
    }

    private void launchVoiceInput() {
        Intent intent = new Intent(RecognizerIntent.ACTION_RECOGNIZE_SPEECH);
        intent.putExtra(RecognizerIntent.EXTRA_LANGUAGE_MODEL, RecognizerIntent.LANGUAGE_MODEL_FREE_FORM);
        intent.putExtra(RecognizerIntent.EXTRA_PROMPT, "请说出你的指令…");
        intent.putExtra(RecognizerIntent.EXTRA_MAX_RESULTS, 1);
        intent.putExtra(RecognizerIntent.EXTRA_PARTIAL_RESULTS, false);
        try {
            intent.putExtra(RecognizerIntent.EXTRA_LANGUAGE, Locale.getDefault().toLanguageTag());
        } catch (Throwable ignored) {
        }
        try {
            startActivityForResult(intent, REQ_VOICE_INPUT);
        } catch (ActivityNotFoundException e) {
            Toast.makeText(this, "未找到语音识别引擎，请先在系统设置中启用语音服务",
                    Toast.LENGTH_LONG).show();
        } catch (Throwable t) {
            Toast.makeText(this, "无法启动语音输入：" + t.getMessage(), Toast.LENGTH_LONG).show();
        }
    }

    private void doVibrate(long ms) {
        long duration = Math.max(1L, Math.min(ms, 5000L));
        try {
            Vibrator vibrator;
            if (Build.VERSION.SDK_INT >= 31) {
                VibratorManager vm = (VibratorManager) getSystemService(VIBRATOR_MANAGER_SERVICE);
                vibrator = vm == null ? null : vm.getDefaultVibrator();
            } else {
                vibrator = (Vibrator) getSystemService(VIBRATOR_SERVICE);
            }
            if (vibrator != null && vibrator.hasVibrator()) {
                vibrator.vibrate(VibrationEffect.createOneShot(duration,
                        VibrationEffect.DEFAULT_AMPLITUDE));
            }
        } catch (Throwable ignored) {
        }
    }

    private void doCopyText(String text) {
        if (text == null) {
            return;
        }
        try {
            ClipboardManager cm = (ClipboardManager) getSystemService(CLIPBOARD_SERVICE);
            if (cm != null) {
                cm.setPrimaryClip(ClipData.newPlainText("Grock", text));
                Toast.makeText(this, "已复制到剪贴板", Toast.LENGTH_SHORT).show();
            }
        } catch (Throwable t) {
            Toast.makeText(this, "复制失败", Toast.LENGTH_SHORT).show();
        }
    }

    private void doNotifyLocal(String title, String body, String sessionId) {
        String t = TextUtils.isEmpty(title) ? "Grock 提醒" : title;
        String b = body == null ? "" : body;
        if (!NotificationHelper.canPostNotifications(this)) {
            Toast.makeText(this, "通知权限未开启，请在设置中允许 Grock 发送通知",
                    Toast.LENGTH_LONG).show();
            return;
        }
        int id = NotificationHelper.alertId("local:" + t + ":" + b + ":"
                + (sessionId == null ? "" : sessionId) + ":" + SystemClock.elapsedRealtime());
        NotificationHelper.notifyAlert(this, t, b, sessionId, id);
    }

    // ------------------------------------------------------------------
    // File chooser / voice results
    // ------------------------------------------------------------------

    private void handleFileChooserResult(int resultCode, Intent data) {
        if (filePathCallback == null) {
            return;
        }
        Uri[] results = null;
        if (resultCode == RESULT_OK && data != null) {
            ClipData clip = data.getClipData();
            if (clip != null && clip.getItemCount() > 0) {
                results = new Uri[clip.getItemCount()];
                for (int i = 0; i < clip.getItemCount(); i++) {
                    results[i] = clip.getItemAt(i).getUri();
                }
            } else if (data.getData() != null) {
                results = new Uri[]{data.getData()};
            }
        }
        filePathCallback.onReceiveValue(results);
        filePathCallback = null;
    }

    private void handleVoiceResult(int resultCode, Intent data) {
        if (resultCode != RESULT_OK || data == null) {
            return;
        }
        ArrayList<String> matches = data.getStringArrayListExtra(RecognizerIntent.EXTRA_RESULTS);
        if (matches == null || matches.isEmpty() || TextUtils.isEmpty(matches.get(0))) {
            Toast.makeText(this, "没有识别到语音内容", Toast.LENGTH_SHORT).show();
            return;
        }
        String text = matches.get(0);
        if (webView != null) {
            webView.evaluateJavascript("window.__grockOnVoiceResult(" + JSONObject.quote(text) + ");", null);
        }
    }

    @Override
    protected void onActivityResult(int requestCode, int resultCode, Intent data) {
        super.onActivityResult(requestCode, resultCode, data);
        if (requestCode == REQ_FILE_CHOOSER) {
            handleFileChooserResult(resultCode, data);
        } else if (requestCode == REQ_VOICE_INPUT) {
            handleVoiceResult(resultCode, data);
        }
    }

    // ------------------------------------------------------------------
    // Downloads
    // ------------------------------------------------------------------

    private void enqueueDownload(String url, String userAgent, String contentDisposition, String mimeType) {
        try {
            String fileName = URLUtil.guessFileName(url, contentDisposition, mimeType);
            DownloadManager.Request request = new DownloadManager.Request(Uri.parse(url));
            request.setMimeType(mimeType);
            request.addRequestHeader("User-Agent",
                    TextUtils.isEmpty(userAgent) ? Net.USER_AGENT : userAgent);
            String cookie = CookieManager.getInstance().getCookie(url);
            if (!TextUtils.isEmpty(cookie)) {
                request.addRequestHeader("Cookie", cookie);
            }
            request.setNotificationVisibility(DownloadManager.Request.VISIBILITY_VISIBLE_NOTIFY_COMPLETED);
            request.setTitle(fileName);
            request.setDestinationInExternalPublicDir(Environment.DIRECTORY_DOWNLOADS, fileName);
            DownloadManager dm = (DownloadManager) getSystemService(Context.DOWNLOAD_SERVICE);
            if (dm != null) {
                dm.enqueue(request);
                Toast.makeText(this, "已开始下载：" + fileName, Toast.LENGTH_SHORT).show();
            }
        } catch (Throwable t) {
            Toast.makeText(this, "下载失败：" + t.getMessage(), Toast.LENGTH_LONG).show();
        }
    }

    // ------------------------------------------------------------------
    // Back handling
    // ------------------------------------------------------------------

    @Override
    public void onBackPressed() {
        if (errorView.getVisibility() == View.VISIBLE) {
            retryConnection();
            return;
        }
        if (webView != null && webView.canGoBack()) {
            webView.goBack();
            return;
        }
        if (webView == null) {
            super.onBackPressed();
            return;
        }
        webView.evaluateJavascript(JS_HANDLE_BACK, value -> {
            boolean handled = "true".equals(value);
            if (!handled) {
                confirmExit();
            }
        });
    }

    private void confirmExit() {
        long now = SystemClock.elapsedRealtime();
        if (now - lastBackPress <= DOUBLE_BACK_MS) {
            finish();
        } else {
            lastBackPress = now;
            Toast.makeText(this, "再按一次返回键退出 Grock", Toast.LENGTH_SHORT).show();
        }
    }

    @Override
    protected void onDestroy() {
        isForeground = false;
        if (pageTimeoutRunnable != null) {
            mainHandler.removeCallbacks(pageTimeoutRunnable);
            pageTimeoutRunnable = null;
        }
        if (filePathCallback != null) {
            filePathCallback.onReceiveValue(null);
            filePathCallback = null;
        }
        if (webView != null) {
            webView.removeJavascriptInterface("GrockNative");
            webView.destroy();
            webView = null;
        }
        super.onDestroy();
    }

    // ------------------------------------------------------------------
    // Inner web clients
    // ------------------------------------------------------------------

    private class GrockWebViewClient extends WebViewClient {

        @Override
        public boolean shouldOverrideUrlLoading(WebView view, WebResourceRequest request) {
            Uri uri = request.getUrl();
            String scheme = uri.getScheme() == null ? "" : uri.getScheme().toLowerCase(Locale.ROOT);

            if ("grock".equals(scheme)) {
                if ("session".equalsIgnoreCase(uri.getHost())) {
                    String path = uri.getPath();
                    String sid = path != null && path.length() > 1
                            ? path.substring(1) : uri.getLastPathSegment();
                    if (!TextUtils.isEmpty(sid)) {
                        pendingSessionId = sid;
                        if (pageLoaded) {
                            pendingSessionId = null;
                            dispatchOpenSession(sid);
                        } else {
                            pendingViaHash = true;
                            loadServer(sid);
                        }
                    }
                }
                return true;
            }

            if ("http".equals(scheme) || "https".equals(scheme)) {
                // Keep same-gateway navigation inside the WebView (and inside the
                // JS bridge trust boundary); send other sites to the real browser.
                String serverAuthority = null;
                try {
                    serverAuthority = Uri.parse(loadedServerUrl).getAuthority();
                } catch (Throwable ignored) {
                }
                String targetAuthority = uri.getAuthority();
                if (serverAuthority != null && targetAuthority != null
                        && !serverAuthority.equalsIgnoreCase(targetAuthority)) {
                    openExternal(uri);
                    return true;
                }
                return false;
            }

            openExternal(uri);
            return true;
        }

        @Override
        public void onPageStarted(WebView view, String url, android.graphics.Bitmap favicon) {
            super.onPageStarted(view, url, favicon);
            pageLoaded = false;
            hadMainFrameError = false;
            progress.setVisibility(View.VISIBLE);
        }

        @Override
        public void onPageFinished(WebView view, String url) {
            super.onPageFinished(view, url);
            progress.setVisibility(View.GONE);

            if (hadMainFrameError) {
                pageLoaded = false;
                return;
            }

            pageLoaded = true;
            hideError();

            if (pendingSessionId != null) {
                String sid = pendingSessionId;
                boolean viaHash = pendingViaHash;
                pendingSessionId = null;
                pendingViaHash = false;
                if (!viaHash) {
                    dispatchOpenSession(sid);
                }
            }
        }

        @Override
        public void onReceivedError(WebView view, WebResourceRequest request, WebResourceError error) {
            super.onReceivedError(view, request, error);
            if (request == null || !request.isForMainFrame()) {
                return;
            }
            hadMainFrameError = true;
            pageLoaded = false;
            progress.setVisibility(View.GONE);
            String description = error == null ? "无法加载页面" : String.valueOf(error.getDescription());
            int code = error == null ? 0 : error.getErrorCode();
            showError(request.getUrl().toString(), description, code);
        }

        @Override
        public void onReceivedSslError(WebView view, SslErrorHandler handler, SslError error) {
            handler.cancel();
            hadMainFrameError = true;
            pageLoaded = false;
            progress.setVisibility(View.GONE);
            String detail = error == null ? "HTTPS 证书无效" : String.valueOf(error.getPrimaryError());
            showError(loadedUrl, "HTTPS 证书校验失败（" + detail + "）", -11);
        }

        @Override
        public void onReceivedHttpError(WebView view, WebResourceRequest request,
                                        android.webkit.WebResourceResponse errorResponse) {
            super.onReceivedHttpError(view, request, errorResponse);
            if (request == null || !request.isForMainFrame() || errorResponse == null) {
                return;
            }
            int status = errorResponse.getStatusCode();
            if (status < 400) {
                return;
            }
            hadMainFrameError = true;
            pageLoaded = false;
            showError(request.getUrl().toString(), "服务器返回 HTTP " + status, status);
        }
    }

    private void openExternal(Uri uri) {
        try {
            Intent external = new Intent(Intent.ACTION_VIEW, uri);
            external.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            startActivity(external);
        } catch (Throwable t) {
            Toast.makeText(this, "无法打开外部链接", Toast.LENGTH_SHORT).show();
        }
    }

    private class GrockChromeClient extends WebChromeClient {

        @Override
        public boolean onShowFileChooser(WebView view, ValueCallback<Uri[]> callback,
                                         FileChooserParams params) {
            if (filePathCallback != null) {
                filePathCallback.onReceiveValue(null);
            }
            filePathCallback = callback;

            Intent content = new Intent(Intent.ACTION_GET_CONTENT);
            content.addCategory(Intent.CATEGORY_OPENABLE);
            content.setType("*/*");
            content.putExtra(Intent.EXTRA_ALLOW_MULTIPLE,
                    params != null && params.getMode() == FileChooserParams.MODE_OPEN_MULTIPLE);

            if (params != null) {
                String[] accept = params.getAcceptTypes();
                ArrayList<String> mimeTypes = new ArrayList<>();
                if (accept != null) {
                    for (String a : accept) {
                        if (a == null) {
                            continue;
                        }
                        String v = a.trim();
                        if (v.contains("/")) {
                            mimeTypes.add(v);
                        }
                    }
                }
                if (mimeTypes.size() == 1) {
                    content.setType(mimeTypes.get(0));
                } else if (mimeTypes.size() > 1) {
                    content.putExtra(Intent.EXTRA_MIME_TYPES, mimeTypes.toArray(new String[0]));
                }
            }

            try {
                startActivityForResult(Intent.createChooser(content, "选择文件或图片"),
                        REQ_FILE_CHOOSER);
            } catch (ActivityNotFoundException e) {
                filePathCallback = null;
                callback.onReceiveValue(null);
                Toast.makeText(MainActivity.this, "未找到可用的文件选择器", Toast.LENGTH_SHORT).show();
                return false;
            } catch (Throwable t) {
                filePathCallback = null;
                callback.onReceiveValue(null);
                Toast.makeText(MainActivity.this, "无法打开文件选择器", Toast.LENGTH_SHORT).show();
                return false;
            }
            return true;
        }

        @Override
        public void onProgressChanged(WebView view, int newProgress) {
            super.onProgressChanged(view, newProgress);
            if (newProgress < 100 && !hadMainFrameError) {
                progress.setVisibility(View.VISIBLE);
            }
        }
    }

    // ------------------------------------------------------------------
    // window.GrockNative bridge
    // ------------------------------------------------------------------

    private class GrockBridge {

        @JavascriptInterface
        public boolean isNativeApp() {
            return true;
        }

        @JavascriptInterface
        public String getServerUrl() {
            return Prefs.serverUrl(MainActivity.this);
        }

        @JavascriptInterface
        public String getToken() {
            return Prefs.token(MainActivity.this);
        }

        @JavascriptInterface
        public void openSettings() {
            runOnUiThread(MainActivity.this::openSettings);
        }

        @JavascriptInterface
        public void startVoiceInput() {
            runOnUiThread(MainActivity.this::launchVoiceInput);
        }

        @JavascriptInterface
        public void vibrate(long ms) {
            runOnUiThread(() -> doVibrate(ms));
        }

        @JavascriptInterface
        public void copyText(String text) {
            runOnUiThread(() -> doCopyText(text));
        }

        @JavascriptInterface
        public void notifyLocal(String title, String body, String sessionId) {
            runOnUiThread(() -> doNotifyLocal(title, body, sessionId));
        }
    }
}
