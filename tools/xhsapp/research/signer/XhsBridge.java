import com.alibaba.fastjson.JSON;
import com.alibaba.fastjson.JSONArray;
import com.alibaba.fastjson.JSONObject;
import com.github.unidbg.AndroidEmulator;
import com.github.unidbg.Emulator;
import com.github.unidbg.arm.HookStatus;
import com.github.unidbg.hook.HookContext;
import com.github.unidbg.hook.ReplaceCallback;
import com.github.unidbg.hook.xhook.IxHook;
import com.github.unidbg.linux.android.AndroidEmulatorBuilder;
import com.github.unidbg.linux.android.AndroidResolver;
import com.github.unidbg.linux.android.XHookImpl;
import com.github.unidbg.linux.android.dvm.AbstractJni;
import com.github.unidbg.linux.android.dvm.BaseVM;
import com.github.unidbg.linux.android.dvm.DalvikModule;
import com.github.unidbg.linux.android.dvm.DvmClass;
import com.github.unidbg.linux.android.dvm.DvmObject;
import com.github.unidbg.linux.android.dvm.StringObject;
import com.github.unidbg.linux.android.dvm.VM;
import com.github.unidbg.linux.android.dvm.VaList;
import com.github.unidbg.linux.android.dvm.array.ArrayObject;
import com.github.unidbg.linux.android.dvm.array.ByteArray;
import com.github.unidbg.memory.Memory;

import java.io.BufferedReader;
import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileDescriptor;
import java.io.FileOutputStream;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.io.OutputStream;
import java.io.PrintStream;
import java.net.HttpURLConnection;
import java.net.URI;
import java.net.URL;
import java.nio.charset.Charset;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;

/**
 * JSONL signer bridge for libxyass.so 8.84.5.5.
 *
 * Protocol (one JSON object per line on stdin/stdout, see tools/xhsapp/README.md):
 *   {"op":"ping"} -> {"ok":true,"version":"xhs-bridge/0.1"}
 *   {"op":"roundtrip","method":"GET","url":"...","headers":{"k":"v"},"body":"<base64>"}
 *     -> {"ok":true,"status":200,"headers":{...},"body":"<base64>","attempts":N}
 *   {"op":"state"} -> {"ok":true,"state":{"prefs":{...}}}
 *   {"op":"shutdown"} -> process exits
 *
 * The native XhsHttpInterceptor runs inside unidbg. Its Chain.proceed is wired
 * to a real HTTPS request, so the native 406 + Xy-Ter-Str -> main_hmac update
 * -> retry loop talks to the live server.
 */
public class XhsBridge extends AbstractJni {
    static final String PKG = "com.xingin.xhs";
    static final String APP_ROOT = "/data/user/0/" + PKG;
    static final String FILES_DIR = APP_ROOT + "/files";
    static final String CACHE_DIR = APP_ROOT + "/cache";
    static final int DEFAULT_APP_ID = -319115519;

    static PrintStream PROTOCOL_OUT;

    final AndroidEmulator emulator;
    final VM vm;
    final DalvikModule dalvikModule;
    final DvmClass interceptorClass;
    final long cPtr;

    final Map<String, Object> prefs = new LinkedHashMap<>();

    // ---- per-request state ----
    String requestUrl;
    String requestMethod = "GET";
    byte[] requestBodyBytes;
    final Map<String, String> requestHeaders = new LinkedHashMap<>();
    final Map<String, String> builtRequestHeaders = new LinkedHashMap<>();

    // ---- response state handed to the native code ----
    int responseCode = 200;
    Map<String, String> responseHeaders = new LinkedHashMap<>();
    byte[] responseBodyBytes = new byte[0];

    // ---- final real response observed by the bridge ----
    int finalStatus = 0;
    Map<String, String> finalHeaders = new LinkedHashMap<>();
    byte[] finalBody = new byte[0];
    int proceedCount = 0;

    String deviceId;
    int appId = DEFAULT_APP_ID;

    final DvmObject<?> applicationObject;
    final DvmObject<?> contextObject;
    final DvmObject<?> packageManagerObject;
    final DvmObject<?> packageInfoObject;
    final DvmObject<?> sharedPreferencesObject;
    final DvmObject<?> sharedPreferencesEditorObject;
    final DvmObject<?> requestObject;
    final DvmObject<?> requestBuilderObject;
    final DvmObject<?> requestBodyObject;
    final DvmObject<?> headersObject;
    final DvmObject<?> httpUrlObject;
    final DvmObject<?> chainObject;
    final DvmObject<?> responseObject;
    final DvmObject<?> responseBodyObject;
    final DvmObject<?> charsetUtf8Object;
    final DvmObject<?> filesDirObject;
    final DvmObject<?> cacheDirObject;
    final ArrayObject signaturesArray;

    static final class Config {
        String soPath = "E:/xhs_workspace/apk/lib/arm64-v8a/libxyass.so";
        String apkPath = "C:/Users/Administrator/Downloads/xiaohongshu-6.apk";
        String deviceId = "11111111-2222-4333-8444-555555555555";
        String token = "main";
        String hmac = "";
        int appId = DEFAULT_APP_ID;
        boolean verbose = false;
        final Map<String, String> extraPrefs = new LinkedHashMap<>();
    }

