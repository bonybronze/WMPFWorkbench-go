'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const test = require('node:test');
const vm = require('node:vm');
const path = require('node:path');

const scriptPath = path.join(__dirname, 'activate_reused_runtime.js');
const script = fs.readFileSync(scriptPath, 'utf8');

function runActivation(info) {
    const memory = new Map();
    const callbacks = new Map();
    const runtime = { id: 'runtime' };
    const server = pointer('server');
    memory.set('server+8', runtime);
    memory.set('server+41', 0);

    function pointer(id, offset = 0) {
        return {
            id,
            offset,
            add(n) { return pointer(id, offset + n); },
            readPointer() { return memory.get(`${id}+${offset}`) || null; },
            readU8() { return memory.get(`${id}+${offset}`) || 0; },
            writeU8(value) { memory.set(`${id}+${offset}`, value); },
            isNull() { return false; },
            equals(other) { return other?.id === id && other?.offset === offset; },
            toString() { return `${id}+${offset}`; },
        };
    }

    const module = { name: 'flue.dll', base: pointer('base') };
    const context = {
        launchConfig: { appid: 'wx1644df8e4fe6f725' },
        runtimeInfo: () => info,
        Process: { attachModuleObserver: observer => observer.onAdded(module) },
        NativeFunction: function() { return () => {}; },
        Interceptor: {
            attach(address, value) { callbacks.set(address.offset, value); },
        },
        emit() {},
        Set,
        Object,
        Error,
    };

    vm.runInNewContext(script, context, { filename: scriptPath });
    callbacks.get(0x2bac420).onEnter([server]);
    return server.add(41).readU8();
}

function runReusedRuntimeActivation(info) {
    const memory = new Map();
    const callbacks = new Map();
    const events = [];
    const starts = [];
    function pointer(id, offset = 0) {
        return {
            id,
            offset,
            add(n) { return pointer(id, offset + n); },
            readPointer() { return memory.get(`${id}+${offset}`) || null; },
            readU8() { return memory.get(`${id}+${offset}`) || 0; },
            writeU8(value) { memory.set(`${id}+${offset}`, value); },
            isNull() { return false; },
            equals(other) { return other?.id === id && other?.offset === offset; },
            toString() { return `${id}+${offset}`; },
        };
    }

    const runtime = pointer('runtime');
    const server = pointer('server');
    const container = pointer('container');
    const tab = pointer('tab');
    const contents = pointer('contents');
    memory.set('runtime+1480', server);
    memory.set('runtime+1512', container);
    memory.set('server+8', runtime);
    memory.set('server+41', 0);
    memory.set('container+64', runtime);
    memory.set('container+88', tab);
    memory.set('tab+56', contents);

    const module = { name: 'flue.dll', base: pointer('base') };
    const context = {
        launchConfig: { appid: 'wx1644df8e4fe6f725' },
        runtimeInfo: () => info,
        Process: { attachModuleObserver: observer => observer.onAdded(module) },
        NativeFunction: function() { return (...args) => starts.push(args); },
        Interceptor: {
            attach(address, value) { callbacks.set(address.offset, value); },
        },
        emit(name, payload) { events.push({ name, payload }); },
        Set,
        Object,
        Error,
    };

    vm.runInNewContext(script, context, { filename: scriptPath });
    const construct = callbacks.get(0x25ac620);
    construct.onEnter([runtime]);
    construct.onLeave({ toUInt32: () => 1 });
    construct.onEnter([runtime]);
    construct.onLeave({ toUInt32: () => 1 });
    return { mode: server.add(41).readU8(), starts, events };
}

test('enables devtools for a real mini-program reached by in-app navigation', () => {
    assert.equal(runActivation({
        runtime: 'runtime',
        appid: 'wxacdc0917b2fdfe6e',
        version: 331,
        preload: 0,
    }), 1);
});

test('keeps devtools disabled for preload and incomplete runtimes', () => {
    for (const info of [
        { appid: 'wx1644df8e4fe6f725', version: 413, preload: 1 },
        { appid: 'wx1644df8e4fe6f725', version: 0, preload: 0 },
        { appid: 'other', version: 413, preload: 0 },
    ]) {
        assert.equal(runActivation(info), 0);
    }
});

