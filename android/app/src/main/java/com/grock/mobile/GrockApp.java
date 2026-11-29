package com.grock.mobile;

import android.app.Application;
import android.webkit.WebView;

public class GrockApp extends Application {

    @Override
    public void onCreate() {
        super.onCreate();
        NotificationHelper.createChannels(this);
        try {
            // Keep WebView debuggable in debug builds only would require BuildConfig;
            // release builds stay locked down by default.
            WebView.setWebContentsDebuggingEnabled(false);
        } catch (Throwable ignored) {
        }
    }
}
