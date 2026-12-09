package core

// automationScripts holds pure-JS probes injected into appContext and active
// page-frame iframes. Every probe stores state strictly on its own window so
// concurrent mini-programs never share mutable JS state.

const automationDialogInstallJS = `(() => {
  const f = document.querySelector('iframe[name=appContext]');
  const w = (f && f.contentWindow) || window;
  const bridge = (w && w.WeixinJSBridge && typeof w.WeixinJSBridge.invoke === 'function')
    ? w.WeixinJSBridge
    : ((window.WeixinJSBridge && typeof window.WeixinJSBridge.invoke === 'function') ? window.WeixinJSBridge : null);
  if (!w || (!w.wx && !bridge)) return { ok: false, error: 'appContext wx/bridge missing' };
  const st = w.__wmpfAutoDialog || (w.__wmpfAutoDialog = {
    installed: false,
    bridgeHooked: false,
    seq: 0,
    policy: { modal: 'observe', action_sheet: 'observe', authorize: 'observe', privacy: 'observe', navigate_mini_program: 'observe' },
    events: []
  });
  const push = (type, detail) => {
    st.seq++;
    st.events.push(Object.assign({ seq: st.seq, type: type, at_ms: Date.now() }, detail || {}));
    if (st.events.length > 100) st.events.splice(0, st.events.length - 100);
  };
  if (!st.installed) {
    st.installed = true;
    // Hook at WeixinJSBridge.invoke so framework-cached wrappers (uni.showModal, Taro,
    // closed-over wx.showModal references, and internal modals) are all captured & controlled.
    if (bridge && !bridge.__wmpfAutoDialogWrapped) {
      const origInvoke = bridge.invoke.bind(bridge);
      bridge.__wmpfAutoDialogWrapped = true;
      st.bridgeHooked = true;
      bridge.invoke = function(api, args, cb) {
        const a = args && typeof args === 'object' ? args : {};
        if (api === 'showToast') {
          push('toast', { title: a.title || '', icon: a.icon || '', via: 'bridge' });
          return origInvoke(api, args, cb);
        }
        if (api === 'showModal') {
          const pol = st.policy.modal || 'observe';
          push('modal', { title: a.title || '', content: a.content || '', policy: pol, via: 'bridge' });
          if (pol === 'confirm' || pol === 'cancel') {
            const res = { confirm: pol === 'confirm', cancel: pol === 'cancel', errMsg: 'showModal:ok' };
            setTimeout(() => { try { if (typeof cb === 'function') cb(res); } catch (e) {} }, 10);
            return;
          }
          return origInvoke(api, args, cb);
        }
        if (api === 'showActionSheet') {
          const items = Array.isArray(a.itemList) ? a.itemList : [];
          const pol = st.policy.action_sheet || 'observe';
          push('action_sheet', { items: items, policy: pol, via: 'bridge' });
          if (pol === 'cancel') {
            const err = { errMsg: 'showActionSheet:fail cancel' };
            setTimeout(() => { try { if (typeof cb === 'function') cb(err); } catch (e) {} }, 10);
            return;
          }
          if (pol.indexOf('index:') === 0) {
            const idx = parseInt(pol.slice(6), 10) || 0;
            const res = { tapIndex: idx, errMsg: 'showActionSheet:ok' };
            setTimeout(() => { try { if (typeof cb === 'function') cb(res); } catch (e) {} }, 10);
            return;
          }
          return origInvoke(api, args, cb);
        }
        if (api === 'authorize') {
          const scope = a.scope || '';
          const pol = st.policy.authorize || 'observe';
          push('authorize', { scope: scope, policy: pol, via: 'bridge' });
          if (pol === 'allow') {
            const res = { errMsg: 'authorize:ok' };
            setTimeout(() => { try { if (typeof cb === 'function') cb(res); } catch (e) {} }, 10);
            return;
          }
          if (pol === 'deny') {
            const err = { errMsg: 'authorize:fail auth deny' };
            setTimeout(() => { try { if (typeof cb === 'function') cb(err); } catch (e) {} }, 10);
            return;
          }
          return origInvoke(api, args, cb);
        }
        if (api === 'navigateToMiniProgram' || api === 'openWeApp') {
          const toAppId = a.appId || a.app_id || '';
          const toPath = a.path || '';
          const pol = st.policy.navigate_mini_program || 'observe';
          push('navigate_mini_program', {
            appId: toAppId,
            path: toPath,
            title: '即将打开小程序 ' + toAppId,
            policy: pol,
            native_confirm_expected: pol !== 'cancel',
            via: 'bridge'
          });
          if (pol === 'cancel') {
            const err = { errMsg: 'navigateToMiniProgram:fail cancel' };
            setTimeout(() => { try { if (typeof cb === 'function') cb(err); } catch (e) {} }, 10);
            return;
          }
          return origInvoke(api, args, cb);
        }
        return origInvoke(api, args, cb);
      };
    }

    const wx = w.wx;
    // Fallback to wx.* wrappers only when WeixinJSBridge.invoke was unavailable.
    if (wx && !st.bridgeHooked) {
      if (typeof wx.showToast === 'function') {
        const orig = wx.showToast.bind(wx);
        wx.showToast = function(opts) {
          push('toast', { title: (opts && opts.title) || '', icon: (opts && opts.icon) || '' });
          return orig(opts);
        };
      }
      if (typeof wx.showModal === 'function') {
        const orig = wx.showModal.bind(wx);
        wx.showModal = function(opts) {
          const title = (opts && opts.title) || '';
          const content = (opts && opts.content) || '';
          const pol = st.policy.modal || 'observe';
          push('modal', { title: title, content: content, policy: pol });
          if (pol === 'confirm' || pol === 'cancel') {
            const res = { confirm: pol === 'confirm', cancel: pol === 'cancel', errMsg: 'showModal:ok' };
            setTimeout(() => {
              try { if (opts && typeof opts.success === 'function') opts.success(res); } catch (e) {}
              try { if (opts && typeof opts.complete === 'function') opts.complete(res); } catch (e) {}
            }, 10);
            return Promise.resolve(res);
          }
          return orig(opts);
        };
      }
      if (typeof wx.showActionSheet === 'function') {
        const orig = wx.showActionSheet.bind(wx);
        wx.showActionSheet = function(opts) {
          const items = (opts && Array.isArray(opts.itemList)) ? opts.itemList : [];
          const pol = st.policy.action_sheet || 'observe';
          push('action_sheet', { items: items, policy: pol });
          if (pol === 'cancel') {
            const err = { errMsg: 'showActionSheet:fail cancel' };
            setTimeout(() => {
              try { if (opts && typeof opts.fail === 'function') opts.fail(err); } catch (e) {}
              try { if (opts && typeof opts.complete === 'function') opts.complete(err); } catch (e) {}
            }, 10);
            return Promise.reject(err);
          }
          if (pol.indexOf('index:') === 0) {
            const idx = parseInt(pol.slice(6), 10) || 0;
            const res = { tapIndex: idx, errMsg: 'showActionSheet:ok' };
            setTimeout(() => {
              try { if (opts && typeof opts.success === 'function') opts.success(res); } catch (e) {}
              try { if (opts && typeof opts.complete === 'function') opts.complete(res); } catch (e) {}
            }, 10);
            return Promise.resolve(res);
          }
          return orig(opts);
        };
      }
      if (typeof wx.authorize === 'function') {
        const orig = wx.authorize.bind(wx);
        wx.authorize = function(opts) {
          const scope = (opts && opts.scope) || '';
          const pol = st.policy.authorize || 'observe';
          push('authorize', { scope: scope, policy: pol });
          if (pol === 'allow') {
            const res = { errMsg: 'authorize:ok' };
            setTimeout(() => {
              try { if (opts && typeof opts.success === 'function') opts.success(res); } catch (e) {}
              try { if (opts && typeof opts.complete === 'function') opts.complete(res); } catch (e) {}
            }, 10);
            return Promise.resolve(res);
          }
          if (pol === 'deny') {
            const err = { errMsg: 'authorize:fail auth deny' };
            setTimeout(() => {
              try { if (opts && typeof opts.fail === 'function') opts.fail(err); } catch (e) {}
              try { if (opts && typeof opts.complete === 'function') opts.complete(err); } catch (e) {}
            }, 10);
            return Promise.reject(err);
          }
          return orig(opts);
        };
      }
    }
    if (wx && typeof wx.onNeedPrivacyAuthorization === 'function') {
      const orig = wx.onNeedPrivacyAuthorization.bind(wx);
      wx.onNeedPrivacyAuthorization = function(cb) {
        return orig(function(resolve, eventInfo) {
          const pol = st.policy.privacy || 'observe';
          push('privacy', { referrer: (eventInfo && eventInfo.referrer) || '', policy: pol });
          if (pol === 'allow' && typeof resolve === 'function') {
            try { resolve({ event: 'agree', buttonId: 'wmpf-auto-agree' }); } catch (e) {}
            return;
          }
          if (pol === 'deny' && typeof resolve === 'function') {
            try { resolve({ event: 'disagree' }); } catch (e) {}
            return;
          }
          if (typeof cb === 'function') return cb(resolve, eventInfo);
        });
      };
    }
  }
  return { ok: true, bridge_hooked: st.bridgeHooked, policy: st.policy, seq: st.seq };
})()`

