package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

func buildInspectCoreJS(depth string, includeStorage bool) string {
	full := depth == "full"
	return fmt.Sprintf(`(() => {
  const full = %t;
  const wantStorage = %t;
  const trimVal = (v, lvl) => {
    if (v == null || typeof v === 'boolean' || typeof v === 'number') return v;
    if (typeof v === 'string') {
      if (v.startsWith('data:image/') && v.length > 120) return '[base64:' + v.length + 'B]';
      return v.length > (full ? 500 : 120) ? v.slice(0, full ? 500 : 120) + '...(' + v.length + ')' : v;
    }
    if (Array.isArray(v)) {
      if (!full && lvl >= 1) return '[Array(' + v.length + ')]';
      const cap = full ? 15 : 4;
      const arr = v.slice(0, cap).map(x => trimVal(x, lvl + 1));
      if (v.length > cap) arr.push('...(' + (v.length - cap) + ' more)');
      return arr;
    }
    if (typeof v === 'object') {
      if (lvl >= (full ? 3 : 2)) return '[Object(' + Object.keys(v).length + ' keys)]';
      const out = {};
      const keys = Object.keys(v);
      const cap = full ? 40 : 15;
      for (const k of keys.slice(0, cap)) {
        try { out[k] = trimVal(v[k], lvl + 1); } catch (e) { out[k] = '<err>'; }
      }
      if (keys.length > cap) out.__truncated_keys__ = keys.length - cap;
      return out;
    }
    return String(v);
  };

  const appFrame = document.querySelector('iframe[name=appContext]');
  const aw = (appFrame && appFrame.contentWindow) || window;
  const cfg = (aw && aw.__wxConfig) || {};
  const pages = (aw && typeof aw.getCurrentPages === 'function') ? (aw.getCurrentPages() || []) : [];
  const top = pages.length ? pages[pages.length - 1] : null;
  const topWebviewId = top && top.__wxWebviewId__ != null ? Number(top.__wxWebviewId__) : 0;

  let framework = 'unknown';
  if (aw && aw.Taro) framework = 'taro';
  else if (top && (top.$vm || typeof top.__e === 'function')) framework = 'uni-app';
  else if (top && typeof top.eh === 'function') framework = 'taro';
  else if (top) framework = 'native';

  const pageStack = pages.map((p, idx) => ({
    index: idx,
    route: p.route || p.__route__ || '',
    options: p.options || {},
    webview_id: p.__wxWebviewId__ != null ? Number(p.__wxWebviewId__) : 0,
    active: idx === pages.length - 1
  }));

  const activeDataKeys = (top && top.data && typeof top.data === 'object') ? Object.keys(top.data) : [];
  const dataPreview = {};
  if (top && top.data && typeof top.data === 'object') {
    const cap = full ? 60 : 6;
    const strCap = full ? 500 : 60;
    let added = 0;
    for (const k of activeDataKeys) {
      if (added >= cap) break;
      if (!full && (k.startsWith('$') || k.startsWith('__'))) continue;
      try {
        const v = top.data[k];
        if (!full) {
          if (v == null || typeof v === 'boolean' || typeof v === 'number') {
            dataPreview[k] = v;
          } else if (typeof v === 'string') {
            dataPreview[k] = v.length > strCap ? v.slice(0, strCap) + '...(' + v.length + ')' : v;
          } else if (Array.isArray(v)) {
            dataPreview[k] = '[Array(' + v.length + ')]';
          } else if (typeof v === 'object') {
            dataPreview[k] = '[Object(' + Object.keys(v).length + ' keys)]';
          }
        } else {
          dataPreview[k] = trimVal(v, 0);
        }
        added++;
      } catch (e) { dataPreview[k] = '<err>'; added++; }
    }
  }
  const ownMethods = top ? Object.keys(top).filter(k => typeof top[k] === 'function' && !k.startsWith('__') && !['onLoad','onReady','onShow','onHide','onUnload','onRouteDone','onResize','setData','triggerEvent','selectComponent','selectAllComponents'].includes(k)).slice(0, 30) : [];

  // Locate active page-frame iframe and detect renderer type + <web-view>
  const pageFrameName = topWebviewId > 0 ? ('page-frame_' + topWebviewId) : '';
  let activeFrame = pageFrameName ? document.querySelector('iframe[name="' + pageFrameName + '"]') : null;
  if (!activeFrame) {
    const candidates = Array.from(document.querySelectorAll('iframe.page_frame'));
    for (const c of candidates) {
      try {
        if (c.contentDocument && c.contentDocument.body && c.contentDocument.body.innerHTML.length > 200) {
          activeFrame = c;
          break;
        }
      } catch (e) {}
    }
  }

  let rendererType = 'webview';
  const webviews = [];
  if (activeFrame) {
    try {
      const pd = activeFrame.contentDocument;
      if (pd) {
        const wvs = Array.from(pd.querySelectorAll('wx-web-view, web-view, iframe'));
        for (const wv of wvs) {
          const src = wv.getAttribute('src') || wv.src || '';
          if (src && !src.includes('servicewechat.com')) {
            webviews.push({ tag: wv.tagName.toLowerCase(), src: src });
          }
        }
        if (webviews.length > 0) {
          rendererType = 'webview-h5';
        } else {
          const canvases = Array.from(pd.querySelectorAll('canvas, wx-canvas'));
          const wxCount = pd.querySelectorAll('wx-view, wx-button, wx-text, wx-input, button, input').length;
          const bigCanvas = canvases.some(c => {
            const r = c.getBoundingClientRect();
            return r.width * r.height > 200000;
          });
          if (bigCanvas && wxCount < 5) rendererType = 'canvas';
        }
      }
    } catch (e) {}
  } else if (cfg.renderer === 'skyline') {
    rendererType = 'skyline';
  } else {
    const hasGameGlobal = Boolean(
      (aw && (aw.GameGlobal || aw.__wxGameGlobal || (aw.wx && typeof aw.wx.createCanvas === 'function' && !aw.getCurrentPages))) ||
      window.GameGlobal || window.__wxGameGlobal
    );
    const topCanvases = Array.from(document.querySelectorAll('canvas'));
    const hasBigTopCanvas = topCanvases.some(c => {
      try { const r = c.getBoundingClientRect(); return r.width * r.height > 100000; } catch (e) { return false; }
    });
    if (hasGameGlobal || (!appFrame && pages.length === 0)) {
      rendererType = 'minigame';
      if (framework === 'unknown') framework = 'minigame';
    } else if (hasBigTopCanvas && pages.length === 0) {
      rendererType = 'canvas';
    }
  }

  let storage = null;
  if (wantStorage && aw && aw.wx && typeof aw.wx.getStorageInfoSync === 'function') {
    try {
      const info = aw.wx.getStorageInfoSync() || {};
      const keys = Array.isArray(info.keys) ? info.keys : [];
      const entries = {};
      for (const k of keys.slice(0, full ? 50 : 20)) {
        try { entries[k] = trimVal(aw.wx.getStorageSync(k), 0); } catch (e) { entries[k] = '<err>'; }
      }
      storage = { count: keys.length, currentSizeKB: info.currentSize || 0, keys: keys.slice(0, 60), entries: entries };
    } catch (e) { storage = { error: String(e) }; }
  }

  const dlg = (aw && aw.__wmpfAutoDialog) || window.__wmpfAutoDialog || null;
  const recentToasts = [];
  const recentModals = [];
  if (dlg && Array.isArray(dlg.events)) {
    for (const ev of dlg.events.slice(-20)) {
      if (ev.type === 'toast') recentToasts.push(ev);
      else recentModals.push(ev);
    }
  }

  return {
    appid: (cfg.accountInfo && cfg.accountInfo.appId) || cfg.appid || '',
    renderer_type: rendererType,
    framework: framework,
    active_frame_name: activeFrame ? activeFrame.name : '',
    dialog_hook_ready: Boolean(dlg && dlg.installed),
    page_stack: pageStack,
    active_page: {
      route: top ? (top.route || top.__route__ || '') : '',
      webview_id: topWebviewId,
      data_keys: activeDataKeys,
      data_preview: dataPreview,
      data_truncated: activeDataKeys.length > (full ? 60 : 6),
      own_methods: ownMethods
    },
    webview_frames: webviews,
    dialogs: {
      policy: dlg ? dlg.policy : { modal: 'observe', action_sheet: 'observe', authorize: 'observe', privacy: 'observe' },
      recent_toasts: recentToasts.slice(-5),
      recent_modals: recentModals.slice(-5)
    },
    storage: storage
  };
})()`, full, includeStorage)
}

