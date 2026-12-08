package dynamic

import (
	"context"
	"fmt"
	"time"
)

// wxAPISource audits wx.request/storage/WeixinJSBridge calls in-page.
// The PC adapter (WAPCAdapterAppIndex.js) shares a single WeixinJSBridge object
// between the top AppIndex frame and the WAServiceMainContext frame, and its
// on()/subscribe() handlers are single-slot setters (p[event] = cb). Calling
// bridge.on('onRequestTaskStateChange', ...) here overwrites WAServiceMainContext's
// listener and drops every wx.request callback. Observe state events passively
// via subscribeHandler instead, and deduplicate hooks by bridge object identity.
const wxAPISource = `(() => {
  const state = window.__wmpfWxAudit || (window.__wmpfWxAudit = {installed:true, version:2, userConfigured:false, categories:{request:true, storage:true, bridge:true}, calls:[], seq:0});
  if (!state.version || !state.userConfigured) {
    state.version = 2;
    state.categories = {request:true, storage:true, bridge:true};
  }
  const seen = window.__wmpfWxSeen || (window.__wmpfWxSeen = new WeakSet());
  const seenBridges = window.__wmpfWxSeenBridges || (window.__wmpfWxSeenBridges = new WeakSet());
  const record = (category, api, args, result, error, durationMs) => {
    if (!state.categories[category]) return;
    state.calls.unshift({id:'wx-'+(++state.seq)+'-'+Date.now(), category:category, api:api, args:args||{}, result:result||null, error:error||null, durationMs:durationMs==null?null:durationMs, capturedAt:Date.now()});
    if (state.calls.length > 200) state.calls.length = 200;
  };
  const enrichRequestResult = result => {
    if (!result || typeof result !== 'object') return;
    const taskId = result.requestTaskId;
    if (taskId == null) return;
    const call = state.calls.find(c => c.result && c.result.requestTaskId === taskId);
    if (!call) return;
    call.statusCode = result.statusCode || result.status || call.statusCode;
    call.responseHeaders = result.header || result.headers || call.responseHeaders;
    call.responseBody = result.data !== undefined ? result.data : call.responseBody;
    call.completedAt = Date.now();
    call.durationMs = call.completedAt - call.capturedAt;
    call.result = Object.assign({}, call.result || {}, result);
    const tasks = window.__wmpfWxReplayTasks;
    if (tasks && tasks[String(taskId)]) {
      const rid = tasks[String(taskId)];
      delete tasks[String(taskId)];
      const results = window.__wmpfWxReplayResults || (window.__wmpfWxReplayResults = {});
      results[rid] = {ok:true, result:result};
    }
  };
  const install = w => {
    try {
      if (!w || seen.has(w)) return false;
      const wx = w.wx;
      const bridge = w.WeixinJSBridge;
      if (!wx && !bridge) return false;
      seen.add(w);
      if (wx && typeof wx.request === 'function') {
        const original = wx.request.bind(wx);
        wx.request = function(args) {
          const started = Date.now();
          const wrapped = Object.assign({}, args, {success:function(res){record('request','wx.request',args,res,null,Date.now()-started); if(args&&args.success)args.success(res);}, fail:function(err){record('request','wx.request',args,null,String(err),Date.now()-started); if(args&&args.fail)args.fail(err);}});
          return original(wrapped);
        };
      }
      if (wx) {
        for (const name of ['getStorage','setStorage','removeStorage','clearStorage']) {
          if (typeof wx[name] !== 'function') continue;
          const original = wx[name].bind(wx);
          wx[name] = function(args) { const started = Date.now(); const result = original(args); record('storage','wx.'+name,args,result,null,Date.now()-started); return result; };
        }
      }
      if (bridge && !seenBridges.has(bridge)) {
        seenBridges.add(bridge);
        if (typeof bridge.invoke === 'function') {
          const original = bridge.invoke.bind(bridge);
          bridge.invoke = function(name, args, callback, ...rest) {
            const started = Date.now();
            const wrapped = function(result) {
              record('bridge', name, args, result, null, Date.now() - started);
              enrichRequestResult(result);
              if (typeof callback === 'function') return callback.apply(this, arguments);
            };
            return original(name, args, wrapped, ...rest);
          };
        }
        if (typeof bridge.subscribeHandler === 'function') {
          const originalSub = bridge.subscribeHandler.bind(bridge);
          bridge.subscribeHandler = function(name, data, ...rest) {
            if (name === 'onRequestTaskStateChange') {
              try { enrichRequestResult(data); } catch (e) {}
            }
            return originalSub(name, data, ...rest);
          };
        }
      }
      return true;
    } catch (e) { return false; }
  };
  const visit = w => { install(w); try { const fs=w&&w.document?w.document.querySelectorAll('iframe'):[]; for(const f of fs)visit(f.contentWindow); } catch(e){} };
  visit(window);
  return true;
})();`

func (m *Manager) WxapiCapture(ctx context.Context, args map[string]any) (any, error) {
	if _, err := m.AddScript(ctx, wxAPISource); err != nil {
		return nil, err
	}
	if _, err := m.Eval(ctx, wxAPISource); err != nil {
		return nil, err
	}
	expr := "(function(){const c=window.__wmpfWxAudit.categories;"
	hasSetting := false
	for _, key := range []string{"request", "storage", "bridge"} {
		if raw, ok := args[key]; ok {
			value, _ := raw.(bool)
			expr += fmt.Sprintf("c[%s]=%t;", jsString(key), value)
			hasSetting = true
		}
	}
	if hasSetting {
		expr += "window.__wmpfWxAudit.userConfigured=true;"
	}
	expr += "return c;})()"
	value, err := m.Eval(ctx, expr)
	if err != nil {
		return nil, err
	}
	return map[string]any{"categories": value}, nil
}

