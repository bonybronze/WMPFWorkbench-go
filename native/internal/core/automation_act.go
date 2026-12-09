package core

import (
	"context"
	"fmt"
	"strings"
	"time"

	"wmpfworkbench/internal/cdp"
)

type causalSnap struct {
	Route      string            `json:"route"`
	WebviewID  int               `json:"webview_id"`
	PageCount  int               `json:"page_count"`
	DataHashes map[string]string `json:"data_hashes"`
	WXSeq      int               `json:"wx_seq"`
	CloudSeq   int               `json:"cloud_seq"`
	DialogSeq  int               `json:"dialog_seq"`
}

func captureCausalSnap(ctx context.Context, conn *cdp.Session) causalSnap {
	var snap causalSnap
	_ = evalJSON(ctx, conn, 0, automationCausalSnapshotJS, false, &snap)
	if snap.DataHashes == nil {
		snap.DataHashes = map[string]string{}
	}
	return snap
}

func (s *Service) collectCausalEvents(ctx context.Context, conn *cdp.Session, ws, sid string, beforeMS int64, before causalSnap, includeNoise bool) (map[string]any, []string, []string) {
	after := captureCausalSnap(ctx, conn)

	// 1. New network requests captured by NetworkTool since beforeMS.
	newReqs := []any{}
	reqIDs := []string{}
	filteredNoise := 0
	if netTool := s.networkFor(conn, ws); netTool != nil {
		res, err := netTool.Call(ctx, s, map[string]any{
			"action":     "list",
			"session_id": sid,
			"since_ms":   float64(beforeMS),
			"limit":      80,
		})
		if err == nil {
			if m, ok := res.(map[string]any); ok {
				rows, ok := m["items"].([]any)
				if !ok {
					rows, _ = m["requests"].([]any)
				}
				if len(rows) > 0 {
					for _, raw := range rows {
						row, ok := raw.(map[string]any)
						if !ok {
							continue
						}
						u := str(row, "url")
						rt := str(row, "type")
						if !includeNoise && isNoiseRequest(u, rt) {
							filteredNoise++
							continue
						}
						rid := str(row, "request_id")
						if rid != "" {
							reqIDs = append(reqIDs, rid)
						}
						if len(newReqs) < 20 {
							newReqs = append(newReqs, map[string]any{
								"request_id":  rid,
								"method":      str(row, "method"),
								"url":         u,
								"status":      row["status"],
								"type":        rt,
								"duration_ms": row["duration_ms"],
								"bytes":       row["bytes"],
								"failed":      row["failed"],
							})
						}
					}
				}
			}
		}
	}

	// 2. New wxapi / cloud / dialog events since before seqs.
	var jsDelta struct {
		WX      []map[string]any `json:"wx"`
		Cloud   []map[string]any `json:"cloud"`
		Dialogs []map[string]any `json:"dialogs"`
	}
	deltaExpr := fmt.Sprintf(`(() => {
  const bWx = %d, bCl = %d, bDl = %d;
  const out = { wx: [], cloud: [], dialogs: [] };
  try {
    const wa = window.__wmpfWxAudit;
    if (wa && Array.isArray(wa.calls)) {
      const diff = Math.max(0, (wa.seq || 0) - bWx);
      out.wx = wa.calls.slice(0, Math.min(diff, 15)).map(c => ({
        id: c.id, category: c.category, api: c.api,
        url: (c.args && c.args.url) || '', statusCode: c.statusCode || null
      }));
    }
  } catch (e) {}
  try {
    const ca = window.__wmpfCloudAudit;
    if (ca && Array.isArray(ca.calls)) {
      const diff = Math.max(0, (ca.seq || 0) - bCl);
      out.cloud = ca.calls.slice(0, Math.min(diff, 15)).map(c => ({
        id: c.id, name: c.name, durationMs: c.durationMs, error: c.error
      }));
    }
  } catch (e) {}
  try {
    const f = document.querySelector('iframe[name=appContext]');
    const aw = (f && f.contentWindow) || window;
    const da = aw && aw.__wmpfAutoDialog;
    if (da && Array.isArray(da.events)) {
      out.dialogs = da.events.filter(e => (e.seq || 0) > bDl).slice(-10);
    }
  } catch (e) {}
  return out;
})()`, before.WXSeq, before.CloudSeq, before.DialogSeq)
	_ = evalJSON(ctx, conn, 0, deltaExpr, false, &jsDelta)

	dialogSummaries := []string{}
	for _, d := range jsDelta.Dialogs {
		label := str(d, "type")
		if title := str(d, "title"); title != "" {
			label += ":" + title
		} else if scope := str(d, "scope"); scope != "" {
			label += ":" + scope
		}
		dialogSummaries = append(dialogSummaries, label)
	}

	// 3. New console errors since beforeMS.
	consoleErrors := []string{}
	if page, err := conn.Buffer.Read(ctx, readOpts(map[string]any{
		"method_filter": []any{"Runtime.consoleAPICalled"},
		"limit":         40,
	}, 0)); err == nil {
		beforeSec := float64(beforeMS) / 1000.0
		for _, ev := range page.Events {
			if recv, ok := ev["received_at"].(float64); ok && recv < beforeSec {
				continue
			}
			p, _ := ev["params"].(map[string]any)
			if p == nil {
				continue
			}
			lvl, _ := p["type"].(string)
			if lvl == "error" || lvl == "assert" {
				row := shapeConsole(p)
				if txt := str(row, "text"); txt != "" && len(consoleErrors) < 10 {
					consoleErrors = append(consoleErrors, txt)
				}
			}
		}
	}

	trace := map[string]any{
		"route": map[string]any{
			"before":            before.Route,
			"after":             after.Route,
			"page_count_before": before.PageCount,
			"page_count_after":  after.PageCount,
			"changed":           before.Route != after.Route || before.PageCount != after.PageCount,
		},
		"data_diff":               computeDataDiff(before.DataHashes, after.DataHashes),
		"new_requests":            newReqs,
		"filtered_noise_requests": filteredNoise,
		"new_wxapi":               jsDelta.WX,
		"new_cloud":               jsDelta.Cloud,
		"dialogs":                 jsDelta.Dialogs,
		"console_errors":          consoleErrors,
	}
	return trace, reqIDs, dialogSummaries
}