func (s *Service) appletInspect(ctx context.Context, args map[string]any) (any, error) {
	conn, ws, sid, appid := s.resolveAutomationTarget(ctx, args)
	if conn == nil {
		return s.sessionUnavailableResponse(sid), nil
	}
	auto := s.automationFor(ws, conn)

	depth := strings.ToLower(strings.TrimSpace(str(args, "depth")))
	if depth == "" {
		depth = "light"
	}
	switch depth {
	case "light", "ui", "full":
	default:
		return map[string]any{"ok": false, "error": "depth 只能是 light / ui / full"}, nil
	}

	// Ensure dialog observer is installed on this session's appContext (idempotent).
	_ = evalJSON(ctx, conn, 0, automationDialogInstallJS, false, nil)

	includeStorage := boolean(args, "include_storage") || depth == "full"
	var coreInfo map[string]any
	if err := evalJSON(ctx, conn, 0, buildInspectCoreJS(depth, includeStorage), false, &coreInfo); err != nil {
		return map[string]any{"ok": false, "session_id": sid, "error": "读取小程序运行态失败: " + err.Error()}, nil
	}
	if coreInfo == nil {
		coreInfo = map[string]any{}
	}
	if appid == "" {
		appid = str(coreInfo, "appid")
	}

	// Merge cross-origin <web-view> H5 execution contexts tracked by ContextTracker.
	h5Contexts := conn.Buffer.WebViewH5Contexts()
	if len(h5Contexts) > 0 {
		h5List := []any{}
		for _, c := range h5Contexts {
			h5List = append(h5List, map[string]any{
				"context_id": c.ID,
				"origin":     c.Origin,
				"frame_id":   c.FrameID,
			})
		}
		coreInfo["h5_contexts"] = h5List
		if str(coreInfo, "renderer_type") == "webview" {
			coreInfo["renderer_type"] = "webview-h5"
		}
	}

	// Count recent console error messages without consuming user cursor.
	consoleErrs := 0
	if page, err := conn.Buffer.Read(ctx, readOpts(map[string]any{
		"method_filter": []any{"Runtime.consoleAPICalled"},
		"limit":         50,
	}, 0)); err == nil {
		for _, ev := range page.Events {
			if p, ok := ev["params"].(map[string]any); ok {
				if lvl, _ := p["type"].(string); lvl == "error" || lvl == "assert" {
					consoleErrs++
				}
			}
		}
	}

	winHidden := false
	var winHWND uint64
	for _, row := range s.Sessions() {
		if str(row, "session_id") == sid {
			winHidden, _ = row["hide_window"].(bool)
			if h, ok := row["window_hwnd"].(uint64); ok {
				winHWND = h
			} else if hf, ok := row["window_hwnd"].(float64); ok && hf > 0 {
				winHWND = uint64(hf)
			}
			break
		}
	}

	out := map[string]any{
		"ok":                  true,
		"session_id":          sid,
		"appid":               appid,
		"depth":               depth,
		"window_hidden":       winHidden,
		"console_error_count": consoleErrs,
	}
	if winHWND > 0 {
		out["window_hwnd"] = winHWND
	}
	for k, v := range coreInfo {
		if (k == "storage" && v == nil) || k == "dialog_hook_ready" {
			continue
		}
		// Never overwrite the resolved session appid with an empty JS value (e.g. mini-games).
		if k == "appid" && str(coreInfo, "appid") == "" && appid != "" {
			continue
		}
		out[k] = v
	}

	rendererType := str(coreInfo, "renderer_type")
	dialogHookReady, _ := coreInfo["dialog_hook_ready"].(bool)
	domUI := rendererType == "webview" || rendererType == "webview-h5"
	recFlow := "inspect(ui)+tap/input"
	if !domUI {
		recFlow = "screenshot(window)+tap_xy"
	}
	out["capabilities"] = map[string]any{
		"dom_ui":            domUI,
		"dialog_hook":       dialogHookReady,
		"screenshot_window": winHWND > 0,
		"tap_xy":            true,
		"network_capture":   true,
		"causal_trace":      true,
		"recommended_flow":  recFlow,
	}

	activeRoute := ""
	activeWebviewID := 0
	if ap, ok := coreInfo["active_page"].(map[string]any); ok {
		activeRoute = str(ap, "route")
		activeWebviewID = integer(ap, "webview_id")
	}

	if depth == "ui" || depth == "full" {
		maxEls := integer(args, "max_elements")
		if maxEls <= 0 {
			maxEls = 60
		}
		if maxEls > 150 {
			maxEls = 150
		}
		includeHidden := boolean(args, "include_hidden_elements")
		uiRes, err := s.inspectActiveUI(ctx, conn, auto, str(coreInfo, "active_frame_name"), activeRoute, activeWebviewID, h5Contexts, maxEls, includeHidden)
		if err != nil {
			out["ui_error"] = err.Error()
			if !domUI {
				out["ui_error_code"] = "capability_unavailable"
				out["ui_hint"] = "当前目标为小游戏/Canvas 渲染，无 WXML DOM 树；请改用 applet.screenshot(mode='window', grid=true) + applet.act(action='tap_xy', coord_space='window')"
			}
		} else {
			out["ui"] = uiRes
		}
	}
	out["page_generation"] = auto.pageGen
	return out, nil
}

// inspectActiveUI is implemented in Phase 3 (automation_dom.go); this helper
// decodes JSON raw values cleanly.
func marshalArgJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(raw)
}