    public XhsBridge(Config cfg) {
        this.deviceId = cfg.deviceId;
        this.appId = cfg.appId;
        if (cfg.hmac != null && !cfg.hmac.isEmpty()) {
            prefs.put("main_hmac", cfg.hmac);
        }
        prefs.putAll(cfg.extraPrefs);

        File apkFile = new File(cfg.apkPath);
        emulator = AndroidEmulatorBuilder.for64Bit().setProcessName(PKG).build();
        Memory memory = emulator.getMemory();
        memory.setLibraryResolver(new AndroidResolver(23));
        vm = apkFile.exists() ? emulator.createDalvikVM(apkFile) : emulator.createDalvikVM();
        vm.setVerbose(cfg.verbose);
        vm.setJni(this);

        DvmClass contextClass = vm.resolveClass("android/content/Context");
        DvmClass applicationClass = vm.resolveClass("android/app/Application", contextClass);
        applicationObject = applicationClass.newObject("app");
        contextObject = contextClass.newObject("ctx");
        packageManagerObject = vm.resolveClass("android/content/pm/PackageManager").newObject("pm");
        packageInfoObject = vm.resolveClass("android/content/pm/PackageInfo").newObject("pi");
        sharedPreferencesObject = vm.resolveClass("android/content/SharedPreferences").newObject("sp");
        sharedPreferencesEditorObject = vm.resolveClass("android/content/SharedPreferences$Editor").newObject("editor");
        requestObject = vm.resolveClass("okhttp3/Request").newObject("request");
        requestBuilderObject = vm.resolveClass("okhttp3/Request$Builder").newObject("requestBuilder");
        requestBodyObject = vm.resolveClass("okhttp3/RequestBody").newObject("requestBody");
        headersObject = vm.resolveClass("okhttp3/Headers").newObject("headers");
        httpUrlObject = vm.resolveClass("okhttp3/HttpUrl").newObject("url");
        chainObject = vm.resolveClass("okhttp3/Interceptor$Chain").newObject("chain");
        responseObject = vm.resolveClass("okhttp3/Response").newObject("response");
        responseBodyObject = vm.resolveClass("okhttp3/ResponseBody").newObject("responseBody");
        charsetUtf8Object = vm.resolveClass("java/nio/charset/Charset").newObject(StandardCharsets.UTF_8);
        filesDirObject = vm.resolveClass("java/io/File").newObject(FILES_DIR);
        cacheDirObject = vm.resolveClass("java/io/File").newObject(CACHE_DIR);
        signaturesArray = new ArrayObject(vm.resolveClass("android/content/pm/Signature").newObject(Integer.valueOf(-1083242518)));
        resolveCommonClasses();

        dalvikModule = vm.loadLibrary(new File(cfg.soPath), false);
        dalvikModule.callJNI_OnLoad(emulator);
        interceptorClass = vm.resolveClass("com/xingin/shield/http/XhsHttpInterceptor");
        installAbortHook();
        interceptorClass.callStaticJniMethod(emulator, "initializeNative()V");
        cPtr = interceptorClass.callStaticJniMethodLong(
                emulator,
                "initialize(Ljava/lang/String;)J",
                new StringObject(vm, cfg.token));
        System.err.println("[bridge] native ready cPtr=" + cPtr + " deviceId=" + deviceId + " prefs=" + prefs);
    }

    private void installAbortHook() {
        try {
            IxHook xHook = XHookImpl.getInstance(emulator);
            xHook.register("libxyass.so", "abort", new ReplaceCallback() {
                @Override
                public HookStatus onCall(Emulator<?> emulator, HookContext context, long originFunction) {
                    throw new IllegalStateException("abort called from libxyass.so");
                }
            }, true);
            xHook.refresh();
        } catch (Throwable t) {
            System.err.println("[bridge] xhook unavailable: " + t);
        }
    }

    private void resolveCommonClasses() {
        vm.resolveClass("android/app/ActivityThread");
        vm.resolveClass("android/content/SharedPreferences");
        vm.resolveClass("android/content/SharedPreferences$Editor");
        vm.resolveClass("android/content/pm/PackageManager");
        vm.resolveClass("android/content/pm/PackageInfo");
        vm.resolveClass("android/content/pm/Signature");
        vm.resolveClass("com/xingin/shield/http/ContextHolder");
        vm.resolveClass("com/xingin/shield/http/Base64Helper");
        vm.resolveClass("com/xingin/shield/http/ShieldLogger");
        vm.resolveClass("okhttp3/Request");
        vm.resolveClass("okhttp3/Request$Builder");
        vm.resolveClass("okhttp3/RequestBody");
        vm.resolveClass("okhttp3/MediaType");
        vm.resolveClass("okhttp3/Headers");
        vm.resolveClass("okhttp3/HttpUrl");
        vm.resolveClass("okhttp3/Interceptor$Chain");
        vm.resolveClass("okhttp3/Response");
        vm.resolveClass("okhttp3/ResponseBody");
        vm.resolveClass("okio/Buffer");
        vm.resolveClass("java/io/File");
        vm.resolveClass("java/nio/charset/Charset");
        vm.resolveClass("java/nio/charset/StandardCharsets");
        vm.resolveClass("java/util/List");
        vm.resolveClass("java/util/Map");
        vm.resolveClass("java/util/HashMap");
    }

    // ===================== protocol =====================

    static void emit(JSONObject obj) {
        PROTOCOL_OUT.println(JSON.toJSONString(obj));
        PROTOCOL_OUT.flush();
    }

    static void emitError(String message) {
        JSONObject obj = new JSONObject(true);
        obj.put("ok", false);
        obj.put("error", message == null ? "unknown error" : message);
        emit(obj);
    }

