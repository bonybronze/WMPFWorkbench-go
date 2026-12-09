'use strict';
// Experiment: start the native devtools server AFTER a preload becomes real.
// No version/scene/login/main-frame edits; no process-wide once guard.
function resolveTargetPort(appid) {
    if (typeof launchConfig !== 'object' || !launchConfig) return 0;
    const routesFile = launchConfig.portRoutesFile ? String(launchConfig.portRoutesFile).trim() : '';
    if (routesFile && appid && typeof File === 'function') {
        let f = null;
        try {
            f = new File(routesFile, 'r');
            if (typeof f.readText === 'function') {
                const raw = String(f.readText() || '').trim();
                if (raw) {
                    const routes = JSON.parse(raw);
                    if (routes && typeof routes === 'object') {
                        const mapped = Number(routes[appid] || 0);
                        if (Number.isInteger(mapped) && mapped >= 1 && mapped <= 65535) {
                            return mapped;
                        }
                    }
                }
            }
        } catch (_) {
        } finally {
            if (f) { try { f.close(); } catch (_) {} }
        }
    }
    const fallback = Number(launchConfig.targetPort || 0);
    return (Number.isInteger(fallback) && fallback >= 1 && fallback <= 65535) ? fallback : 0;
}
function applyTargetUrl(runtime, appid) {
    const port = resolveTargetPort(appid);
    if (!port) return {port: 0, url: ''};
    if (!runtime || typeof runtime.add !== 'function' ||
        (typeof runtime.isNull === 'function' && runtime.isNull())) return {port: 0, url: ''};
    // Use explicit IPv4 loopback (even for port 9421) so flue.dll always dials
    // the exact 127.0.0.1:<port> listener owned by bridge.Server instead of
    // resolving "localhost" to IPv6 ::1 on Windows. Max length is 20 bytes
    // ("ws://127.0.0.1:65535"), which fits in libc++ 24-byte inline SSO (<=22).
    const url = 'ws://127.0.0.1:' + port;
    if (url.length > 22) {
        emit('debug.set_target_url_skipped', {reason: 'url_too_long', port: port, url: url, appid: appid || '', runtime: runtime.toString()});
        return {port: port, url: ''};
    }
    // flue.dll 5.10.7300.414 devtools.Start (0x2bac420) copies the std::string
    // at runtime+0x258 (libc++ 24-byte SSO) and only falls back to
    // "ws://localhost:9421" when empty. Only overwrite inline SSO (mark >= 0).
    const str = runtime.add(0x258);
    const mark = str.add(23).readS8();
    if (mark < 0) {
        emit('debug.set_target_url_skipped', {reason: 'heap_sso', port: port, mark: mark, appid: appid || '', runtime: runtime.toString()});
        return {port: port, url: ''};
    }
    str.writeUtf8String(url);
    str.add(23).writeS8(url.length);
    emit('debug.set_target_url', {port: port, url: url, appid: appid || '', runtime: runtime.toString()});
    return {port: port, url: url};
}
Process.attachModuleObserver({onAdded(m) {
    if (m.name.toLowerCase() !== 'flue.dll') return;
    const started = new Set();
    const start = new NativeFunction(m.base.add(0x2bac420), 'void', ['pointer', 'pointer']);
    // A fresh runtime can also be constructed without preload reuse.
    Interceptor.attach(m.base.add(0x2bac420), {
        onEnter(a) {
            this.enabledReal = false;
            try {
                const server = a[0];
                const runtime = server.add(8).readPointer();
                const info = runtimeInfo(runtime);
                if (info.preload === 0 && info.version && /^wx[0-9a-f]{16}$/.test(info.appid)) {
                    const routed = applyTargetUrl(runtime, info.appid);
                    const oldMode = server.add(41).readU8();
                    server.add(41).writeU8(1);
                    this.enabledReal = true;
                    this.server = server;
                    this.runtime = runtime;
                    emit('debug.enable_real', Object.assign(info, {
                        server: server.toString(),
                        old_mode: oldMode,
                        target_port: routed.port,
                        target_url: routed.url,
                    }));
                }
            } catch(e) { emit('debug.activate_error', {error:String(e)}); }
        },
        onLeave() {
            if (!this.enabledReal || !this.server) return;
            try {
                emit('debug.enable_real.return', {
                    runtime: this.runtime ? this.runtime.toString() : '',
                    server: this.server.toString(),
                    client: this.server.add(16).readPointer().toString(),
                    agent: this.server.add(32).readPointer().toString(),
                });
            } catch (e) { emit('debug.activate_error', {error: String(e), stage: 'enable_real_leave'}); }
        },
    });
    Interceptor.attach(m.base.add(0x25ac620), {
        onEnter(a) { this.runtime = a[0]; },
        onLeave(ret) {
            try {
                const r = this.runtime;
                const info = runtimeInfo(r);
                if (!(ret.toUInt32() & 255) || info.preload !== 0 || !info.version ||
                    !/^wx[0-9a-f]{16}$/.test(info.appid)) return;
                const container = r.add(1512).readPointer();
                if (container.isNull() || !container.add(64).readPointer().equals(r))
                    throw new Error('Runtime/container identity mismatch');
                const tab = container.add(88).readPointer();
                if (tab.isNull()) throw new Error('Runtime/tab pointer is null');
                const contents = tab.add(56).readPointer();
                const server = r.add(1480).readPointer();
                if (contents.isNull() || server.isNull() || !server.add(8).readPointer().equals(r))
                    throw new Error('Runtime/server identity mismatch');
                const oldMode = server.add(41).readU8();
                const activationKey = r.toString() + '|' + server.toString() + '|' + info.appid;
                // Deduplicate repeated callbacks on the same active runtime while
                // allowing warm-host reuse when PartitionAlloc recycles a freed
                // runtime pointer address for a subsequent mini-program.
                if (oldMode === 1 && started.has(activationKey)) return;
                const routed = applyTargetUrl(r, info.appid);
                server.add(41).writeU8(1);
                started.add(activationKey);
                emit('debug.activate_reused', Object.assign(info, {server:server.toString(),
                    container:container.toString(), contents:contents.toString(), old_mode:oldMode,
                    target_port: routed.port, target_url: routed.url}));
                start(server, contents);
                emit('debug.activate_reused.return', {runtime:r.toString(),
                    client:server.add(16).readPointer().toString(), agent:server.add(32).readPointer().toString()});
            } catch (e) { emit('debug.activate_error', {error:String(e)}); }
        }
    });
}});
