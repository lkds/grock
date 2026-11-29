# Grock Android 客户端

纯 Java + Android Framework API 的原生 WebView 壳工程，包名 `com.grock.mobile`，应用名 **Grock**。
无 Kotlin、无 AndroidX、无第三方运行时依赖，`minSdk 26 / targetSdk 34 / compileSdk 34`。

## 目录

```
android/
├── settings.gradle / build.gradle / gradle.properties
├── gradlew / gradle/wrapper/            # Gradle 8.7 wrapper
├── grock-release.jks                    # Release 签名密钥
├── local.properties                     # sdk.dir=/opt/android-sdk
└── app/src/main/
    ├── AndroidManifest.xml
    ├── java/com/grock/mobile/
    │   ├── MainActivity.java            # WebView + window.GrockNative 桥
    │   ├── SettingsActivity.java        # 原生服务器配置页
    │   ├── MonitorService.java          # 前台轮询 / 审批与完工通知
    │   ├── NotificationHelper.java      # grock_service / grock_alerts 渠道
    │   ├── GrockApp.java                # 通知渠道初始化
    │   ├── Prefs.java                   # grock_prefs 持久化
    │   └── Net.java                     # 无依赖 HTTP + 容错 JSON 解析
    └── res/                             # 深色主题、布局、自适应矢量图标
```

## 构建

```bash
cd /root/grock/android
gradle assembleRelease --no-daemon \
  -Dhttp.proxyHost=127.0.0.1 -Dhttp.proxyPort=10808 \
  -Dhttps.proxyHost=127.0.0.1 -Dhttps.proxyPort=10808
```

代理参数也已写入 `gradle.properties` 的 `systemProp.*`，通常无需在命令行重复。

产物：

```
app/build/outputs/apk/release/app-release.apk
/root/grock/dist/grock-android.apk
```

## 签名

密钥库 `grock-release.jks`（JKS，RSA 2048，有效期 36500 天）。签名口令不写入仓库，构建时请通过
环境变量 `GROCK_STORE_PASSWORD` / `GROCK_KEY_PASSWORD`（可选 `GROCK_KEY_ALIAS`）提供，
或写入 `~/.gradle/gradle.properties` 的 `grock.storePassword` / `grock.keyPassword` / `grock.keyAlias`：

- alias：`grock`（可用环境变量 `GROCK_KEY_ALIAS` 覆盖）
- storePassword / keyPassword：`<your-keystore-password>`

如需重新生成：

```bash
keytool -genkeypair -v -keystore grock-release.jks -storetype JKS \
  -alias grock -keyalg RSA -keysize 2048 -validity 36500 \
  -storepass <your-keystore-password> -keypass <your-keystore-password> \
  -dname "CN=Grock Mobile, OU=Grock, O=Grock, L=Hangzhou, ST=Zhejiang, C=CN"
```

## 校验

```bash
/opt/android-sdk/build-tools/34.0.0/apksigner verify --verbose /root/grock/dist/grock-android.apk
/opt/android-sdk/build-tools/34.0.0/apksigner verify --verbose --min-sdk-version 21 /root/grock/dist/grock-android.apk
/opt/android-sdk/build-tools/34.0.0/aapt2 dump badging /root/grock/dist/grock-android.apk
```

> 注：APK 同时包含 V1/V2/V3 签名。默认按 APK 的 `minSdkVersion=26` 校验时，
> `apksigner` 会跳过 JAR/V1 校验（API 26+ 使用 V2/V3）；追加
> `--min-sdk-version 21` 可同时看到 V1/V2/V3 全部通过。

## window.GrockNative 桥

`boolean isNativeApp()`、`String getServerUrl()`、`String getToken()`、
`void openSettings()`、`void startVoiceInput()`、`void vibrate(long ms)`、
`void copyText(String text)`、`void notifyLocal(String title, String body, String sessionId)`。

语音识别结果回调：`window.__grockOnVoiceResult("<json string>")`。
通知深链进入会话：`window.__grockOpenSession("<sessionId>")`，首次加载时回退为 `#session=<id>`。
返回键优先询问前端 `window.__grockHandleBack()` / `window.__grockCloseDrawer()`，否则 2 秒内双击退出。
