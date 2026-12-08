'use strict';
// Precise runtime <-> HWND binding for shared-host multi-applet window cloaking.
// Verified against flue.dll 5.10.7300.414:
//   - applet::AppletRuntime::ShowAppletWindow(bool, bool): RVA 0x25a8e40
//     rcx = AppletRuntime*, [rcx + 0x98] = libc++ 24-byte SSO appid.
//   - AppletWindowImpl::Show(): RVA 0x28c90d0
//     rcx = AppletWindowImpl*, [rcx + 0x408] = libc++ 24-byte SSO appid.
//     Synchronously invokes views::Widget::Init -> user32!CreateWindowExW on the
//     same UI thread before the first ShowWindow call.
// Emits:
//   {event: "window.bind",   appid, hwnd, hwnd_dec, runtime, window_impl, source}
//   {event: "window.unbind", appid, hwnd, hwnd_dec}
(function () {
const RVA_SHOW_APPLET_WINDOW = 0x25a8e40;
const RVA_APPLET_WINDOW_IMPL_SHOW = 0x28c90d0;
const WS_CHILD = 0x40000000;

const hookedModules = Object.create(null);
const pendingByTid = Object.create(null);
const hwndToAppid = Object.create(null);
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

function isMessageParent(hwndParent) {
    if (!hwndParent) return false;
    if (typeof hwndParent.isNull === 'function' && hwndParent.isNull()) return false;
    const s = String(hwndParent.toString()).toLowerCase();
    return s === '0xfffffffffffffffd' || s === '0xfffffffd' || s === '-3';
}

function hwndToDec(hwndPtr) {
    try {
        if (typeof hwndPtr.toUInt32 === 'function') {
            const hex = String(hwndPtr.toString()).toLowerCase();
            if (hex.indexOf('0x') === 0) {
                const n = parseInt(hex, 16);
                if (isFinite(n) && n > 0) return n;
            }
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
        if (stack[i] && stack[i].appid) return stack[i];
    }
    return null;
}

function installFlue(m) {
    const key = 'flue:' + m.base.toString();
    if (hookedModules[key]) return;
    hookedModules[key] = true;

    try {
        Interceptor.attach(m.base.add(RVA_SHOW_APPLET_WINDOW), {
            onEnter: function (a) {
                const tid = getTid();
                const runtime = a[0] ? a[0].toString() : '';
                const appid = readRuntimeAppid(a[0]);
                this._tid = tid;
                this._entry = {appid: appid, runtime: runtime, windowImpl: '', bound: false};
                pushPending(tid, this._entry);
            },
            onLeave: function () {
                const entry = popPending(this._tid) || this._entry;
                if (!entry || !entry.appid) return;
                if (!entry.bound && entry.runtime && runtimeToHwnd[entry.runtime]) {
                    const prev = runtimeToHwnd[entry.runtime];
                    hwndToAppid[prev.hex] = entry.appid;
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
                this._entry = {appid: appid, runtime: runtime, windowImpl: windowImpl, bound: false};
                pushPending(tid, this._entry);
            },
            onLeave: function () {
                const entry = popPending(this._tid) || this._entry;
                if (!entry) return;
                if (!entry.appid && entry.windowImpl) {
                    // AppletWindowImpl::Show populates [this+0x408] at entry; re-check if needed.
                }
                if (entry.bound && this._parent) {
                    this._parent.bound = true;
                }
                if (!entry.bound && entry.appid && entry.windowImpl && windowImplToHwnd[entry.windowImpl]) {
                    const prev = windowImplToHwnd[entry.windowImpl];
                    hwndToAppid[prev.hex] = entry.appid;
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

function installUser32(m) {
    const key = 'user32:' + m.base.toString();
    if (hookedModules[key]) return;
    hookedModules[key] = true;

    const createWin = typeof m.findExportByName === 'function' ? m.findExportByName('CreateWindowExW') : null;
    if (createWin) {
        try {
            Interceptor.attach(createWin, {
                onEnter: function (a) {
                    this._tid = getTid();
                    this._style = a[3] && typeof a[3].toUInt32 === 'function' ? a[3].toUInt32() : 0;
                    this._parent = a[8] || null;
                },
                onLeave: function (ret) {
                    if (!ret || (typeof ret.isNull === 'function' && ret.isNull())) return;
                    if ((this._style & WS_CHILD) !== 0) return;
                    if (isMessageParent(this._parent)) return;
                    const pending = activePending(this._tid);
                    if (!pending || !pending.appid) return;
                    const hex = ret.toString();
                    const dec = hwndToDec(ret);
                    pending.bound = true;
                    hwndToAppid[hex] = pending.appid;
                    const rec = {hex: hex, dec: dec, runtime: pending.runtime || '', windowImpl: pending.windowImpl || ''};
                    if (pending.runtime) runtimeToHwnd[pending.runtime] = rec;
                    if (pending.windowImpl) windowImplToHwnd[pending.windowImpl] = rec;
                    emit('window.bind', {
                        appid: pending.appid,
                        hwnd: hex,
                        hwnd_dec: dec,
                        runtime: pending.runtime || '',
                        window_impl: pending.windowImpl || '',
                        source: 'create',
                    });
                },
            });
        } catch (e) {
            emit('window_hook.error', {stage: 'CreateWindowExW', error: String(e)});
        }
    }

    const destroyWin = typeof m.findExportByName === 'function' ? m.findExportByName('DestroyWindow') : null;
    if (destroyWin) {
        try {
            Interceptor.attach(destroyWin, {
                onEnter: function (a) {
                    if (!a[0] || (typeof a[0].isNull === 'function' && a[0].isNull())) return;
                    const hex = a[0].toString();
                    const appid = hwndToAppid[hex];
                    if (!appid) return;
                    const dec = hwndToDec(a[0]);
                    delete hwndToAppid[hex];
                    Object.keys(runtimeToHwnd).forEach(function (k) {
                        if (runtimeToHwnd[k] && runtimeToHwnd[k].hex === hex) delete runtimeToHwnd[k];
                    });
                    Object.keys(windowImplToHwnd).forEach(function (k) {
                        if (windowImplToHwnd[k] && windowImplToHwnd[k].hex === hex) delete windowImplToHwnd[k];
                    });
                    emit('window.unbind', {appid: appid, hwnd: hex, hwnd_dec: dec});
                },
            });
        } catch (e) {
            emit('window_hook.error', {stage: 'DestroyWindow', error: String(e)});
        }
    }
}

function handleModule(m) {
    if (!m || !m.name) return;
    const name = String(m.name).toLowerCase();
    if (name === 'flue.dll') installFlue(m);
    else if (name === 'user32.dll') installUser32(m);
}

if (typeof Process !== 'undefined' && typeof Process.findModuleByName === 'function') {
    attempt(function () { const m = Process.findModuleByName('user32.dll'); if (m) handleModule(m); });
    attempt(function () { const m = Process.findModuleByName('flue.dll'); if (m) handleModule(m); });
}
if (typeof Process !== 'undefined' && typeof Process.attachModuleObserver === 'function') {
    Process.attachModuleObserver({onAdded: handleModule});
}
emit('window_hook.ready');
})();
