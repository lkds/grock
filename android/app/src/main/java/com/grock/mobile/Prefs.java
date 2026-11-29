package com.grock.mobile;

import android.content.Context;
import android.content.SharedPreferences;

import java.util.Locale;

/** Single source of truth for Grock's persisted settings. */
public final class Prefs {

    public static final String NAME = "grock_prefs";
    public static final String KEY_SERVER_URL = "server_url";
    public static final String KEY_AUTH_TOKEN = "auth_token";
    public static final String KEY_MONITOR_ENABLED = "monitor_enabled";

    public static final String DEFAULT_SERVER_URL = "http://127.0.0.1:8787";

    private Prefs() {
    }

    public static SharedPreferences get(Context ctx) {
        return ctx.getApplicationContext().getSharedPreferences(NAME, Context.MODE_PRIVATE);
    }

    public static String serverUrl(Context ctx) {
        String raw = get(ctx).getString(KEY_SERVER_URL, DEFAULT_SERVER_URL);
        return normalize(raw);
    }

    public static String token(Context ctx) {
        String raw = get(ctx).getString(KEY_AUTH_TOKEN, "");
        return raw == null ? "" : raw.trim();
    }

    public static boolean monitorEnabled(Context ctx) {
        return get(ctx).getBoolean(KEY_MONITOR_ENABLED, true);
    }

    public static void save(Context ctx, String serverUrl, String token, boolean monitorEnabled) {
        get(ctx).edit()
                .putString(KEY_SERVER_URL, normalize(serverUrl))
                .putString(KEY_AUTH_TOKEN, token == null ? "" : token.trim())
                .putBoolean(KEY_MONITOR_ENABLED, monitorEnabled)
                .apply();
    }

    /** Adds a missing scheme, trims whitespace and removes trailing slashes. */
    public static String normalize(String raw) {
        String s = raw == null ? "" : raw.trim();
        if (s.isEmpty()) {
            return DEFAULT_SERVER_URL;
        }
        if (!s.matches("(?i)^[a-z][a-z0-9+.\\-]*://.*")) {
            s = "http://" + s;
        }
        while (s.endsWith("/")) {
            s = s.substring(0, s.length() - 1);
        }
        return s;
    }

    public static boolean isHttpUrl(String url) {
        if (url == null) {
            return false;
        }
        String lower = url.trim().toLowerCase(Locale.ROOT);
        return lower.startsWith("http://") || lower.startsWith("https://");
    }
}
