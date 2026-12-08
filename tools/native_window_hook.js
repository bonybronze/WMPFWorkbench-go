'use strict';
// Precise runtime <-> HWND binding for shared-host multi-applet window cloaking.
// Pure flue.dll hooks on AppletRuntime::ShowAppletWindow (0x25a8e40) and
// AppletWindowImpl::Show (0x28c90d0) — both have standard multi-register push
// prologues and never touch hot Chromium/Win32k startup paths.
// Resolves HWND directly from AppletWindowImpl -> Widget (+0x540) ->
// NativeWidget (+0xD8) -> GetNativeWindow (vtable +0x60) ->
// views::HWNDForNativeWindow (0x2a8efb0) via NativeFunction.
// Emits:
//   {event: "window.bind", appid, hwnd, hwnd_dec, runtime, window_impl, source}
(function () {
const RVA_SHOW_APPLET_WINDOW = 0x25a8e40;
const RVA_APPLET_WINDOW_IMPL_SHOW = 0x28c90d0;
const RVA_HWND_FOR_NATIVE_WINDOW = 0x2a8efb0;

const hookedModules = Object.create(null);
const pendingByTid = Object.create(null);
const runtimeToHwnd = Object.create(null);
const windowImplToHwnd = Object.create(null);

function emit(event, data) {
    send(Object.assign({
        event: event,
        pid: Process.id,
        tid: typeof Process.getCurrentThreadId === 'function' ? Process.getCurrentThreadId() : 0,
    }, data || {}));
}

function attempt(fn) {
    try { return fn(); } catch (_) { return null; }
}

function readSsoAppid(p) {
    return attempt(function () {
        if (!p || (typeof p.isNull === 'function' && p.isNull())) return '';
        const mark = p.add(23).readS8();
        const len = mark < 0 ? p.add(8).readU64().toNumber() : mark;
        if (len !== 18) return '';
        const value = (mark < 0 ? p.readPointer() : p).readUtf8String(len);
        return /^wx[0-9a-f]{16}$/.test(value) ? value : '';
    }) || '';
}

function readRuntimeAppid(runtimePtr) {
    if (!runtimePtr || (typeof runtimePtr.isNull === 'function' && runtimePtr.isNull())) return '';
    return readSsoAppid(runtimePtr.add(0x98));
}

function hwndToDec(hwndPtr) {
    try {
        const hex = String(hwndPtr.toString()).toLowerCase();
        if (hex.indexOf('0x') === 0) {
            const n = parseInt(hex, 16);
            if (isFinite(n) && n > 0) return n;
        }
        if (typeof hwndPtr.toUInt32 === 'function') {
            return hwndPtr.toUInt32();
        }
    } catch (_) {}
    return 0;
}

function getTid() {
    try {
        if (typeof Process !== 'undefined' && typeof Process.getCurrentThreadId === 'function') {
            return String(Process.getCurrentThreadId());
        }
    } catch (_) {}
    return '0';
}

function pushPending(tid, entry) {
    if (!pendingByTid[tid]) pendingByTid[tid] = [];
    pendingByTid[tid].push(entry);
}

function popPending(tid) {
    const stack = pendingByTid[tid];
    if (!stack || !stack.length) return null;
    const item = stack.pop();
    if (!stack.length) delete pendingByTid[tid];
    return item;
}

function activePending(tid) {
    const stack = pendingByTid[tid];
    if (!stack || !stack.length) return null;
    for (let i = stack.length - 1; i >= 0; i--) {
        if (stack[i]) return stack[i];
    }
    return null;
}

function resolveHwndFromWindowImpl(windowImplPtr, hwndForNativeWindow) {
    return attempt(function () {
        if (!windowImplPtr || windowImplPtr.isNull() || !hwndForNativeWindow) return null;
        const widget = windowImplPtr.add(0x540).readPointer();
        if (!widget || widget.isNull()) return null;
        const flagObj = widget.add(0xD0).readPointer();
        if (!flagObj || flagObj.isNull()) return null;
        if (flagObj.add(4).readU8() !== 0) return null;
        const nativeWidget = widget.add(0xD8).readPointer();
        if (!nativeWidget || nativeWidget.isNull()) return null;
        const vtable = nativeWidget.readPointer();
        if (!vtable || vtable.isNull()) return null;
        const getNativeWindowAddr = vtable.add(0x60).readPointer();
        if (!getNativeWindowAddr || getNativeWindowAddr.isNull()) return null;
        const getNativeWindow = new NativeFunction(getNativeWindowAddr, 'pointer', ['pointer']);
        const auraWindow = getNativeWindow(nativeWidget);
        if (!auraWindow || auraWindow.isNull()) return null;
        const hwnd = hwndForNativeWindow(auraWindow);
        if (!hwnd || hwnd.isNull()) return null;
        return hwnd;
    });
}

function recordAndEmitBind(entry, hwndPtr, source) {
    if (!entry || !entry.appid || !hwndPtr) return;
    if (typeof hwndPtr.isNull === 'function' && hwndPtr.isNull()) return;
    const dec = hwndToDec(hwndPtr);
    if (!dec) return;
    const hex = hwndPtr.toString();
    entry.bound = true;
    const rec = {
        hex: hex,
        dec: dec,
        runtime: entry.runtime || '',
        windowImpl: entry.windowImpl || '',
    };
    if (entry.runtime) runtimeToHwnd[entry.runtime] = rec;
    if (entry.windowImpl) windowImplToHwnd[entry.windowImpl] = rec;
    emit('window.bind', {
        appid: entry.appid,
        hwnd: hex,
        hwnd_dec: dec,
        runtime: entry.runtime || '',
        window_impl: entry.windowImpl || '',
        source: source,
    });
}

function installFlue(m) {
    const key = 'flue:' + m.base.toString();
    if (hookedModules[key]) return;
    hookedModules[key] = true;

    const hwndForNativeWindow = typeof NativeFunction === 'function'
        ? attempt(function () { return new NativeFunction(m.base.add(RVA_HWND_FOR_NATIVE_WINDOW), 'pointer', ['pointer']); })
        : null;

    try {
        Interceptor.attach(m.base.add(RVA_SHOW_APPLET_WINDOW), {
            onEnter: function (a) {
                const tid = getTid();
                const runtime = a[0] ? a[0].toString() : '';
                const appid = readRuntimeAppid(a[0]);
                this._tid = tid;
                this._entry = {
                    appid: appid,
                    runtime: runtime,
                    runtimePtr: a[0] || null,
                    windowImpl: '',
                    windowImplPtr: null,
                    bound: false,
                };
                pushPending(tid, this._entry);
            },
            onLeave: function () {
                const entry = popPending(this._tid) || this._entry;
                if (!entry) return;
                if (!entry.appid && entry.runtimePtr) {
                    entry.appid = readRuntimeAppid(entry.runtimePtr);
                }
                if (!entry.appid) return;
                if (!entry.bound && entry.runtime && runtimeToHwnd[entry.runtime]) {
                    const prev = runtimeToHwnd[entry.runtime];
                    emit('window.bind', {
                        appid: entry.appid,
                        hwnd: prev.hex,
                        hwnd_dec: prev.dec,
                        runtime: entry.runtime,
                        window_impl: prev.windowImpl || '',
                        source: 'reuse',
                    });
                }
            },
        });
    } catch (e) {
        emit('window_hook.error', {stage: 'ShowAppletWindow', error: String(e)});
    }

    try {
        Interceptor.attach(m.base.add(RVA_APPLET_WINDOW_IMPL_SHOW), {
            onEnter: function (a) {
                const tid = getTid();
                const windowImpl = a[0] ? a[0].toString() : '';
                let appid = readSsoAppid(a[0] ? a[0].add(0x408) : null);
                const parent = activePending(tid);
                const runtime = parent ? parent.runtime : '';
                if (!appid && parent) appid = parent.appid;
                this._tid = tid;
                this._parent = parent;
                this._entry = {
                    appid: appid,
                    runtime: runtime,
                    runtimePtr: parent ? parent.runtimePtr : null,
                    windowImpl: windowImpl,
                    windowImplPtr: a[0] || null,
                    bound: false,
                };
                pushPending(tid, this._entry);
            },
            onLeave: function () {
                const entry = popPending(this._tid) || this._entry;
                if (!entry) return;
                if (!entry.appid && entry.windowImplPtr) {
                    entry.appid = readSsoAppid(entry.windowImplPtr.add(0x408));
                }
                if (!entry.appid && entry.runtimePtr) {
                    entry.appid = readRuntimeAppid(entry.runtimePtr);
                }
                const hwnd = resolveHwndFromWindowImpl(entry.windowImplPtr, hwndForNativeWindow);
                if (hwnd) {
                    recordAndEmitBind(entry, hwnd, 'flue');
                    if (this._parent) this._parent.bound = true;
                    return;
                }
                if (!entry.bound && entry.appid && entry.windowImpl && windowImplToHwnd[entry.windowImpl]) {
                    const prev = windowImplToHwnd[entry.windowImpl];
                    if (this._parent) this._parent.bound = true;
                    emit('window.bind', {
                        appid: entry.appid,
                        hwnd: prev.hex,
                        hwnd_dec: prev.dec,
                        runtime: entry.runtime || prev.runtime || '',
                        window_impl: entry.windowImpl,
                        source: 'reuse',
                    });
                }
            },
        });
    } catch (e) {
        emit('window_hook.error', {stage: 'AppletWindowImplShow', error: String(e)});
    }

    emit('window_hook.installed', {base: m.base.toString()});
}

function handleModule(m) {
    if (!m || !m.name) return;
    if (String(m.name).toLowerCase() === 'flue.dll') installFlue(m);
}

if (typeof Process !== 'undefined' && typeof Process.findModuleByName === 'function') {
    attempt(function () { const m = Process.findModuleByName('flue.dll'); if (m) handleModule(m); });
}
if (typeof Process !== 'undefined' && typeof Process.attachModuleObserver === 'function') {
    Process.attachModuleObserver({onAdded: handleModule});
}
emit('window_hook.ready');
})();