test('starts devtools once for a real post-navigation runtime', () => {
    const result = runReusedRuntimeActivation({
        runtime: 'reused-runtime',
        appid: 'wxacdc0917b2fdfe6e',
        version: 331,
        preload: 0,
    });
    assert.equal(result.mode, 1);
    assert.equal(result.starts.length, 1);
    assert.equal(result.starts[0][0].id, 'server');
    assert.equal(result.starts[0][1].id, 'contents');
    assert.equal(result.events[0].name, 'debug.activate_reused');
    assert.equal(result.events[0].payload.appid, 'wxacdc0917b2fdfe6e');
});

test('overrides runtime+0x258 inline SSO URL with explicit IPv4 loopback for default and non-default targetPort', () => {
    for (const targetPort of [9421, 9422]) {
        const memory = new Map();
        const callbacks = new Map();
        const events = [];
        function pointer(id, offset = 0) {
            return {
                id,
                offset,
                add(n) { return pointer(id, offset + n); },
                readPointer() { return memory.get(`${id}+${offset}`) || pointer('null'); },
                readU8() { return memory.get(`${id}+${offset}`) || 0; },
                readS8() { return memory.get(`${id}+${offset}`) || 0; },
                writeU8(value) { memory.set(`${id}+${offset}`, value); },
                writeS8(value) { memory.set(`${id}+${offset}`, value); },
                writeUtf8String(value) { memory.set(`${id}+${offset}:utf8`, value); },
                isNull() { return false; },
                equals(other) { return other?.id === id && other?.offset === offset; },
                toString() { return `${id}+${offset}`; },
            };
        }
        const runtime = pointer('runtime');
        const server = pointer('server');
        memory.set('server+8', runtime);
        memory.set('server+16', pointer('client'));
        memory.set('server+32', pointer('agent'));
        memory.set('server+41', 0);
        memory.set(`runtime+${0x258 + 23}`, 0);

        const module = { name: 'flue.dll', base: pointer('base') };
        const context = {
            launchConfig: { appid: 'wx1644df8e4fe6f725', targetPort },
            runtimeInfo: () => ({ appid: 'wx1644df8e4fe6f725', version: 413, preload: 0 }),
            Process: { attachModuleObserver: observer => observer.onAdded(module) },
            NativeFunction: function() { return () => {}; },
            Interceptor: { attach(address, value) { callbacks.set(address.offset, value); } },
            emit(name, payload) { events.push({ name, payload }); },
            Set, Object, Error, Number,
        };
        vm.runInNewContext(script, context, { filename: scriptPath });
        const hook = callbacks.get(0x2bac420);
        const state = {};
        hook.onEnter.call(state, [server]);
        hook.onLeave.call(state);
        const expectedUrl = `ws://127.0.0.1:${targetPort}`;
        assert.equal(memory.get(`runtime+${0x258}:utf8`), expectedUrl);
        assert.equal(memory.get(`runtime+${0x258 + 23}`), expectedUrl.length);
        assert.equal(events.some(e => e.name === 'debug.set_target_url' && e.payload.port === targetPort && e.payload.url === expectedUrl), true);
        assert.equal(events.some(e => e.name === 'debug.enable_real' && e.payload.target_port === targetPort && e.payload.target_url === expectedUrl), true);
        assert.equal(events.some(e => e.name === 'debug.enable_real.return' && e.payload.client === 'client+0' && e.payload.agent === 'agent+0'), true);
    }
});

