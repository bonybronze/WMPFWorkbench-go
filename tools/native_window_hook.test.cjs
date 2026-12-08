'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

function makeMem(size) {
    const buf = Buffer.alloc(size);
    function makePtr(addr) {
        return {
            _addr: addr,
            isNull() { return addr === 0; },
            toString() { return '0x' + addr.toString(16); },
            toUInt32() { return addr >>> 0; },
            add(delta) { return makePtr(addr + Number(delta)); },
            readS8() { return buf.readInt8(addr); },
            readU8() { return buf.readUInt8(addr); },
            readU64() { return { toNumber() { return Number(buf.readBigUInt64LE(addr)); } }; },
            readPointer() { return makePtr(Number(buf.readBigUInt64LE(addr))); },
            readUtf8String(len) { return buf.slice(addr, addr + len).toString('utf8'); },
        };
    }
    function writeU64(offset, val) {
        buf.writeBigUInt64LE(BigInt(val), offset);
    }
    function writeSso(offset, str) {
        const raw = Buffer.from(str, 'utf8');
        assert.ok(raw.length <= 22);
        raw.copy(buf, offset);
        buf.writeUInt8(raw.length, offset + 23);
    }
    return { buf, makePtr, writeU64, writeSso };
}

test('emits window.bind via pure flue.dll NativeFunction resolution inside ShowAppletWindow', () => {
    const mem = makeMem(0x4000);
    const runtimeAddr = 0x100;
    const windowImplAddr = 0x500;
    const widgetAddr = 0x1000;
    const flagObjAddr = 0x1400;
    const nativeWidgetAddr = 0x1800;
    const vtableAddr = 0x1c00;
    const getNativeWinAddr = 0x2000;
    const auraWinAddr = 0x2400;

    mem.writeSso(runtimeAddr + 0x98, 'wx1644df8e4fe6f725');
    mem.writeSso(windowImplAddr + 0x408, 'wx1644df8e4fe6f725');
    mem.writeU64(windowImplAddr + 0x540, widgetAddr);
    mem.writeU64(widgetAddr + 0xD0, flagObjAddr);
    mem.buf.writeUInt8(0, flagObjAddr + 4);
    mem.writeU64(widgetAddr + 0xD8, nativeWidgetAddr);
    mem.writeU64(nativeWidgetAddr, vtableAddr);
    mem.writeU64(vtableAddr + 0x60, getNativeWinAddr);

    const baseAddr = 0x180000000;
    const hooks = new Map();
    const sent = [];

    const flueMod = {
        name: 'flue.dll',
        base: {
            toString() { return '0x' + baseAddr.toString(16); },
            add(delta) { return '0x' + (baseAddr + Number(delta)).toString(16); },
        },
    };

    const sandbox = {
        Process: {
            id: 4242,
            getCurrentThreadId() { return 777; },
            findModuleByName(name) {
                if (name.toLowerCase() === 'flue.dll') return flueMod;
                return null;
            },
            attachModuleObserver() {},
        },
        NativeFunction: function (addr) {
            const key = String(addr);
            if (key === '0x' + (baseAddr + 0x2a8efb0).toString(16)) {
                return (auraWin) => {
                    assert.equal(auraWin._addr, auraWinAddr);
                    return mem.makePtr(0x123456);
                };
            }
            if (key === '0x' + getNativeWinAddr.toString(16)) {
                return (nw) => {
                    assert.equal(nw._addr, nativeWidgetAddr);
                    return mem.makePtr(auraWinAddr);
                };
            }
            throw new Error('unexpected NativeFunction addr: ' + key);
        },
        Interceptor: {
            attach(addr, cb) { hooks.set(String(addr), cb); },
        },
        send(msg) { sent.push(msg); },
    };

    const source = fs.readFileSync(path.join(__dirname, 'native_window_hook.js'), 'utf8');
    vm.runInNewContext(source, sandbox);

    const showRuntimeHook = hooks.get('0x' + (baseAddr + 0x25a8e40).toString(16));
    const showImplHook = hooks.get('0x' + (baseAddr + 0x28c90d0).toString(16));
    assert.ok(showRuntimeHook && showImplHook, 'expected ShowAppletWindow and AppletWindowImpl::Show hooks');
    assert.equal(hooks.size, 2, 'must only attach to the 2 safe flue.dll hooks');

    const ctx1 = {};
    const ctx2 = {};
    showRuntimeHook.onEnter.call(ctx1, [mem.makePtr(runtimeAddr)]);
    showImplHook.onEnter.call(ctx2, [mem.makePtr(windowImplAddr)]);
    showImplHook.onLeave.call(ctx2);
    showRuntimeHook.onLeave.call(ctx1);

    const binds = sent.filter((m) => m.event === 'window.bind');
    assert.equal(binds.length, 1);
    assert.equal(binds[0].appid, 'wx1644df8e4fe6f725');
    assert.equal(binds[0].hwnd, '0x123456');
    assert.equal(binds[0].hwnd_dec, 0x123456);
    assert.equal(binds[0].source, 'flue');
});
