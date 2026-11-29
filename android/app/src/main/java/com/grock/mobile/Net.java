package com.grock.mobile;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.BufferedInputStream;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.net.HttpURLConnection;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;
import java.util.Locale;

/** Tiny dependency-free HTTP + tolerant JSON helpers for the Grock gateway API. */
public final class Net {

    public static final String USER_AGENT = "GrockAndroid/2.0";

    private Net() {
    }

    public static String get(String url, String token, int timeoutMs) throws IOException {
        HttpURLConnection conn = null;
        try {
            conn = (HttpURLConnection) new URL(url).openConnection();
            conn.setRequestMethod("GET");
            conn.setConnectTimeout(timeoutMs);
            conn.setReadTimeout(timeoutMs);
            conn.setInstanceFollowRedirects(true);
            conn.setRequestProperty("Accept", "application/json");
            conn.setRequestProperty("User-Agent", USER_AGENT);
            if (token != null && !token.isEmpty()) {
                conn.setRequestProperty("Authorization", "Bearer " + token);
                conn.setRequestProperty("X-Grock-Token", token);
            }

            int code = conn.getResponseCode();
            InputStream in;
            if (code >= 200 && code < 300) {
                in = conn.getInputStream();
            } else {
                in = conn.getErrorStream();
            }
            String body = in == null ? "" : readAll(in, 8 * 1024 * 1024);
            if (code < 200 || code >= 300) {
                throw new IOException("HTTP " + code + (body.isEmpty() ? "" : " · " + trim(body, 180)));
            }
            return body;
        } finally {
            if (conn != null) {
                conn.disconnect();
            }
        }
    }

    private static String readAll(InputStream raw, int limit) throws IOException {
        BufferedInputStream in = new BufferedInputStream(raw);
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        byte[] buf = new byte[8192];
        int n;
        int total = 0;
        while ((n = in.read(buf)) != -1) {
            total += n;
            if (total > limit) {
                throw new IOException("响应内容过大");
            }
            out.write(buf, 0, n);
        }
        return new String(out.toByteArray(), StandardCharsets.UTF_8);
    }

    private static String trim(String s, int max) {
        String one = s.replace('\n', ' ').replace('\r', ' ').trim();
        return one.length() <= max ? one : one.substring(0, max) + "…";
    }

    // ---------------------------------------------------------------------
    // Model + tolerant parsers (the gateway may wrap arrays in envelopes).
    // ---------------------------------------------------------------------

    public static final class PermissionItem {
        public final String id;
        public final String sessionId;
        public final String title;
        public final String status;

        PermissionItem(String id, String sessionId, String title, String status) {
            this.id = id;
            this.sessionId = sessionId;
            this.title = title;
            this.status = status;
        }
    }

    public static final class SessionItem {
        public final String id;
        public final String title;
        public final String status;

        SessionItem(String id, String title, String status) {
            this.id = id;
            this.title = title;
            this.status = status;
        }
    }

    public static final class HealthInfo {
        public String version = "";
        public String status = "";
        public final List<String> agents = new ArrayList<>();
    }

    public static List<PermissionItem> parsePermissions(String body) {
        List<PermissionItem> out = new ArrayList<>();
        JSONArray arr = findArray(body, "permissions", "items", "pendingPermissions", "pending", "data");
        if (arr == null) {
            return out;
        }
        for (int i = 0; i < arr.length(); i++) {
            JSONObject o = arr.optJSONObject(i);
            if (o == null) {
                continue;
            }
            String id = firstNonEmpty(o, "id", "reqId", "requestId", "req_id");
            if (id.isEmpty()) {
                continue;
            }
            String sessionId = firstNonEmpty(o, "sessionId", "session_id", "session");
            String status = firstNonEmpty(o, "status", "state");
            if (!status.isEmpty() && !"pending".equalsIgnoreCase(status)) {
                continue;
            }
            String title = firstNonEmpty(o, "title", "summary", "description");
            if (title.isEmpty()) {
                JSONObject tool = o.optJSONObject("toolCall");
                if (tool == null) {
                    tool = o.optJSONObject("tool_call");
                }
                if (tool == null) {
                    tool = o.optJSONObject("tool");
                }
                if (tool != null) {
                    title = firstNonEmpty(tool, "title", "name", "kind");
                }
            }
            if (title.isEmpty()) {
                title = "工具操作请求";
            }
            out.add(new PermissionItem(id, sessionId, title, "pending"));
        }
        return out;
    }