    JSONObject stateJson() {
        JSONObject state = new JSONObject(true);
        JSONObject p = new JSONObject(true);
        for (Map.Entry<String, Object> e : prefs.entrySet()) {
            p.put(e.getKey(), e.getValue());
        }
        state.put("prefs", p);
        return state;
    }

    void handleRoundTrip(JSONObject req) {
        try {
            String method = req.getString("method");
            requestMethod = (method == null || method.isEmpty()) ? "GET" : method.toUpperCase(Locale.ROOT);
            requestUrl = req.getString("url");
            if (requestUrl == null || requestUrl.isEmpty()) {
                emitError("roundtrip: url is required");
                return;
            }
            requestHeaders.clear();
            JSONObject headers = req.getJSONObject("headers");
            if (headers != null) {
                for (String key : headers.keySet()) {
                    Object value = headers.get(key);
                    if (value == null) {
                        continue;
                    }
                    if (value instanceof JSONArray) {
                        List<?> list = (List<?>) value;
                        requestHeaders.put(key, list.isEmpty() ? "" : String.valueOf(list.get(0)));
                    } else {
                        requestHeaders.put(key, String.valueOf(value));
                    }
                }
            }
            String bodyB64 = req.getString("body");
            requestBodyBytes = (bodyB64 == null || bodyB64.isEmpty()) ? null : Base64.getDecoder().decode(bodyB64);
            builtRequestHeaders.clear();
            builtRequestHeaders.putAll(requestHeaders);

            responseCode = 0;
            responseHeaders = new LinkedHashMap<>();
            responseBodyBytes = new byte[0];
            finalStatus = 0;
            finalHeaders = new LinkedHashMap<>();
            finalBody = new byte[0];
            proceedCount = 0;

            interceptorClass.callStaticJniMethodObject(
                    emulator,
                    "intercept(Lokhttp3/Interceptor$Chain;J)Lokhttp3/Response;",
                    chainObject,
                    cPtr);

            if (finalStatus == 0) {
                emitError("native interceptor completed without calling Chain.proceed");
                return;
            }
            JSONObject out = new JSONObject(true);
            out.put("ok", true);
            out.put("status", finalStatus);
            JSONObject outHeaders = new JSONObject(true);
            for (Map.Entry<String, String> e : finalHeaders.entrySet()) {
                outHeaders.put(e.getKey(), e.getValue());
            }
            out.put("headers", outHeaders);
            out.put("body", Base64.getEncoder().encodeToString(finalBody));
            out.put("attempts", proceedCount);
            out.put("state", stateJson());
            emit(out);
        } catch (Throwable t) {
            t.printStackTrace();
            emitError(t.getClass().getSimpleName() + ": " + t.getMessage());
        }
    }

    DvmObject<?> doProceed() {
        proceedCount++;
        Map<String, String> sendHeaders = new LinkedHashMap<>(builtRequestHeaders);
        System.err.println("[bridge] proceed#" + proceedCount + " " + requestMethod + " " + requestUrl
                + " headers=" + sendHeaders.keySet());

        int code;
        Map<String, String> headers = new LinkedHashMap<>();
        byte[] body;
        HttpURLConnection conn = null;
        try {
            URL url = new URL(requestUrl);
            conn = (HttpURLConnection) url.openConnection();
            conn.setInstanceFollowRedirects(false);
            conn.setConnectTimeout(15000);
            conn.setReadTimeout(30000);
            conn.setUseCaches(false);
            conn.setRequestMethod(requestMethod);
            for (Map.Entry<String, String> e : sendHeaders.entrySet()) {
                String name = e.getKey();
                if (name == null || name.isEmpty()) {
                    continue;
                }
                String lower = name.toLowerCase(Locale.ROOT);
                if (lower.equals("host") || lower.equals("content-length") || lower.equals("connection")
                        || lower.equals("transfer-encoding") || lower.equals("upgrade")) {
                    continue;
                }
                try {
                    conn.setRequestProperty(name, e.getValue() == null ? "" : e.getValue());
                } catch (IllegalArgumentException ignored) {
                }
            }
            if (requestBodyBytes != null && requestBodyBytes.length > 0
                    && !"GET".equals(requestMethod) && !"HEAD".equals(requestMethod)) {
                conn.setDoOutput(true);
                try (OutputStream os = conn.getOutputStream()) {
                    os.write(requestBodyBytes);
                    os.flush();
                }
            }
            code = conn.getResponseCode();
            InputStream is = code >= 400 ? conn.getErrorStream() : conn.getInputStream();
            body = readAll(is);
            Map<String, List<String>> raw = conn.getHeaderFields();
            if (raw != null) {
                for (Map.Entry<String, List<String>> e : raw.entrySet()) {
                    if (e.getKey() == null) {
                        continue;
                    }
                    List<String> values = e.getValue();
                    String joined;
                    if (values == null || values.isEmpty()) {
                        joined = "";
                    } else if (values.size() == 1) {
                        joined = values.get(0);
                    } else if ("set-cookie".equalsIgnoreCase(e.getKey())) {
                        joined = String.join("\n", values);
                    } else {
                        joined = String.join(", ", values);
                    }
                    headers.put(e.getKey(), joined);
                }
            }
        } catch (Exception ex) {
            System.err.println("[bridge] http error: " + ex);
            ex.printStackTrace();
            code = 599;
            headers = new LinkedHashMap<>();
            headers.put("Content-Type", "application/json");
            headers.put("X-Bridge-Error", String.valueOf(ex.getMessage()));
            body = ("{\"success\":false,\"code\":-1,\"msg\":\"bridge http error: "
                    + String.valueOf(ex.getMessage()).replace("\\", "\\\\").replace("\"", "\\\"") + "\"}")
                    .getBytes(StandardCharsets.UTF_8);
        } finally {
            if (conn != null) {
                conn.disconnect();
            }
        }

        responseCode = code;
        responseHeaders = headers;
        responseBodyBytes = body;
        finalStatus = code;
        finalHeaders = headers;
        finalBody = body;

        StringBuilder sb = new StringBuilder();
        sb.append("[bridge] proceed#").append(proceedCount).append(" -> ").append(code)
                .append(" bodyLen=").append(body.length);
        if (code == 406) {
            sb.append(" xy-ter-str=").append(getHeader(headers, "xy-ter-str"));
        }
        System.err.println(sb);
        return responseObject;
    }

