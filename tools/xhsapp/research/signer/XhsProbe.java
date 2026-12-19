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

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.net.URI;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * unidbg harness for libxyass.so 8.84.5.5 (XhsHttpInterceptor instance API).
 * Research probe: calls initializeNative/initialize/intercept against fake
 * Chain.proceed responses and prints the headers the native code builds.
 */
public class XhsProbe extends AbstractJni {
    static final String PKG = "com.xingin.xhs";
    static final String APP_ROOT = "/data/user/0/" + PKG;
    static final String FILES_DIR = APP_ROOT + "/files";
    static final String CACHE_DIR = APP_ROOT + "/cache";
    static final int APP_ID = -319115519;

    final AndroidEmulator emulator;
    final VM vm;
    final DalvikModule dalvikModule;
    final DvmClass interceptorClass;

    final Map<String, Object> prefs = new LinkedHashMap<>();
    final Map<String, String> requestHeaders = new LinkedHashMap<>();
    final Map<String, String> builtRequestHeaders = new LinkedHashMap<>();
    final List<Map<String, String>> proceedRequests = new ArrayList<>();
    final List<int[]> proceedStatuses = new ArrayList<>();

    String requestUrl;
    String requestMethod = "GET";
    byte[] requestBodyBytes;
    String deviceId;
    int appId = APP_ID;

    // fake response queue for Chain.proceed
    final List<String[]> fakeResponses = new ArrayList<>(); // [code, headerName, headerValue, body]
    int proceedIndex = 0;
    String responseBodyText = "{}";
    int responseCode = 200;
    Map<String, String> responseHeaders = new LinkedHashMap<>();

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

    public XhsProbe(String soPath, String apkPath, String deviceId) {
        this.deviceId = deviceId;
        File apkFile = new File(apkPath);
        emulator = AndroidEmulatorBuilder.for64Bit().setProcessName(PKG).build();
        Memory memory = emulator.getMemory();
        memory.setLibraryResolver(new AndroidResolver(23));
        vm = apkFile.exists() ? emulator.createDalvikVM(apkFile) : emulator.createDalvikVM();
        vm.setVerbose(true);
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

        dalvikModule = vm.loadLibrary(new File(soPath), false);
        dalvikModule.callJNI_OnLoad(emulator);
        interceptorClass = vm.resolveClass("com/xingin/shield/http/XhsHttpInterceptor");
        installAbortHook();
        interceptorClass.callStaticJniMethod(emulator, "initializeNative()V");
        System.out.println("[probe] initializeNative done");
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
            System.out.println("[probe] xhook unavailable: " + t);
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

    void setRequest(String method, String url, Map<String, String> headers, byte[] body) {
        this.requestMethod = method;
        this.requestUrl = url;
        this.requestBodyBytes = body;
        requestHeaders.clear();
        requestHeaders.putAll(headers);
        builtRequestHeaders.clear();
        builtRequestHeaders.putAll(headers);
    }

    void addFakeResponse(int code, String headerName, String headerValue, String body) {
        fakeResponses.add(new String[]{String.valueOf(code), headerName, headerValue, body});
    }

    void seedPref(String key, Object value) {
        prefs.put(key, value);
    }

    long initialize(String token) {
        return interceptorClass.callStaticJniMethodLong(emulator, "initialize(Ljava/lang/String;)J", new StringObject(vm, token));
    }

    void intercept(long cPtr) {
        interceptorClass.callStaticJniMethodObject(emulator, "intercept(Lokhttp3/Interceptor$Chain;J)Lokhttp3/Response;", chainObject, cPtr);
    }

    public static void main(String[] args) throws Exception {
        String so = "E:/xhs_workspace/apk/lib/arm64-v8a/libxyass.so";
        String apk = "C:/Users/Administrator/Downloads/xiaohongshu-6.apk";
        XhsProbe probe = new XhsProbe(so, apk, "11111111-2222-4333-8444-555555555555");
        probe.setRequest("GET", "https://edith.xiaohongshu.com/api/sns/v1/note/imagefeed?note_id=65a000000000000000000001&page=1&num=1",
                new LinkedHashMap<String, String>() {{
                    put("User-Agent", "okhttp/3.14.9");
                    put("xy-platform-info", "platform=android&build=8845112&deviceId=11111111-2222-4333-8444-555555555555");
                }}, null);
        probe.addFakeResponse(406, "Xy-Ter-Str", "dGVzdC10ZXItc3Ry", "{\"success\":true,\"code\":0,\"data\":null}");
        probe.addFakeResponse(200, "Content-Type", "application/json", "{\"success\":false,\"code\":-100,\"msg\":\"登录已过期\"}");
        long ptr = probe.initialize("main");
        System.out.println("[probe] cPtr=" + ptr);
        probe.intercept(ptr);
        System.out.println("[probe] proceed calls=" + probe.proceedRequests.size());
        for (int i = 0; i < probe.proceedRequests.size(); i++) {
            System.out.println("[probe] proceed#" + i + " headers=" + probe.proceedRequests.get(i));
        }
        System.out.println("[probe] prefs after=" + probe.prefs);
        probe.emulator.close();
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
            // sLogger is optional; null disables java-side logging callbacks.
            return null;
        }
        if ("java/nio/charset/StandardCharsets->UTF_8:Ljava/nio/charset/Charset;".equals(signature)) {
            return charsetUtf8Object;
        }
        System.out.println("[jni] getStaticObjectField unhandled: " + signature);
        return super.getStaticObjectField(vm, dvmClass, signature);
    }