test('emits diagnostic event when runtime+0x258 is heap-allocated SSO', () => {
    const memory = new Map();
    const callbacks = new Map();
    const events = [];
    function pointer(id, offset = 0) {
        return {
            id,
            offset,
            add(n) { return pointer(id, offset + n); },
            readPointer() { return memory.get(`${id}+${offset}`) || null; },
            readU8() { return memory.get(`${id}+${offset}`) || 0; },
            readS8() { return memory.get(`${id}+${offset}`) || 0; },
            writeU8(value) { memory.set(`${id}+${offset}`, value); },
            writeS8(value) { memory.set(`${id}+${offset}`, value); },
            writeUtf8String(value) { memory.set(`${id}+${offset}:utf8`, value); },
            isNull() { return false; },
            equals(other) { return other?.id === id && other?.offset === offset; },
            toString() { return `${id}+${offset}`; },
        };
    }
    const runtime = pointer('runtime');
    const server = pointer('server');
    memory.set('server+8', runtime);
    memory.set('server+41', 0);
    memory.set(`runtime+${0x258 + 23}`, -128);

    const module = { name: 'flue.dll', base: pointer('base') };
    const context = {
        launchConfig: { appid: 'wx1644df8e4fe6f725', targetPort: 9421 },
        runtimeInfo: () => ({ appid: 'wx1644df8e4fe6f725', version: 413, preload: 0 }),
        Process: { attachModuleObserver: observer => observer.onAdded(module) },
        NativeFunction: function() { return () => {}; },
        Interceptor: { attach(address, value) { callbacks.set(address.offset, value); } },
        emit(name, payload) { events.push({ name, payload }); },
        Set, Object, Error, Number,
    };
    vm.runInNewContext(script, context, { filename: scriptPath });
    callbacks.get(0x2bac420).onEnter.call({}, [server]);
    assert.equal(memory.has(`runtime+${0x258}:utf8`), false);
    assert.equal(events.some(e => e.name === 'debug.set_target_url_skipped' && e.payload.reason === 'heap_sso'), true);
});

test('routes different appids to distinct target ports via launchConfig.portRoutesFile', () => {
    const memory = new Map();
    const callbacks = new Map();
    const events = [];
    let currentInfo = null;
    function pointer(id, offset = 0) {
        return {
            id,
            offset,
            add(n) { return pointer(id, offset + n); },
            readPointer() { return memory.get(`${id}+${offset}`) || pointer('null'); },
            readU8() { return memory.get(`${id}+${offset}`) || 0; },
            readS8() { return memory.get(`${id}+${offset}`) || 0; },
            writeU8(value) { memory.set(`${id}+${offset}`, value); },
            writeS8(value) { memory.set(`${id}+${offset}`, value); },
            writeUtf8String(value) { memory.set(`${id}+${offset}:utf8`, value); },
            isNull() { return false; },
            equals(other) { return other?.id === id && other?.offset === offset; },
            toString() { return `${id}+${offset}`; },
        };
    }
    const routesContent = JSON.stringify({
        wxaaaaaaaaaaaaaaaa: 9421,
        wxbbbbbbbbbbbbbbbb: 9422,
    });
    let closedCount = 0;
    function FakeFile(p, mode) {
        assert.equal(p, 'C:\\temp\\port-routes.json');
        assert.equal(mode, 'r');
        this.readText = () => routesContent;
        this.close = () => { closedCount++; };
    }
    const rtA = pointer('rtA'), srvA = pointer('srvA');
    const rtB = pointer('rtB'), srvB = pointer('srvB');
    const rtFallback = pointer('rtF'), srvF = pointer('srvF');
    memory.set('srvA+8', rtA); memory.set('srvA+41', 0); memory.set(`rtA+${0x258 + 23}`, 0);
    memory.set('srvB+8', rtB); memory.set('srvB+41', 0); memory.set(`rtB+${0x258 + 23}`, 0);
    memory.set('srvF+8', rtFallback); memory.set('srvF+41', 0); memory.set(`rtF+${0x258 + 23}`, 0);

    const module = { name: 'flue.dll', base: pointer('base') };
    const context = {
        launchConfig: { appid: 'wxaaaaaaaaaaaaaaaa', targetPort: 9429, portRoutesFile: 'C:\\temp\\port-routes.json' },
        File: FakeFile,
        JSON,
        runtimeInfo: () => currentInfo,
        Process: { attachModuleObserver: observer => observer.onAdded(module) },
        NativeFunction: function() { return () => {}; },
        Interceptor: { attach(address, value) { callbacks.set(address.offset, value); } },
        emit(name, payload) { events.push({ name, payload }); },
        Set, Object, Error, Number, String,
    };
    vm.runInNewContext(script, context, { filename: scriptPath });
    const hook = callbacks.get(0x2bac420);

    currentInfo = { appid: 'wxaaaaaaaaaaaaaaaa', version: 413, preload: 0 };
    hook.onEnter.call({}, [srvA]);
    currentInfo = { appid: 'wxbbbbbbbbbbbbbbbb', version: 413, preload: 0 };
    hook.onEnter.call({}, [srvB]);
    currentInfo = { appid: 'wxcccccccccccccccc', version: 413, preload: 0 };
    hook.onEnter.call({}, [srvF]);

    assert.equal(memory.get(`rtA+${0x258}:utf8`), 'ws://127.0.0.1:9421');
    assert.equal(memory.get(`rtB+${0x258}:utf8`), 'ws://127.0.0.1:9422');
    assert.equal(memory.get(`rtF+${0x258}:utf8`), 'ws://127.0.0.1:9429');
    assert.equal(closedCount, 3);
});