    static byte[] readAll(InputStream is) throws Exception {
        if (is == null) {
            return new byte[0];
        }
        try (InputStream in = is; ByteArrayOutputStream out = new ByteArrayOutputStream()) {
            byte[] buf = new byte[8192];
            int n;
            while ((n = in.read(buf)) != -1) {
                out.write(buf, 0, n);
            }
            return out.toByteArray();
        }
    }

    public static void main(String[] args) throws Exception {
        PROTOCOL_OUT = new PrintStream(new FileOutputStream(FileDescriptor.out), true, "UTF-8");
        System.setOut(System.err);

        Config cfg = parseArgs(args);
        XhsBridge bridge;
        try {
            bridge = new XhsBridge(cfg);
        } catch (Throwable t) {
            t.printStackTrace();
            System.err.println("[bridge] fatal: " + t);
            System.exit(1);
            return;
        }

        BufferedReader reader = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8));
        String line;
        while ((line = reader.readLine()) != null) {
            line = line.trim();
            if (line.isEmpty()) {
                continue;
            }
            JSONObject req;
            try {
                req = JSON.parseObject(line);
            } catch (Exception e) {
                emitError("invalid json: " + e.getMessage());
                continue;
            }
            String op = req.getString("op");
            if ("ping".equals(op)) {
                JSONObject out = new JSONObject(true);
                out.put("ok", true);
                out.put("version", "xhs-bridge/0.1");
                emit(out);
            } else if ("roundtrip".equals(op)) {
                bridge.handleRoundTrip(req);
            } else if ("state".equals(op)) {
                JSONObject out = new JSONObject(true);
                out.put("ok", true);
                out.put("state", bridge.stateJson());
                emit(out);
            } else if ("shutdown".equals(op)) {
                break;
            } else {
                emitError("unknown op: " + op);
            }
        }
        try {
            bridge.emulator.close();
        } catch (Throwable ignored) {
        }
    }

    static Config parseArgs(String[] args) {
        Config cfg = new Config();
        for (int i = 0; i < args.length; i++) {
            String arg = args[i];
            switch (arg) {
                case "--so":
                    cfg.soPath = args[++i];
                    break;
                case "--apk":
                    cfg.apkPath = args[++i];
                    break;
                case "--device-id":
                    cfg.deviceId = args[++i];
                    break;
                case "--token":
                    cfg.token = args[++i];
                    break;
                case "--hmac":
                    cfg.hmac = args[++i];
                    break;
                case "--app-id":
                    cfg.appId = (int) Long.parseLong(args[++i]);
                    break;
                case "--verbose":
                    cfg.verbose = true;
                    break;
                case "--pref": {
                    String kv = args[++i];
                    int eq = kv.indexOf('=');
                    if (eq > 0) {
                        cfg.extraPrefs.put(kv.substring(0, eq), kv.substring(eq + 1));
                    }
                    break;
                }
                default:
                    System.err.println("[bridge] ignoring unknown arg: " + arg);
            }
        }
        return cfg;
    }

    // ===================== JNI overrides =====================

    @Override
    public boolean acceptMethod(DvmClass dvmClass, String signature, boolean isStatic) {
        return true;
    }

    @Override
    public boolean acceptField(DvmClass dvmClass, String signature, boolean isStatic) {
        return true;
    }

    @Override
    public DvmObject<?> getStaticObjectField(BaseVM vm, DvmClass dvmClass, String signature) {
        if ("com/xingin/shield/http/ContextHolder->sContext:Landroid/content/Context;".equals(signature)) {
            return contextObject;
        }
        if ("com/xingin/shield/http/ContextHolder->sDeviceId:Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, deviceId);
        }
        if ("com/xingin/shield/http/ContextHolder->sLogger:Lcom/xingin/shield/http/ShieldLogger;".equals(signature)) {
            return null;
        }
        if ("java/nio/charset/StandardCharsets->UTF_8:Ljava/nio/charset/Charset;".equals(signature)) {
            return charsetUtf8Object;
        }
        System.err.println("[jni] getStaticObjectField unhandled: " + signature);
        return super.getStaticObjectField(vm, dvmClass, signature);
    }

    @Override
    public int getStaticIntField(BaseVM vm, DvmClass dvmClass, String signature) {
        if ("com/xingin/shield/http/ContextHolder->sAppId:I".equals(signature)) {
            return appId;
        }
        System.err.println("[jni] getStaticIntField unhandled: " + signature);
        return super.getStaticIntField(vm, dvmClass, signature);
    }

    @Override
    public boolean getStaticBooleanField(BaseVM vm, DvmClass dvmClass, String signature) {
        if ("com/xingin/shield/http/ContextHolder->sJavaLogEnabled:Z".equals(signature)) {
            return false;
        }
        System.err.println("[jni] getStaticBooleanField unhandled: " + signature);
        return super.getStaticBooleanField(vm, dvmClass, signature);
    }

    @Override
    public DvmObject<?> callStaticObjectMethodV(BaseVM vm, DvmClass dvmClass, String signature, VaList vaList) {
        if ("android/app/ActivityThread->currentApplication()Landroid/app/Application;".equals(signature)) {
            return applicationObject;
        }
        if ("java/nio/charset/Charset->defaultCharset()Ljava/nio/charset/Charset;".equals(signature)) {
            return charsetUtf8Object;
        }
        if ("com/xingin/shield/http/Base64Helper->decode(Ljava/lang/String;)[B".equals(signature)) {
            String value = String.valueOf(vaList.getObjectArg(0).getValue());
            return new ByteArray(this.vm, Base64.getDecoder().decode(value));
        }
        if ("com/xingin/shield/http/Base64Helper->encodeToString([B)Ljava/lang/String;".equals(signature)) {
            ByteArray data = (ByteArray) vaList.getObjectArg(0);
            return new StringObject(this.vm, Base64.getEncoder().encodeToString(data.getValue()));
        }
        if ("java/nio/charset/Charset->forName(Ljava/lang/String;)Ljava/nio/charset/Charset;".equals(signature)) {
            String charset = String.valueOf(vaList.getObjectArg(0).getValue());
            return this.vm.resolveClass("java/nio/charset/Charset").newObject(Charset.forName(charset));
        }
        System.err.println("[jni] callStaticObjectMethodV unhandled: " + signature);
        return super.callStaticObjectMethodV(vm, dvmClass, signature, vaList);
    }

    @Override
    public long callStaticLongMethodV(BaseVM vm, DvmClass dvmClass, String signature, VaList vaList) {
        if ("java/lang/System->currentTimeMillis()J".equals(signature)) {
            return System.currentTimeMillis();
        }
        System.err.println("[jni] callStaticLongMethodV unhandled: " + signature);
        return super.callStaticLongMethodV(vm, dvmClass, signature, vaList);
    }

    @Override
    public void callStaticVoidMethodV(BaseVM vm, DvmClass dvmClass, String signature, VaList vaList) {
        if ("com/xingin/shield/http/ContextHolder->writeLog(I)V".equals(signature)) {
            return;
        }
        if (signature.startsWith("com/xingin/shield/http/ShieldLogger->")) {
            return;
        }
        System.err.println("[jni] callStaticVoidMethodV unhandled: " + signature);
        super.callStaticVoidMethodV(vm, dvmClass, signature, vaList);
    }

    @Override
    public DvmObject<?> callObjectMethodV(BaseVM vm, DvmObject<?> dvmObject, String signature, VaList vaList) {
        if (signature.endsWith("->getPackageManager()Landroid/content/pm/PackageManager;")) {
            return packageManagerObject;
        }
        if (signature.endsWith("->getPackageName()Ljava/lang/String;")) {
            return new StringObject(this.vm, PKG);
        }
        if (signature.endsWith("->getSharedPreferences(Ljava/lang/String;I)Landroid/content/SharedPreferences;")) {
            return sharedPreferencesObject;
        }
        if (signature.endsWith("->getFilesDir()Ljava/io/File;")) {
            return filesDirObject;
        }
        if (signature.endsWith("->getCacheDir()Ljava/io/File;")) {
            return cacheDirObject;
        }
        if (signature.endsWith("->getDir(Ljava/lang/String;I)Ljava/io/File;")) {
            String name = String.valueOf(vaList.getObjectArg(0).getValue());
            return this.vm.resolveClass("java/io/File").newObject(APP_ROOT + "/app_" + name);
        }
        if (signature.endsWith("->openFileOutput(Ljava/lang/String;I)Ljava/io/FileOutputStream;")) {
            String name = String.valueOf(vaList.getObjectArg(0).getValue());
            return this.vm.resolveClass("java/io/FileOutputStream").newObject(FILES_DIR + "/" + name);
        }
        if (signature.endsWith("->getPackageInfo(Ljava/lang/String;I)Landroid/content/pm/PackageInfo;")) {
            return packageInfoObject;
        }
        if ("android/content/SharedPreferences->edit()Landroid/content/SharedPreferences$Editor;".equals(signature)) {
            return sharedPreferencesEditorObject;
        }
        if ("android/content/SharedPreferences->getString(Ljava/lang/String;Ljava/lang/String;)Ljava/lang/String;".equals(signature)) {
            String key = String.valueOf(vaList.getObjectArg(0).getValue());
            DvmObject<?> defValue = vaList.getObjectArg(1);
            Object value = prefs.get(key);
            return new StringObject(this.vm, value == null ? (defValue == null ? null : String.valueOf(defValue.getValue())) : String.valueOf(value));
        }
        if ("android/content/SharedPreferences$Editor->putString(Ljava/lang/String;Ljava/lang/String;)Landroid/content/SharedPreferences$Editor;".equals(signature)) {
            prefs.put(String.valueOf(vaList.getObjectArg(0).getValue()), String.valueOf(vaList.getObjectArg(1).getValue()));
            return sharedPreferencesEditorObject;
        }
        if ("android/content/SharedPreferences$Editor->putInt(Ljava/lang/String;I)Landroid/content/SharedPreferences$Editor;".equals(signature)) {
            prefs.put(String.valueOf(vaList.getObjectArg(0).getValue()), vaList.getIntArg(1));
            return sharedPreferencesEditorObject;
        }
        if ("android/content/SharedPreferences$Editor->putLong(Ljava/lang/String;J)Landroid/content/SharedPreferences$Editor;".equals(signature)) {
            prefs.put(String.valueOf(vaList.getObjectArg(0).getValue()), vaList.getLongArg(1));
            return sharedPreferencesEditorObject;
        }
        if ("android/content/SharedPreferences$Editor->putBoolean(Ljava/lang/String;Z)Landroid/content/SharedPreferences$Editor;".equals(signature)) {
            prefs.put(String.valueOf(vaList.getObjectArg(0).getValue()), vaList.getIntArg(1) != 0);
            return sharedPreferencesEditorObject;
        }
        if ("android/content/SharedPreferences$Editor->remove(Ljava/lang/String;)Landroid/content/SharedPreferences$Editor;".equals(signature)) {
            prefs.remove(String.valueOf(vaList.getObjectArg(0).getValue()));
            return sharedPreferencesEditorObject;
        }
        if ("android/content/SharedPreferences$Editor->clear()Landroid/content/SharedPreferences$Editor;".equals(signature)) {
            prefs.clear();
            return sharedPreferencesEditorObject;
        }
        if ("java/io/File->getAbsolutePath()Ljava/lang/String;".equals(signature)
                || "java/io/File->getPath()Ljava/lang/String;".equals(signature)
                || "java/io/File->toString()Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, String.valueOf(dvmObject.getValue()));
        }
        if ("java/lang/String->getBytes(Ljava/nio/charset/Charset;)[B".equals(signature)) {
            String value = String.valueOf(dvmObject.getValue());
            return new ByteArray(this.vm, value.getBytes(StandardCharsets.UTF_8));
        }
        if ("okhttp3/Interceptor$Chain->request()Lokhttp3/Request;".equals(signature)) {
            return requestObject;
        }
        if ("okhttp3/Interceptor$Chain->proceed(Lokhttp3/Request;)Lokhttp3/Response;".equals(signature)) {
            return doProceed();
        }
        if ("okhttp3/Request->url()Lokhttp3/HttpUrl;".equals(signature)) {
            return httpUrlObject;
        }
        if ("okhttp3/Request->headers()Lokhttp3/Headers;".equals(signature)) {
            return headersObject;
        }
        if ("okhttp3/Request->body()Lokhttp3/RequestBody;".equals(signature)) {
            return requestBodyBytes == null ? null : requestBodyObject;
        }
        if ("okhttp3/Request->method()Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, requestMethod);
        }
        if ("okhttp3/Request->newBuilder()Lokhttp3/Request$Builder;".equals(signature)) {
            builtRequestHeaders.clear();
            builtRequestHeaders.putAll(requestHeaders);
            return requestBuilderObject;
        }
        if ("okhttp3/Request$Builder->build()Lokhttp3/Request;".equals(signature)) {
            return requestObject;
        }
        if ("okhttp3/Request$Builder->removeHeader(Ljava/lang/String;)Lokhttp3/Request$Builder;".equals(signature)) {
            builtRequestHeaders.remove(String.valueOf(vaList.getObjectArg(0).getValue()));
            return requestBuilderObject;
        }
        if ("okhttp3/Request$Builder->addHeader(Ljava/lang/String;Ljava/lang/String;)Lokhttp3/Request$Builder;".equals(signature)
                || "okhttp3/Request$Builder->header(Ljava/lang/String;Ljava/lang/String;)Lokhttp3/Request$Builder;".equals(signature)) {
            builtRequestHeaders.put(String.valueOf(vaList.getObjectArg(0).getValue()), String.valueOf(vaList.getObjectArg(1).getValue()));
            return requestBuilderObject;
        }
        if ("okhttp3/Request$Builder->post(Lokhttp3/RequestBody;)Lokhttp3/Request$Builder;".equals(signature)
                || "okhttp3/Request$Builder->method(Ljava/lang/String;Lokhttp3/RequestBody;)Lokhttp3/Request$Builder;".equals(signature)
                || "okhttp3/Request$Builder->url(Ljava/lang/String;)Lokhttp3/Request$Builder;".equals(signature)
                || "okhttp3/Request$Builder->url(Lokhttp3/HttpUrl;)Lokhttp3/Request$Builder;".equals(signature)) {
            return requestBuilderObject;
        }
        if ("okhttp3/HttpUrl->toString()Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, requestUrl);
        }
        if ("okhttp3/HttpUrl->encodedPath()Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, parseRequestUri().getRawPath());
        }
        if ("okhttp3/HttpUrl->encodedQuery()Ljava/lang/String;".equals(signature)) {
            String query = parseRequestUri().getRawQuery();
            return query == null ? null : new StringObject(this.vm, query);
        }
        if ("okhttp3/HttpUrl->scheme()Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, parseRequestUri().getScheme());
        }
        if ("okhttp3/HttpUrl->host()Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, parseRequestUri().getHost());
        }
        if ("okhttp3/Headers->get(Ljava/lang/String;)Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, defaultString(getHeader(requestHeaders, String.valueOf(vaList.getObjectArg(0).getValue()))));
        }
        if ("okhttp3/Headers->name(I)Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, headerNameAt(vaList.getIntArg(0)));
        }
        if ("okhttp3/Headers->value(I)Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, headerValueAt(vaList.getIntArg(0)));
        }
        if ("okhttp3/Headers->values(Ljava/lang/String;)Ljava/util/List;".equals(signature)) {
            String value = getHeader(requestHeaders, String.valueOf(vaList.getObjectArg(0).getValue()));
            List<String> values = new ArrayList<>();
            if (value != null) {
                values.add(value);
            }
            return newListObject(values);
        }
        if ("java/util/List->get(I)Ljava/lang/Object;".equals(signature)) {
            Object value = ((List<?>) dvmObject.getValue()).get(vaList.getIntArg(0));
            if (value instanceof String) {
                return new StringObject(this.vm, String.valueOf(value));
            }
            return this.vm.resolveClass("java/lang/Object").newObject(value);
        }
        if ("okio/Buffer->readByteArray()[B".equals(signature)) {
            BufferState state = (BufferState) dvmObject.getValue();
            return new ByteArray(this.vm, state == null ? new byte[0] : state.snapshot());
        }
        if ("okio/Buffer->readString(Ljava/nio/charset/Charset;)Ljava/lang/String;".equals(signature)) {
            BufferState state = (BufferState) dvmObject.getValue();
            byte[] value = state == null ? new byte[0] : state.snapshot();
            return new StringObject(this.vm, new String(value, StandardCharsets.UTF_8));
        }
        if ("okio/Buffer->write([B)Lokio/Buffer;".equals(signature)) {
            BufferState state = (BufferState) dvmObject.getValue();
            ByteArray data = (ByteArray) vaList.getObjectArg(0);
            if (state != null && data != null) {
                state.write(data.getValue());
            }
            return dvmObject;
        }
        if ("okio/Buffer->writeString(Ljava/lang/String;Ljava/nio/charset/Charset;)Lokio/Buffer;".equals(signature)) {
            BufferState state = (BufferState) dvmObject.getValue();
            if (state != null) {
                state.writeString(String.valueOf(vaList.getObjectArg(0).getValue()));
            }
            return dvmObject;
        }
        if ("okio/Buffer->clone()Lokio/Buffer;".equals(signature)) {
            BufferState state = (BufferState) dvmObject.getValue();
            return this.vm.resolveClass("okio/Buffer").newObject(state == null ? new BufferState() : state.copy());
        }
        if ("okhttp3/Response->body()Lokhttp3/ResponseBody;".equals(signature)) {
            return responseBodyObject;
        }
        if ("okhttp3/Response->header(Ljava/lang/String;)Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, defaultString(getHeader(responseHeaders, String.valueOf(vaList.getObjectArg(0).getValue()))));
        }
        if ("okhttp3/ResponseBody->string()Ljava/lang/String;".equals(signature)) {
            return new StringObject(this.vm, new String(responseBodyBytes, StandardCharsets.UTF_8));
        }
        if ("okhttp3/ResponseBody->bytes()[B".equals(signature)) {
            return new ByteArray(this.vm, responseBodyBytes);
        }
        if ("okhttp3/RequestBody->contentType()Lokhttp3/MediaType;".equals(signature)) {
            String contentType = getHeader(requestHeaders, "Content-Type");
            if (contentType == null || contentType.isEmpty()) {
                return null;
            }
            return this.vm.resolveClass("okhttp3/MediaType").newObject(contentType);
        }
        System.err.println("[jni] callObjectMethodV unhandled: " + signature);
        return super.callObjectMethodV(vm, dvmObject, signature, vaList);
    }

    @Override
    public void callVoidMethodV(BaseVM vm, DvmObject<?> dvmObject, String signature, VaList vaList) {
        if ("okhttp3/RequestBody->writeTo(Lokio/BufferedSink;)V".equals(signature)) {
            writeRequestBodyToSink(vaList.getObjectArg(0));
            return;
        }
        if ("android/content/SharedPreferences$Editor->apply()V".equals(signature)
                || "okhttp3/Response->close()V".equals(signature)
                || "okio/Buffer->close()V".equals(signature)
                || signature.startsWith("com/xingin/shield/http/ShieldLogger->")) {
            return;
        }
        System.err.println("[jni] callVoidMethodV unhandled: " + signature);
        super.callVoidMethodV(vm, dvmObject, signature, vaList);
    }

    @Override
    public boolean callBooleanMethodV(BaseVM vm, DvmObject<?> dvmObject, String signature, VaList vaList) {
        if ("android/content/SharedPreferences->contains(Ljava/lang/String;)Z".equals(signature)) {
            return prefs.containsKey(String.valueOf(vaList.getObjectArg(0).getValue()));
        }
        if ("android/content/SharedPreferences$Editor->commit()Z".equals(signature)) {
            return true;
        }
        if ("java/util/List->isEmpty()Z".equals(signature)) {
            return ((List<?>) dvmObject.getValue()).isEmpty();
        }
        System.err.println("[jni] callBooleanMethodV unhandled: " + signature);
        return super.callBooleanMethodV(vm, dvmObject, signature, vaList);
    }

    @Override
    public int callIntMethodV(BaseVM vm, DvmObject<?> dvmObject, String signature, VaList vaList) {
        if ("android/content/pm/Signature->hashCode()I".equals(signature)) {
            return (Integer) dvmObject.getValue();
        }
        if ("android/content/SharedPreferences->getInt(Ljava/lang/String;I)I".equals(signature)) {
            Object value = prefs.get(String.valueOf(vaList.getObjectArg(0).getValue()));
            return value instanceof Number ? ((Number) value).intValue() : vaList.getIntArg(1);
        }
        if ("okhttp3/Headers->size()I".equals(signature)) {
            return requestHeaders.size();
        }
        if ("okio/Buffer->read([B)I".equals(signature)) {
            BufferState state = (BufferState) dvmObject.getValue();
            ByteArray data = (ByteArray) vaList.getObjectArg(0);
            return state == null || data == null ? -1 : state.readInto(data.getValue());
        }
        if ("java/util/List->size()I".equals(signature)) {
            return ((List<?>) dvmObject.getValue()).size();
        }
        if ("okhttp3/Response->code()I".equals(signature)) {
            return responseCode;
        }
        if ("okhttp3/HttpUrl->port()I".equals(signature)) {
            return 443;
        }
        System.err.println("[jni] callIntMethodV unhandled: " + signature);
        return super.callIntMethodV(vm, dvmObject, signature, vaList);
    }

    @Override
    public long callLongMethodV(BaseVM vm, DvmObject<?> dvmObject, String signature, VaList vaList) {
        if ("android/content/SharedPreferences->getLong(Ljava/lang/String;J)J".equals(signature)) {
            Object value = prefs.get(String.valueOf(vaList.getObjectArg(0).getValue()));
            return value instanceof Number ? ((Number) value).longValue() : vaList.getLongArg(1);
        }
        if ("okhttp3/RequestBody->contentLength()J".equals(signature)) {
            return requestBodyBytes == null ? 0L : requestBodyBytes.length;
        }
        System.err.println("[jni] callLongMethodV unhandled: " + signature);
        return super.callLongMethodV(vm, dvmObject, signature, vaList);
    }

    @Override
    public DvmObject<?> getObjectField(BaseVM vm, DvmObject<?> dvmObject, String signature) {
        if ("android/content/pm/PackageInfo->signatures:[Landroid/content/pm/Signature;".equals(signature)) {
            return signaturesArray;
        }
        System.err.println("[jni] getObjectField unhandled: " + signature);
        return super.getObjectField(vm, dvmObject, signature);
    }

    @Override
    public DvmObject<?> newObjectV(BaseVM vm, DvmClass dvmClass, String signature, VaList vaList) {
        if ("java/io/File-><init>(Ljava/lang/String;)V".equals(signature)) {
            return dvmClass.newObject(String.valueOf(vaList.getObjectArg(0).getValue()));
        }
        if ("okio/Buffer-><init>()V".equals(signature)) {
            return dvmClass.newObject(new BufferState());
        }
        if ("java/lang/String-><init>([BLjava/nio/charset/Charset;)V".equals(signature)) {
            ByteArray bytes = (ByteArray) vaList.getObjectArg(0);
            return new StringObject(this.vm, new String(bytes.getValue(), StandardCharsets.UTF_8));
        }
        System.err.println("[jni] newObjectV unhandled: " + signature);
        return super.newObjectV(vm, dvmClass, signature, vaList);
    }

    // ===================== helpers =====================

    private URI parseRequestUri() {
        try {
            return new URI(requestUrl);
        } catch (Exception e) {
            throw new IllegalStateException("invalid requestUrl: " + requestUrl, e);
        }
    }

    private DvmObject<?> newListObject(List<?> values) {
        return vm.resolveClass("java/util/List").newObject(values);
    }

    private void writeRequestBodyToSink(DvmObject<?> sinkObject) {
        if (sinkObject == null || requestBodyBytes == null) {
            return;
        }
        Object value = sinkObject.getValue();
        if (value instanceof BufferState) {
            ((BufferState) value).write(requestBodyBytes);
        }
    }

    private String headerNameAt(int index) {
        return new ArrayList<>(requestHeaders.keySet()).get(index);
    }

    private String headerValueAt(int index) {
        return new ArrayList<>(requestHeaders.values()).get(index);
    }

    private static String getHeader(Map<String, String> headers, String name) {
        for (Map.Entry<String, String> entry : headers.entrySet()) {
            if (name.equalsIgnoreCase(entry.getKey())) {
                return entry.getValue();
            }
        }
        return null;
    }

    private static String defaultString(String s) {
        return s == null ? "" : s;
    }

    static final class BufferState {
        private final ByteArrayOutputStream out = new ByteArrayOutputStream();
        private int readOffset;

        void write(byte[] value) {
            if (value != null && value.length > 0) {
                out.write(value, 0, value.length);
            }
        }

        void writeString(String value) {
            if (value != null && !value.isEmpty()) {
                write(value.getBytes(StandardCharsets.UTF_8));
            }
        }

        byte[] snapshot() {
            return out.toByteArray();
        }

        int readInto(byte[] target) {
            if (target == null) {
                return 0;
            }
            byte[] value = snapshot();
            int remaining = value.length - readOffset;
            if (remaining <= 0) {
                return -1;
            }
            int copyLen = Math.min(target.length, remaining);
            System.arraycopy(value, readOffset, target, 0, copyLen);
            readOffset += copyLen;
            return copyLen;
        }

        BufferState copy() {
            BufferState copy = new BufferState();
            copy.write(snapshot());
            copy.readOffset = this.readOffset;
            return copy;
        }
    }
}