func (s *Service) waitForActionCondition(ctx context.Context, conn *cdp.Session, ws, sid, action string, beforeMS int64, before causalSnap, waitArgs map[string]any) {
	idleMS := 300
	explicitIdle := false
	timeoutMS := 8000
	routeChange := false
	urlContains := ""
	textAppear := ""
	textDisappear := ""

	if waitArgs != nil {
		if v := integer(waitArgs, "idle_ms"); v > 0 {
			idleMS = v
			explicitIdle = true
		}
		if v := integer(waitArgs, "timeout_ms"); v > 0 {
			timeoutMS = v
		}
		routeChange = boolean(waitArgs, "route_change")
		urlContains = strings.TrimSpace(str(waitArgs, "url_contains"))
		textAppear = strings.TrimSpace(str(waitArgs, "text_appear"))
		textDisappear = strings.TrimSpace(str(waitArgs, "text_disappear"))
	}
	if timeoutMS > 30000 {
		timeoutMS = 30000
	}
	if idleMS > 5000 {
		idleMS = 5000
	}

	hasExplicit := routeChange || urlContains != "" || textAppear != "" || textDisappear != ""
	if !hasExplicit {
		// Explicit navigation actions (navigate / back) often load lazy subpackages
		// (600-1800ms) AFTER wx.navigateTo resolves :ok. Poll until getCurrentPages()
		// reflects the new route or stack depth (capped at 2500ms) so causal_trace.route
		// never emits false negatives that mislead agents into double-navigating.
		if !explicitIdle && (action == "navigate" || action == "back") {
			deadline := time.Now().Add(2500 * time.Millisecond)
			ticker := time.NewTicker(120 * time.Millisecond)
			defer ticker.Stop()
			for {
				cur := captureCausalSnap(ctx, conn)
				if cur.Route != before.Route || cur.PageCount != before.PageCount {
					settle := time.NewTimer(120 * time.Millisecond)
					select {
					case <-settle.C:
					case <-ctx.Done():
						settle.Stop()
					}
					return
				}
				if time.Now().After(deadline) {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}
		timer := time.NewTimer(time.Duration(idleMS) * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
		// For tap/tap_xy that commonly trigger async wx.navigateTo / page transitions,
		// do one brief extra settle check when the route hasn't changed yet so
		// causal_trace.route.after captures typical 350-600ms transitions.
		if !explicitIdle && (action == "tap" || action == "tap_xy") {
			cur := captureCausalSnap(ctx, conn)
			if cur.Route == before.Route && cur.PageCount == before.PageCount {
				extra := time.NewTimer(250 * time.Millisecond)
				select {
				case <-extra.C:
				case <-ctx.Done():
					extra.Stop()
				}
			}
		}
		return
	}

	deadline := time.Now().Add(time.Duration(timeoutMS) * time.Millisecond)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		satisfied := true
		if routeChange {
			cur := captureCausalSnap(ctx, conn)
			if cur.Route == before.Route {
				satisfied = false
			}
		}
		if satisfied && urlContains != "" {
			found := false
			if netTool := s.networkFor(conn, ws); netTool != nil {
				if res, err := netTool.Call(ctx, s, map[string]any{
					"action":       "list",
					"session_id":   sid,
					"since_ms":     float64(beforeMS),
					"url_contains": urlContains,
					"limit":        5,
				}); err == nil {
					if m, ok := res.(map[string]any); ok {
						rows, ok := m["items"].([]any)
						if !ok {
							rows, _ = m["requests"].([]any)
						}
						if len(rows) > 0 {
							found = true
						}
					}
				}
			}
			if !found {
				satisfied = false
			}
		}
		if satisfied && (textAppear != "" || textDisappear != "") {
			var bodyText string
			_ = evalJSON(ctx, conn, 0, activePageTextJS(), false, &bodyText)
			if textAppear != "" && !strings.Contains(bodyText, textAppear) {
				satisfied = false
			}
			if textDisappear != "" && strings.Contains(bodyText, textDisappear) {
				satisfied = false
			}
		}
		if satisfied || time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func activePageTextJS() string {
	return `(() => {
  const f = document.querySelector('iframe[name=appContext]');
  const aw = (f && f.contentWindow) || window;
  const pages = (aw && typeof aw.getCurrentPages === 'function') ? (aw.getCurrentPages() || []) : [];
  const top = pages.length ? pages[pages.length - 1] : null;
  const wid = top && top.__wxWebviewId__ != null ? Number(top.__wxWebviewId__) : 0;
  let pf = wid > 0 ? document.querySelector('iframe[name="page-frame_' + wid + '"]') : null;
  if (!pf) pf = document.querySelector('iframe.page_frame');
  try { return (pf && pf.contentDocument && pf.contentDocument.body) ? (pf.contentDocument.body.innerText || '') : ''; }
  catch (e) { return ''; }
})()`
}

func summarizeActParams(args map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"ref", "text", "selector", "path", "method", "handler", "direction", "to_text", "x", "y", "coord_space", "input_mode", "delta"} {
		if v, ok := args[k]; ok && v != nil && v != "" {
			out[k] = v
		}
	}
	if v, ok := args["value"].(string); ok && v != "" {
		if len(v) > 40 {
			out["value"] = v[:40] + "..."
		} else {
			out["value"] = v
		}
	}
	return out
}

func (s *Service) appletAct(ctx context.Context, args map[string]any) (any, error) {
	conn, ws, sid, appid := s.resolveAutomationTarget(ctx, args)
	if conn == nil {
		return s.sessionUnavailableResponse(sid), nil
	}
	auto := s.automationFor(ws, conn)

	// Serialize state-mutating actions per session; different applets run fully parallel.
	auto.actionMu.Lock()
	defer auto.actionMu.Unlock()

	action := strings.ToLower(strings.TrimSpace(str(args, "action")))
	if action == "" {
		return map[string]any{"ok": false, "error": "action 必填"}, nil
	}

	// Ensure Network capture and per-session dialog observer are armed before acting.
	if netTool := s.networkFor(conn, ws); netTool != nil {
		_, _ = netTool.Call(ctx, s, map[string]any{"action": "list", "session_id": sid, "limit": 1})
	}
	_ = evalJSON(ctx, conn, 0, automationDialogInstallJS, false, nil)

	started := time.Now()
	beforeMS := started.UnixMilli()
	beforeSnap := captureCausalSnap(ctx, conn)

	var detail map[string]any
	var actErr error

	switch action {
	case "navigate":
		path := strings.TrimSpace(str(args, "path"))
		if path == "" {
			return map[string]any{"ok": false, "error": "navigate 需要 path"}, nil
		}
		if s.Dynamic == nil {
			actErr = fmt.Errorf("动态分析未初始化")
		} else {
			res, err := s.Dynamic.WithCDP(conn).RouteNavigate(ctx, args)
			if err != nil {
				actErr = err
			} else if m, ok := res.(map[string]any); ok {
				detail = m
			}
		}

	case "back":
		delta := integer(args, "delta")
		if delta <= 0 {
			delta = 1
		}
		expr := fmt.Sprintf(`(() => new Promise(resolve => {
  const f = document.querySelector('iframe[name=appContext]');
  const aw = (f && f.contentWindow) || window;
  if (!aw || !aw.wx || typeof aw.wx.navigateBack !== 'function') { resolve({ok:false, error:'wx.navigateBack unavailable'}); return; }
  let done = false;
  const fin = r => { if (!done) { done = true; resolve(r); } };
  try {
    aw.wx.navigateBack({
      delta: %d,
      success: r => fin({ok:true, result:r||null}),
      fail: e => fin({ok:false, error:(e && e.errMsg) || String(e)})
    });
    setTimeout(() => fin({ok:true, note:'navigateBack dispatched'}), 2500);
  } catch (e) { fin({ok:false, error:String(e)}); }
}))()`, delta)
		actErr = evalJSON(ctx, conn, 0, expr, true, &detail)

	case "set_data":
		dataObj, ok := args["data"].(map[string]any)
		if !ok || len(dataObj) == 0 {
			return map[string]any{"ok": false, "error": "set_data 需要非空 data 对象"}, nil
		}
		compSel := strings.TrimSpace(str(args, "component_selector"))
		expr := fmt.Sprintf(`(() => new Promise(resolve => {
  const f = document.querySelector('iframe[name=appContext]');
  const aw = (f && f.contentWindow) || window;
  const pages = (aw && typeof aw.getCurrentPages === 'function') ? (aw.getCurrentPages() || []) : [];
  const top = pages.length ? pages[pages.length - 1] : null;
  if (!top) { resolve({ok:false, error:'no active page'}); return; }
  let target = top;
  const sel = %s;
  if (sel && typeof top.selectComponent === 'function') {
    const comp = top.selectComponent(sel);
    if (!comp) { resolve({ok:false, error:'component not found: ' + sel}); return; }
    target = comp;
  }
  if (typeof target.setData !== 'function') { resolve({ok:false, error:'target has no setData'}); return; }
  const payload = %s;
  let done = false;
  const fin = r => { if (!done) { done = true; resolve(r); } };
  try {
    target.setData(payload, () => fin({ok:true, keys:Object.keys(payload)}));
    setTimeout(() => fin({ok:true, keys:Object.keys(payload), note:'callback timeout'}), 1500);
  } catch (e) { fin({ok:false, error:String(e)}); }
}))()`, jsString(compSel), marshalArgJSON(dataObj))
		actErr = evalJSON(ctx, conn, 0, expr, true, &detail)

	case "invoke_handler":
		handler := strings.TrimSpace(str(args, "handler"))
		if handler == "" {
			return map[string]any{"ok": false, "error": "invoke_handler 需要 handler 方法名"}, nil
		}
		compSel := strings.TrimSpace(str(args, "component_selector"))
		evObj := args["event"]
		if evObj == nil {
			evObj = map[string]any{"type": "tap", "detail": map[string]any{}, "currentTarget": map[string]any{"dataset": map[string]any{}}, "target": map[string]any{"dataset": map[string]any{}}}
		}
		expr := fmt.Sprintf(`(() => {
  const f = document.querySelector('iframe[name=appContext]');
  const aw = (f && f.contentWindow) || window;
  const pages = (aw && typeof aw.getCurrentPages === 'function') ? (aw.getCurrentPages() || []) : [];
  const top = pages.length ? pages[pages.length - 1] : null;
  if (!top) return {ok:false, error:'no active page'};
  let target = top;
  const sel = %s;
  if (sel && typeof top.selectComponent === 'function') {
    const comp = top.selectComponent(sel);
    if (!comp) return {ok:false, error:'component not found: ' + sel};
    target = comp;
  }
  const name = %s;
  let fn = target && typeof target[name] === 'function' ? target[name].bind(target) : null;
  if (!fn && target && target.$vm && typeof target.$vm[name] === 'function') {
    fn = target.$vm[name].bind(target.$vm);
  }
  if (!fn) {
    const fw = (aw && aw.Taro) ? 'taro' : (target && (target.$vm || typeof target.__e === 'function') ? 'uni-app' : 'native');
    return {ok:false, framework:fw, error:'handler "' + name + '" not found on target (uni-app/Taro compiled handlers should use action="tap" instead)'};
  }
  try {
    const ret = fn(%s);
    return {ok:true, handler:name, returned_type:typeof ret};
  } catch (e) {
    return {ok:false, handler:name, error:String(e)};
  }
})()`, jsString(compSel), jsString(handler), marshalArgJSON(evObj))
		actErr = evalJSON(ctx, conn, 0, expr, false, &detail)

	case "set_dialog_policy":
		updates := map[string]string{}
		for _, k := range []string{"modal", "action_sheet", "authorize", "privacy", "navigate_mini_program"} {
			if v := strings.TrimSpace(str(args, k)); v != "" {
				updates[k] = v
			}
		}
		expr := fmt.Sprintf(`(() => {
  const f = document.querySelector('iframe[name=appContext]');
  const aw = (f && f.contentWindow) || window;
  const st = aw && aw.__wmpfAutoDialog;
  if (!st) return {ok:false, code:'capability_unavailable', error:'dialog hook unavailable (小游戏/无 appContext 目标不支持 wx 弹窗 Hook，可直接用 applet.screenshot(mode="window") + tap_xy 处理可见弹窗)'};
  Object.assign(st.policy, %s);
  return {ok:true, policy:st.policy};
})()`, marshalArgJSON(updates))
		actErr = evalJSON(ctx, conn, 0, expr, false, &detail)

	case "mock_location":
		enabled := true
		if b, ok := args["enabled"].(bool); ok {
			enabled = b
		}
		lat, _ := args["latitude"].(float64)
		lng, _ := args["longitude"].(float64)
		acc, _ := args["accuracy"].(float64)
		if acc <= 0 {
			acc = 30
		}
		expr := fmt.Sprintf(`(() => {
  const f = document.querySelector('iframe[name=appContext]');
  const aw = (f && f.contentWindow) || window;
  if (!aw || !aw.wx) return {ok:false, error:'appContext wx missing'};
  const st = aw.__wmpfAutoLocation || (aw.__wmpfAutoLocation = { installed:false, enabled:false, lat:0, lng:0, accuracy:30 });
  st.enabled = %t; st.lat = %f; st.lng = %f; st.accuracy = %f;
  if (!st.installed) {
    st.installed = true;
    for (const apiName of ['getLocation', 'getFuzzyLocation']) {
      if (typeof aw.wx[apiName] !== 'function') continue;
      const orig = aw.wx[apiName].bind(aw.wx);
      aw.wx[apiName] = function(opts) {
        if (!st.enabled) return orig(opts);
        const res = { latitude: st.lat, longitude: st.lng, speed: 0, accuracy: st.accuracy, altitude: 0, verticalAccuracy: st.accuracy, horizontalAccuracy: st.accuracy, errMsg: apiName + ':ok' };
        setTimeout(() => {
          try { if (opts && typeof opts.success === 'function') opts.success(res); } catch (e) {}
          try { if (opts && typeof opts.complete === 'function') opts.complete(res); } catch (e) {}
        }, 10);
        return Promise.resolve(res);
      };
    }
  }
  return {ok:true, enabled:st.enabled, latitude:st.lat, longitude:st.lng, accuracy:st.accuracy};
})()`, enabled, lat, lng, acc)
		actErr = evalJSON(ctx, conn, 0, expr, false, &detail)

	case "clear_storage":
		var keys []string
		if raw, ok := args["keys"].([]any); ok {
			for _, item := range raw {
				if k, ok := item.(string); ok && k != "" {
					keys = append(keys, k)
				}
			}
		}
		expr := fmt.Sprintf(`(() => {
  const f = document.querySelector('iframe[name=appContext]');
  const aw = (f && f.contentWindow) || window;
  if (!aw || !aw.wx) return {ok:false, error:'appContext wx missing'};
  const keys = %s;
  try {
    if (keys && keys.length > 0) {
      for (const k of keys) aw.wx.removeStorageSync(k);
      return {ok:true, cleared:keys};
    }
    aw.wx.clearStorageSync();
    return {ok:true, cleared_all:true};
  } catch (e) { return {ok:false, error:String(e)}; }
})()`, marshalArgJSON(keys))
		actErr = evalJSON(ctx, conn, 0, expr, false, &detail)

	case "wait":
		detail = map[string]any{"ok": true, "waited": true}

	case "tap":
		detail, actErr = s.actTap(ctx, conn, auto, beforeSnap, args)

	case "input":
		detail, actErr = s.actInput(ctx, conn, auto, beforeSnap, args)

	case "scroll":
		detail, actErr = s.actScroll(ctx, conn, auto, args)

	case "tap_xy":
		detail, actErr = s.actTapXY(ctx, conn, sid, args)

	case "swipe":
		detail, actErr = s.actSwipe(ctx, conn, sid, args)

	default:
		return map[string]any{"ok": false, "error": "未知 action: " + action}, nil
	}

	ok := actErr == nil
	if ok && detail != nil {
		if b, exists := detail["ok"].(bool); exists && !b {
			ok = false
		}
	}

	waitArgs, _ := args["wait_for"].(map[string]any)
	if ok && action != "set_dialog_policy" && action != "mock_location" && action != "clear_storage" {
		s.waitForActionCondition(ctx, conn, ws, sid, action, beforeMS, beforeSnap, waitArgs)
	}

	includeNoise := boolean(args, "include_noise")
	causalTrace, reqIDs, dlgSummaries := s.collectCausalEvents(ctx, conn, ws, sid, beforeMS, beforeSnap, includeNoise)

	routeAfter := ""
	if rm, ok := causalTrace["route"].(map[string]any); ok {
		routeAfter = str(rm, "after")
	}
	errMsg := ""
	if actErr != nil {
		errMsg = actErr.Error()
	} else if detail != nil && !ok {
		errMsg = str(detail, "error")
	}

	elapsed := time.Since(started).Milliseconds()
	stepID := auto.appendTrace(actionTraceStep{
		AtMS:          beforeMS,
		Action:        action,
		ParamsSummary: summarizeActParams(args),
		RouteBefore:   beforeSnap.Route,
		RouteAfter:    routeAfter,
		RequestIDs:    reqIDs,
		Dialogs:       dlgSummaries,
		OK:            ok,
		Error:         errMsg,
		ElapsedMS:     elapsed,
	})

	resp := map[string]any{
		"ok":            ok,
		"session_id":    sid,
		"appid":         appid,
		"action":        action,
		"elapsed_ms":    elapsed,
		"detail":        detail,
		"causal_trace":  causalTrace,
		"trace_step_id": stepID,
	}
	if errMsg != "" {
		resp["error"] = errMsg
	}
	if !ok && detail != nil {
		if code := str(detail, "code"); code != "" {
			resp["code"] = code
		}
		if hint := str(detail, "hint"); hint != "" {
			resp["hint"] = hint
		}
	}
	afterMode := strings.ToLower(strings.TrimSpace(str(args, "after")))
	if ok && afterMode != "" && afterMode != "none" {
		switch afterMode {
		case "light", "ui", "full":
			if ins, ierr := s.appletInspect(ctx, map[string]any{"session_id": sid, "depth": afterMode}); ierr == nil {
				resp["after_inspect"] = ins
			}
		case "screenshot":
			shotArgs := map[string]any{"session_id": sid, "mode": "window", "grid": boolean(args, "grid")}
			if sh, serr := s.appletScreenshot(ctx, shotArgs); serr == nil {
				resp["after_screenshot"] = sh
			}
		}
	}
	return resp, nil
}