test('activates a subsequent warm-host mini-program allocated at a recycled runtime pointer address', () => {
    const memory = new Map();
    const callbacks = new Map();
    const events = [];
    const starts = [];
    let currentInfo = { appid: 'wxaaaaaaaaaaaaaaaa', version: 413, preload: 0 };
    function pointer(id, offset = 0) {
        return {
            id,
            offset,
            add(n) { return pointer(id, offset + n); },
            readPointer() { return memory.get(`${id}+${offset}`) || null; },
            readU8() { return memory.get(`${id}+${offset}`) || 0; },
            readS8() { return memory.get(`${id}+${offset}`) || 0; },
            writeU8(value) { memory.set(`${id}+${offset}`, value); },
            writeS8(value) { memory.set(`${id}+${offset}`, value); },
            writeUtf8String(value) { memory.set(`${id}+${offset}:utf8`, value); },
            isNull() { return false; },
            equals(other) { return other?.id === id && other?.offset === offset; },
            toString() { return `${id}+${offset}`; },
        };
    }

    const runtime = pointer('runtime-slot');
    const server1 = pointer('server1');
    const server2 = pointer('server2');
    const container = pointer('container');
    const tab = pointer('tab');
    const contents = pointer('contents');
    memory.set('runtime-slot+1480', server1);
    memory.set('runtime-slot+1512', container);
    memory.set('server1+8', runtime);
    memory.set('server1+41', 0);
    memory.set('container+64', runtime);
    memory.set('container+88', tab);
    memory.set('tab+56', contents);

    const module = { name: 'flue.dll', base: pointer('base') };
    const context = {
        launchConfig: { appid: 'wxaaaaaaaaaaaaaaaa', targetPort: 9421 },
        runtimeInfo: () => currentInfo,
        Process: { attachModuleObserver: observer => observer.onAdded(module) },
        NativeFunction: function() { return (...args) => starts.push(args); },
        Interceptor: { attach(address, value) { callbacks.set(address.offset, value); } },
        emit(name, payload) { events.push({ name, payload }); },
        Set, Object, Error, Number, String,
    };

    vm.runInNewContext(script, context, { filename: scriptPath });
    const reuseHook = callbacks.get(0x25ac620);

    // First mini-program activates once (duplicate callback deduplicated).
    reuseHook.onEnter([runtime]);
    reuseHook.onLeave({ toUInt32: () => 1 });
    reuseHook.onEnter([runtime]);
    reuseHook.onLeave({ toUInt32: () => 1 });
    assert.equal(starts.length, 1);

    // Applet 1 closes; heap recycles the exact same runtime pointer address for Applet 2.
    currentInfo = { appid: 'wxbbbbbbbbbbbbbbbb', version: 414, preload: 0 };
    memory.set('runtime-slot+1480', server2);
    memory.set('server2+8', runtime);
    memory.set('server2+41', 0);

    reuseHook.onEnter([runtime]);
    reuseHook.onLeave({ toUInt32: () => 1 });
    assert.equal(starts.length, 2);
    assert.equal(starts[1][0].id, 'server2');
    assert.equal(events.filter(e => e.name === 'debug.activate_reused').length, 2);
});
