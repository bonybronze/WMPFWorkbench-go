'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const test = require('node:test');
const vm = require('node:vm');
const path = require('node:path');

const scriptPath = path.join(__dirname, 'native_window_hook.js');
const script = fs.readFileSync(scriptPath, 'utf8');

function setupHarness() {
    const callbacks = new Map();
    const sent = [];
    const memory = new Map();

    function pointer(id, offset = 0, rawHex = null) {
        return {
            id,
            offset,
            add(n) { return pointer(id, offset + n); },
            readS8() { return memory.get(`${id}+${offset}:s8`) ?? 0; },
            readUtf8String(len) { return String(memory.get(`${id}+${offset}:utf8`) || '').slice(0, len); },
            readPointer() { return memory.get(`${id}+${offset}:ptr`) || null; },
            toUInt32() { return rawHex ? parseInt(rawHex, 16) >>> 0 : (offset >>> 0); },
            isNull() { return rawHex === '0x0'; },
            toString() { return rawHex || `${id}+${offset}`; },
        };
    }

    const flueMod = { name: 'flue.dll', base: pointer('flue') };
    const user32Mod = {
        name: 'user32.dll',
        base: pointer('user32'),
        findExportByName(name) {
            if (name === 'CreateWindowExW') return pointer('user32', 0x100);
            if (name === 'DestroyWindow') return pointer('user32', 0x200);
            return null;
        },
    };

    let currentTid = 1001;
    const context = {
        Process: {
            id: 4242,
            getCurrentThreadId: () => currentTid,
            findModuleByName(name) {
                if (name === 'user32.dll') return user32Mod;
                if (name === 'flue.dll') return flueMod;
                return null;
            },
            attachModuleObserver() {},
        },
        Interceptor: {
            attach(addr, cb) { callbacks.set(`${addr.id}+0x${addr.offset.toString(16)}`, cb); },
        },
        send(payload) { sent.push(payload); },
        Object, String, Number, parseInt, isFinite,
    };

    vm.runInNewContext(script, context, { filename: scriptPath });
    return {
        callbacks,
        sent,
        memory,
        pointer,
        setTid(t) { currentTid = t; },
    };
}

test('emits window.bind with exact appid and hwnd on CreateWindowExW inside ShowAppletWindow', () => {
    const h = setupHarness();
    const rt = h.pointer('rtA');
    h.memory.set(`rtA+${0x98 + 23}:s8`, 18);
    h.memory.set(`rtA+${0x98}:utf8`, 'wxaaaaaaaaaaaaaaaa');

    const showFn = h.callbacks.get('flue+0x25a8e40');
    const createFn = h.callbacks.get('user32+0x100');
    const destroyFn = h.callbacks.get('user32+0x200');
    assert.ok(showFn && createFn && destroyFn);

    const showCtx = {};
    showFn.onEnter.call(showCtx, [rt]);

    // Child window (WS_CHILD) must be ignored
    const childCtx = {};
    createFn.onEnter.call(childCtx, [0, 0, 0, { toUInt32: () => 0x40000000 }, 0, 0, 0, 0, h.pointer('null', 0, '0x0')]);
    createFn.onLeave.call(childCtx, h.pointer('hwndChild', 0, '0x1111'));

    // Message-only window (HWND_MESSAGE = -3) must be ignored
    const msgCtx = {};
    createFn.onEnter.call(msgCtx, [0, 0, 0, { toUInt32: () => 0 }, 0, 0, 0, 0, h.pointer('msg', 0, '0xfffffffffffffffd')]);
    createFn.onLeave.call(msgCtx, h.pointer('hwndMsg', 0, '0x2222'));

    // Top-level applet window must bind!
    const topCtx = {};
    const hwndTop = h.pointer('hwndTop', 0, '0x1c1234');
    createFn.onEnter.call(topCtx, [0, 0, 0, { toUInt32: () => 0x10cf0000 }, 0, 0, 0, 0, h.pointer('null', 0, '0x0')]);
    createFn.onLeave.call(topCtx, hwndTop);

    showFn.onLeave.call(showCtx);

    const binds = h.sent.filter(e => e.event === 'window.bind');
    assert.equal(binds.length, 1);
    assert.equal(binds[0].appid, 'wxaaaaaaaaaaaaaaaa');
    assert.equal(binds[0].hwnd, '0x1c1234');
    assert.equal(binds[0].hwnd_dec, 0x1c1234);
    assert.equal(binds[0].source, 'create');

    // Re-showing the same runtime without CreateWindowExW re-emits window.bind (reuse)
    const showCtx2 = {};
    showFn.onEnter.call(showCtx2, [rt]);
    showFn.onLeave.call(showCtx2);
    const bindsAfterReuse = h.sent.filter(e => e.event === 'window.bind');
    assert.equal(bindsAfterReuse.length, 2);
    assert.equal(bindsAfterReuse[1].source, 'reuse');
    assert.equal(bindsAfterReuse[1].hwnd_dec, 0x1c1234);

    // DestroyWindow emits window.unbind
    destroyFn.onEnter.call({}, [hwndTop]);
    const unbinds = h.sent.filter(e => e.event === 'window.unbind');
    assert.equal(unbinds.length, 1);
    assert.equal(unbinds[0].appid, 'wxaaaaaaaaaaaaaaaa');
    assert.equal(unbinds[0].hwnd_dec, 0x1c1234);
});
