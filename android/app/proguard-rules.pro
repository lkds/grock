# Grock is built without minification for the release APK, but keep the JS bridge
# safe if minification is enabled later.
-keepclassmembers class com.grock.mobile.MainActivity$GrockBridge {
    @android.webkit.JavascriptInterface <methods>;
}
-keep class com.grock.mobile.MainActivity$GrockBridge { *; }