func (m *Manager) WxapiList(ctx context.Context, category string) (any, error) {
	if _, err := m.AddScript(ctx, wxAPISource); err == nil {
		_, _ = m.Eval(ctx, wxAPISource)
	}
	expr := "window.__wmpfWxAudit && window.__wmpfWxAudit.calls ? window.__wmpfWxAudit.calls : []"
	if category != "" {
		expr = fmt.Sprintf("(window.__wmpfWxAudit && window.__wmpfWxAudit.calls || []).filter(c=>c.category===%s)", jsString(category))
	}
	value, err := m.Eval(ctx, expr)
	if err != nil {
		return nil, err
	}
	return map[string]any{"calls": value}, nil
}

func (m *Manager) WxapiReplay(ctx context.Context, args map[string]any) (any, error) {
	api, err := requireString(args, "api")
	if err != nil {
		return nil, err
	}
	data := objectArgs(args)
	delete(data, "api")
	delete(data, "session_id")
	reqID := newID("wxrep")
	expr := ""
	if api == "wx.request" || api == "request" {
		expr = fmt.Sprintf("(() => { const id=%s; const map=window.__wmpfWxReplayResults||(window.__wmpfWxReplayResults={}); delete map[id]; let wx=null; const visit=w=>{try{if(w&&w.wx&&typeof w.wx.request==='function')wx=w.wx;const fs=w&&w.document?w.document.querySelectorAll('iframe'):[];for(const f of fs)visit(f.contentWindow);}catch(e){}}; visit(window); if(!wx)return false; wx.request(Object.assign(%s,{success:r=>map[id]={ok:true,result:r},fail:e=>map[id]={ok:false,error:String(e&&e.errMsg||e)}}));return true; })()", jsString(reqID), jsObject(data))
	} else if api == "createRequestTask" {
		expr = fmt.Sprintf("(() => { const id=%s; const map=window.__wmpfWxReplayResults||(window.__wmpfWxReplayResults={}); const tasks=window.__wmpfWxReplayTasks||(window.__wmpfWxReplayTasks={}); delete map[id]; let bridge=null; const visit=w=>{try{if(w&&w.WeixinJSBridge&&typeof w.WeixinJSBridge.invoke==='function')bridge=w.WeixinJSBridge;const fs=w&&w.document?w.document.querySelectorAll('iframe'):[];for(const f of fs)visit(f.contentWindow);}catch(e){}}; visit(window); if(!bridge)return false; bridge.invoke('createRequestTask',%s,r=>{if(r&&r.requestTaskId!=null){tasks[String(r.requestTaskId)]=id;}else{map[id]={ok:true,result:r};}});return true; })()", jsString(reqID), jsObject(data))
	} else {
		name, _ := args["name"].(string)
		if name == "" {
			name = api
		}
		expr = fmt.Sprintf("(() => { const id=%s; const map=window.__wmpfWxReplayResults||(window.__wmpfWxReplayResults={}); delete map[id]; let bridge=null; const visit=w=>{try{if(w&&w.WeixinJSBridge&&typeof w.WeixinJSBridge.invoke==='function')bridge=w.WeixinJSBridge;const fs=w&&w.document?w.document.querySelectorAll('iframe'):[];for(const f of fs)visit(f.contentWindow);}catch(e){}}; visit(window); if(!bridge)return false; bridge.invoke(%s,%s,r=>map[id]={ok:true,result:r});return true; })()", jsString(reqID), jsString(name), jsObject(data))
	}
	value, err := m.Eval(ctx, expr)
	if err != nil || value != true {
		return map[string]any{"submitted": false, "api": api, "request": data}, err
	}
	pollExpr := fmt.Sprintf("(() => { const id=%s; const map=window.__wmpfWxReplayResults; if(!map||!(id in map))return null; const v=map[id]; delete map[id]; return v; })()", jsString(reqID))
	for i := 0; i < 40; i++ {
		state, err := m.Eval(ctx, pollExpr)
		if err == nil && state != nil {
			return map[string]any{"submitted": true, "api": api, "request": data, "response": state}, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, _ = m.Eval(ctx, fmt.Sprintf("(() => { const id=%s; if(window.__wmpfWxReplayResults) delete window.__wmpfWxReplayResults[id]; const t=window.__wmpfWxReplayTasks; if(t){for(const k of Object.keys(t)){if(t[k]===id)delete t[k];}} })()", jsString(reqID)))
	return map[string]any{"submitted": true, "api": api, "request": data, "response": map[string]any{"ok": false, "error": "等待重放结果超时"}}, nil
}

func (m *Manager) WxapiDelete(ctx context.Context, ids []string) (any, error) {
	if len(ids) == 0 {
		return map[string]any{"deleted": 0}, nil
	}
	expr := fmt.Sprintf("(function(){const ids=%s;const a=window.__wmpfWxAudit;if(!a||!Array.isArray(a.calls))return {before:0,remaining:0};const before=a.calls.length;a.calls=a.calls.filter(c=>!ids.includes(c.id));return {before:before,remaining:a.calls.length};})()", jsObject(ids))
	value, err := m.Eval(ctx, expr)
	if err != nil {
		return nil, err
	}
	return map[string]any{"result": value}, nil
}