    public static List<SessionItem> parseSessions(String body) {
        List<SessionItem> out = new ArrayList<>();
        JSONArray arr = findArray(body, "sessions", "items", "data");
        if (arr == null) {
            return out;
        }
        for (int i = 0; i < arr.length(); i++) {
            JSONObject o = arr.optJSONObject(i);
            if (o == null) {
                continue;
            }
            String id = firstNonEmpty(o, "id", "sessionId", "session_id");
            if (id.isEmpty()) {
                continue;
            }
            String title = firstNonEmpty(o, "title", "name");
            if (title.isEmpty()) {
                title = "会话 " + shortId(id);
            }
            String status = firstNonEmpty(o, "status", "state").toLowerCase(Locale.ROOT);
            out.add(new SessionItem(id, title, status));
        }
        return out;
    }

    public static HealthInfo parseHealth(String body) {
        HealthInfo info = new HealthInfo();
        JSONObject root = null;
        try {
            root = new JSONObject(body == null ? "" : body);
        } catch (Exception ignored) {
        }
        if (root == null) {
            info.status = "ok";
            return info;
        }
        info.version = firstNonEmpty(root, "version", "build", "serverVersion");
        info.status = firstNonEmpty(root, "status", "state");
        if (info.status.isEmpty() && root.optBoolean("ok", false)) {
            info.status = "ok";
        }

        Object driversNode = root.opt("drivers");
        if (driversNode == null) {
            driversNode = root.opt("driverSummary");
        }
        if (driversNode == null) {
            driversNode = root.opt("availableDrivers");
        }
        collectAgents(info.agents, driversNode);

        Object agentsNode = root.opt("agents");
        if (agentsNode == null) {
            agentsNode = root.opt("availableAgents");
        }
        collectAgents(info.agents, agentsNode);
        return info;
    }

    private static void collectAgents(List<String> out, Object node) {
        if (node instanceof JSONArray) {
            JSONArray arr = (JSONArray) node;
            for (int i = 0; i < arr.length(); i++) {
                Object raw = arr.opt(i);
                if (raw instanceof String) {
                    addAgent(out, (String) raw);
                } else if (raw instanceof JSONObject) {
                    JSONObject o = (JSONObject) raw;
                    if (!o.optBoolean("available", true)) {
                        continue;
                    }
                    addAgent(out, firstNonEmpty(o, "id", "name", "driverId"));
                }
            }
        } else if (node instanceof JSONObject) {
            JSONObject map = (JSONObject) node;
            java.util.Iterator<String> it = map.keys();
            while (it.hasNext()) {
                String key = it.next();
                Object val = map.opt(key);
                if (val instanceof JSONObject) {
                    JSONObject o = (JSONObject) val;
                    if (!o.optBoolean("available", true)) {
                        continue;
                    }
                    String id = firstNonEmpty(o, "id", "name", "driverId");
                    addAgent(out, id.isEmpty() ? key : id);
                } else if (val instanceof Boolean) {
                    if ((Boolean) val) {
                        addAgent(out, key);
                    }
                } else if (val instanceof String) {
                    addAgent(out, (String) val);
                } else {
                    addAgent(out, key);
                }
            }
        }
    }

    private static void addAgent(List<String> agents, String id) {
        if (id == null) {
            return;
        }
        String v = id.trim();
        if (v.isEmpty()) {
            return;
        }
        for (String existing : agents) {
            if (existing.equalsIgnoreCase(v)) {
                return;
            }
        }
        agents.add(v);
    }

    private static JSONArray findArray(String body, String... keys) {
        try {
            JSONArray arr = new JSONArray(body == null ? "[]" : body);
            return arr;
        } catch (Exception ignored) {
        }
        JSONObject root;
        try {
            root = new JSONObject(body == null ? "{}" : body);
        } catch (Exception e) {
            return null;
        }
        for (String key : keys) {
            JSONArray arr = root.optJSONArray(key);
            if (arr != null) {
                return arr;
            }
            JSONObject obj = root.optJSONObject(key);
            if (obj != null) {
                for (String inner : new String[]{"items", "list", "data", "pending"}) {
                    JSONArray nested = obj.optJSONArray(inner);
                    if (nested != null) {
                        return nested;
                    }
                }
            }
        }
        return null;
    }

    private static String firstNonEmpty(JSONObject o, String... keys) {
        for (String key : keys) {
            String v = o.optString(key, "");
            if (v != null && !v.trim().isEmpty() && !"null".equalsIgnoreCase(v)) {
                return v.trim();
            }
        }
        return "";
    }

    public static String shortId(String id) {
        if (id == null) {
            return "?";
        }
        return id.length() <= 8 ? id : id.substring(0, 8);
    }
}