    @Override
    public int getStaticIntField(BaseVM vm, DvmClass dvmClass, String signature) {
        if ("com/xingin/shield/http/ContextHolder->sAppId:I".equals(signature)) {
            return appId;
        }
        System.out.println("[jni] getStaticIntField unhandled: " + signature);
        return super.getStaticIntField(vm, dvmClass, signature);
    }

    @Override
    public boolean getStaticBooleanField(BaseVM vm, DvmClass dvmClass, String signature) {
        if ("com/xingin/shield/http/ContextHolder->sJavaLogEnabled:Z".equals(signature)) {
            return false;
        }
        System.out.println("[jni] getStaticBooleanField unhandled: " + signature);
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
            return this.vm.resolveClass("java/nio/charset/Charset").newObject(java.nio.charset.Charset.forName(charset));
        }
        System.out.println("[jni] callStaticObjectMethodV unhandled: " + signature);
        return super.callStaticObjectMethodV(vm, dvmClass, signature, vaList);
    }

    @Override
    public long callStaticLongMethodV(BaseVM vm, DvmClass dvmClass, String signature, VaList vaList) {
        if ("java/lang/System->currentTimeMillis()J".equals(signature)) {
            return System.currentTimeMillis();
        }
        System.out.println("[jni] callStaticLongMethodV unhandled: " + signature);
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
        System.out.println("[jni] callStaticVoidMethodV unhandled: " + signature);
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
            proceedRequests.add(new LinkedHashMap<>(builtRequestHeaders));
            // pop fake response
            String[] fake = proceedIndex < fakeResponses.size() ? fakeResponses.get(proceedIndex) : new String[]{"200", "", "", "{}"};
            proceedIndex++;
            responseCode = Integer.parseInt(fake[0]);
            responseHeaders.clear();
            if (fake[1] != null && !fake[1].isEmpty()) {
                responseHeaders.put(fake[1], fake[2]);
            }
            responseBodyText = fake[3];
            System.out.println("[probe] proceed#" + (proceedIndex - 1) + " -> fake " + responseCode);
            return responseObject;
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
            return new StringObject(this.vm, responseBodyText);
        }
        if ("okhttp3/ResponseBody->bytes()[B".equals(signature)) {
            return new ByteArray(this.vm, responseBodyText.getBytes(StandardCharsets.UTF_8));
        }
        if ("okhttp3/RequestBody->contentType()Lokhttp3/MediaType;".equals(signature)) {
            String contentType = getHeader(requestHeaders, "Content-Type");
            if (contentType == null || contentType.isEmpty()) {
                return null;
            }
            return this.vm.resolveClass("okhttp3/MediaType").newObject(contentType);
        }
        System.out.println("[jni] callObjectMethodV unhandled: " + signature);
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
                || signature.startsWith("com/xingin/shield/http/ShieldLogger->")) {
            return;
        }
        System.out.println("[jni] callVoidMethodV unhandled: " + signature);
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
        System.out.println("[jni] callBooleanMethodV unhandled: " + signature);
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
        System.out.println("[jni] callIntMethodV unhandled: " + signature);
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
        System.out.println("[jni] callLongMethodV unhandled: " + signature);
        return super.callLongMethodV(vm, dvmObject, signature, vaList);
    }

    @Override
    public DvmObject<?> getObjectField(BaseVM vm, DvmObject<?> dvmObject, String signature) {
        if ("android/content/pm/PackageInfo->signatures:[Landroid/content/pm/Signature;".equals(signature)) {
            return signaturesArray;
        }
        System.out.println("[jni] getObjectField unhandled: " + signature);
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
        System.out.println("[jni] newObjectV unhandled: " + signature);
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