const automationCausalSnapshotJS = `(() => {
  const f = document.querySelector('iframe[name=appContext]');
  const w = (f && f.contentWindow) || window;
  const pages = (w && typeof w.getCurrentPages === 'function') ? (w.getCurrentPages() || []) : [];
  const top = pages.length ? pages[pages.length - 1] : null;
  const route = top ? (top.route || top.__route__ || '') : '';
  const webviewId = top && top.__wxWebviewId__ != null ? Number(top.__wxWebviewId__) : 0;
  const hashes = {};
  if (top && top.data && typeof top.data === 'object') {
    const keys = Object.keys(top.data).slice(0, 80);
    for (const k of keys) {
      try {
        const v = top.data[k];
        if (v == null || typeof v === 'boolean' || typeof v === 'number') {
          hashes[k] = String(v);
        } else if (typeof v === 'string') {
          hashes[k] = 's:' + v.length + ':' + v.slice(0, 64);
        } else if (Array.isArray(v)) {
          hashes[k] = 'a:' + v.length + ':' + JSON.stringify(v.slice(0, 2)).slice(0, 80);
        } else {
          const s = JSON.stringify(v);
          hashes[k] = 'o:' + (s ? s.length : 0) + ':' + (s ? s.slice(0, 80) : '');
        }
      } catch (e) { hashes[k] = '<unserializable>'; }
    }
  }
  const wxSeq = (window.__wmpfWxAudit && window.__wmpfWxAudit.seq) || 0;
  const cloudSeq = (window.__wmpfCloudAudit && window.__wmpfCloudAudit.seq) || 0;
  const dlgSeq = (w && w.__wmpfAutoDialog && w.__wmpfAutoDialog.seq) || 0;
  return {
    route: route,
    webview_id: webviewId,
    page_count: pages.length,
    data_hashes: hashes,
    wx_seq: wxSeq,
    cloud_seq: cloudSeq,
    dialog_seq: dlgSeq
  };
})()`
