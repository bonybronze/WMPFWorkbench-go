package core

import (
	"context"
	"net/url"
	"sort"
	"strings"
	"time"

	"wmpfworkbench/internal/app"
	"wmpfworkbench/internal/netdb"
	"wmpfworkbench/internal/source"
)

// sessionUnavailableResponse returns a precise structured error when an
// automation tool targets a closed/failed session_id instead of a generic
// "not_connected" message.
func (s *Service) sessionUnavailableResponse(sid string) map[string]any {
	if sid != "" {
		for _, row := range s.Sessions() {
			if str(row, "session_id") == sid {
				st := str(row, "state")
				if st == "closed" || st == "error" {
					return map[string]any{
						"ok":         false,
						"code":       "session_closed",
						"session_id": sid,
						"state":      st,
						"error":      "会话 " + sid + " 已关闭或失效（state=" + st + "），请重新调用 launch",
					}
				}
			}
		}
	}
	return notConnected()
}

// appletBatch executes an ordered sequence of applet.act steps in one MCP
// round-trip, aggregating causal network/dialog/route evidence and optionally
// returning a final inspect/screenshot snapshot.
func (s *Service) appletBatch(ctx context.Context, args map[string]any) (any, error) {
	conn, _, sid, appid := s.resolveAutomationTarget(ctx, args)
	if conn == nil {
		return s.sessionUnavailableResponse(sid), nil
	}
	rawSteps, ok := args["steps"].([]any)
	if !ok || len(rawSteps) == 0 {
		return map[string]any{"ok": false, "error": "steps 必须是非空动作数组（每项同 applet.act 参数）"}, nil
	}
	if len(rawSteps) > 20 {
		return map[string]any{"ok": false, "error": "单次 applet.batch 最多支持 20 步"}, nil
	}
	stopOnError := true
	if b, exists := args["stop_on_error"].(bool); exists {
		stopOnError = b
	}
	afterMode := strings.ToLower(strings.TrimSpace(str(args, "after")))
	if afterMode == "" {
		afterMode = "light"
	}
	includeNoise := boolean(args, "include_noise")

	started := time.Now()
	results := make([]map[string]any, 0, len(rawSteps))
	seenReqIDs := map[string]bool{}
	allNewReqs := []any{}
	allDialogs := []any{}
	totalNoise := 0
	routeStart := ""
	routeEnd := ""
	succeeded := 0
	allOK := true

	for idx, raw := range rawSteps {
		stepObj, ok := raw.(map[string]any)
		if !ok {
			allOK = false
			results = append(results, map[string]any{
				"step_index": idx,
				"ok":         false,
				"error":      "步骤必须是 JSON 对象",
			})
			if stopOnError {
				break
			}
			continue
		}
		stepArgs := make(map[string]any, len(stepObj)+2)
		for k, v := range stepObj {
			stepArgs[k] = v
		}
		if sid != "" && str(stepArgs, "session_id") == "" {
			stepArgs["session_id"] = sid
		}
		if includeNoise {
			stepArgs["include_noise"] = true
		}

		resAny, err := s.appletAct(ctx, stepArgs)
		if err != nil {
			allOK = false
			results = append(results, map[string]any{
				"step_index": idx,
				"action":     str(stepArgs, "action"),
				"ok":         false,
				"error":      err.Error(),
			})
			if stopOnError {
				break
			}
			continue
		}
		resMap, _ := resAny.(map[string]any)
		stepOK, _ := resMap["ok"].(bool)
		if stepOK {
			succeeded++
		} else {
			allOK = false
		}

		compact := map[string]any{
			"step_index": idx,
			"action":     str(stepArgs, "action"),
			"ok":         stepOK,
			"elapsed_ms": resMap["elapsed_ms"],
			"detail":     resMap["detail"],
		}
		if errText := str(resMap, "error"); errText != "" {
			compact["error"] = errText
		}
		if code := str(resMap, "code"); code != "" {
			compact["code"] = code
		}
		if hint := str(resMap, "hint"); hint != "" {
			compact["hint"] = hint
		}
		if ct, ok := resMap["causal_trace"].(map[string]any); ok {
			if rm, ok := ct["route"].(map[string]any); ok {
				if routeStart == "" {
					routeStart = str(rm, "before")
				}
				if ra := str(rm, "after"); ra != "" {
					routeEnd = ra
					compact["route_after"] = ra
				}
				if ch, _ := rm["changed"].(bool); ch {
					compact["route_changed"] = true
				}
			}
			if nr, ok := ct["new_requests"].([]any); ok {
				compact["new_requests_count"] = len(nr)
				for _, item := range nr {
					if m, ok := item.(map[string]any); ok {
						rid := str(m, "request_id")
						if rid != "" && seenReqIDs[rid] {
							continue
						}
						if rid != "" {
							seenReqIDs[rid] = true
						}
						if len(allNewReqs) < 40 {
							allNewReqs = append(allNewReqs, m)
						}
					}
				}
			}
			totalNoise += integer(ct, "filtered_noise_requests")
			if dlgs, ok := ct["dialogs"].([]any); ok {
				for _, d := range dlgs {
					if len(allDialogs) < 20 {
						allDialogs = append(allDialogs, d)
					}
				}
			}
		}
		results = append(results, compact)
		if !stepOK && stopOnError {
			break
		}
	}

	out := map[string]any{
		"ok":                      allOK,
		"session_id":              sid,
		"appid":                   appid,
		"steps_total":             len(rawSteps),
		"steps_executed":          len(results),
		"steps_succeeded":         succeeded,
		"elapsed_ms":              time.Since(started).Milliseconds(),
		"route":                   map[string]any{"start": routeStart, "end": routeEnd, "changed": routeStart != routeEnd},
		"all_new_requests":        allNewReqs,
		"total_filtered_noise":    totalNoise,
		"all_dialogs":             allDialogs,
		"results":                 results,
	}

	switch afterMode {
	case "light", "ui", "full":
		if ins, err := s.appletInspect(ctx, map[string]any{"session_id": sid, "depth": afterMode}); err == nil {
			out["after_inspect"] = ins
		}
	case "screenshot":
		if sh, err := s.appletScreenshot(ctx, map[string]any{"session_id": sid, "mode": "window", "grid": boolean(args, "grid")}); err == nil {
			out["after_screenshot"] = sh
		}
	}
	return out, nil
}

// summarizeBusinessEndpoints groups persisted network records by (method, host,
// path), filtering static assets, analytics telemetry, and non-HTTP/empty URLs
// by default. Invariant: kept + filtered == len(records), and sum(breakdown) == filtered.
func summarizeBusinessEndpoints(records []netdb.Record, includeNoise bool, maxEndpoints int) ([]map[string]any, int, int, map[string]int) {
	if maxEndpoints <= 0 {
		maxEndpoints = 40
	}
	type agg struct {
		method    string
		host      string
		path      string
		reqType   string
		count     int
		statuses  map[int]bool
		sampleID  string
		sampleURL string
	}
	groups := map[string]*agg{}
	order := []string{}
	breakdown := map[string]int{}
	kept := 0
	filtered := 0
	for _, r := range records {
		if r.URL == "" {
			filtered++
			breakdown["empty_or_non_http"]++
			continue
		}
		if !includeNoise {
			if cat := noiseCategory(r.URL, r.ResourceType); cat != "" {
				filtered++
				breakdown[cat]++
				continue
			}
		}
		u, err := url.Parse(r.URL)
		if err != nil || (!includeNoise && (u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "")) {
			filtered++
			breakdown["empty_or_non_http"]++
			continue
		}
		method := strings.ToUpper(strings.TrimSpace(r.Method))
		if method == "" {
			method = "GET"
		}
		host := strings.ToLower(u.Hostname())
		if host == "" {
			host = u.Scheme
		}
		p := u.Path
		if p == "" {
			p = "/"
		}
		key := method + " " + host + p
		g, exists := groups[key]
		if !exists {
			g = &agg{
				method:    method,
				host:      host,
				path:      p,
				reqType:   r.ResourceType,
				statuses:  map[int]bool{},
				sampleID:  r.RequestID,
				sampleURL: r.URL,
			}
			groups[key] = g
			order = append(order, key)
		}
		g.count++
		kept++
		if r.Status > 0 {
			g.statuses[r.Status] = true
		}
		if g.reqType == "" && r.ResourceType != "" {
			g.reqType = r.ResourceType
		}
	}
	sort.Slice(order, func(i, j int) bool {
		gi, gj := groups[order[i]], groups[order[j]]
		if gi.count != gj.count {
			return gi.count > gj.count
		}
		return order[i] < order[j]
	})
	if len(order) > maxEndpoints {
		order = order[:maxEndpoints]
	}
	out := make([]map[string]any, 0, len(order))
	for _, k := range order {
		g := groups[k]
		sts := make([]int, 0, len(g.statuses))
		for st := range g.statuses {
			sts = append(sts, st)
		}
		sort.Ints(sts)
		out = append(out, map[string]any{
			"method":            g.method,
			"host":              g.host,
			"path":              g.path,
			"type":              g.reqType,
			"count":             g.count,
			"statuses":          sts,
			"sample_request_id": g.sampleID,
			"sample_url":        g.sampleURL,
		})
	}
	return out, kept, filtered, breakdown
}

// appletRecon delivers a one-shot combined intelligence snapshot (live runtime
// inspect + UI elements + source readiness + static page_map + deduplicated
// business API surface), collapsing 5+ cold-start recon calls into 1.
func (s *Service) appletRecon(ctx context.Context, args map[string]any) (any, error) {
	conn, ws, sid, appid := s.resolveAutomationTarget(ctx, args)
	if conn == nil {
		return s.sessionUnavailableResponse(sid), nil
	}
	started := time.Now()
	includeUI := true
	if b, exists := args["include_ui"].(bool); exists {
		includeUI = b
	}
	includePageMap := true
	if b, exists := args["include_page_map"].(bool); exists {
		includePageMap = b
	}
	maxEndpoints := integer(args, "max_endpoints")
	if maxEndpoints <= 0 {
		maxEndpoints = 40
	}

	depth := "light"
	if includeUI {
		depth = "ui"
	}
	inspectRes, err := s.appletInspect(ctx, map[string]any{
		"session_id":   sid,
		"depth":        depth,
		"max_elements": integer(args, "max_elements"),
	})
	if err != nil {
		return nil, err
	}
	insMap, _ := inspectRes.(map[string]any)
	if appid == "" && insMap != nil {
		appid = str(insMap, "appid")
	}

	// Collect fresh network events and build deduplicated business API surface.
	endpoints := []map[string]any{}
	filteredBreakdown := map[string]int{}
	sampledRequests := 0
	keptRequests := 0
	filteredNoise := 0
	totalCaptured := 0
	if store := s.networkStore(); store != nil {
		if netTool := s.networkFor(conn, ws); netTool != nil {
			_, _ = netTool.Call(ctx, s, map[string]any{"action": "list", "session_id": sid, "limit": 1})
		}
		recs, total, lerr := store.List(ctx, netdb.Query{
			SessionID: sid,
			Limit:     500,
			Desc:      true,
		})
		if lerr == nil {
			totalCaptured = total
			sampledRequests = len(recs)
			endpoints, keptRequests, filteredNoise, filteredBreakdown = summarizeBusinessEndpoints(recs, boolean(args, "include_noise"), maxEndpoints)
		}
	}

	// Also surface native wx.request / wx.cloud.callFunction endpoints captured by
	// wxapi/cloud hooks, since WeChat native network calls can bypass Chromium Network.
	var nativeAudit struct {
		WXRequests     []map[string]any `json:"wx_requests"`
		CloudFunctions []string         `json:"cloud_functions"`
	}
	_ = evalJSON(ctx, conn, 0, `(() => {
  const out = { wx_requests: [], cloud_functions: [] };
  try {
    const wa = window.__wmpfWxAudit;
    if (wa && Array.isArray(wa.calls)) {
      const seen = new Set();
      for (const c of wa.calls) {
        const u = c && c.args && c.args.url;
        if (typeof u === 'string' && u && !seen.has(u) && out.wx_requests.length < 30) {
          seen.add(u);
          out.wx_requests.push({ api: c.api || '', method: (c.args && c.args.method) || 'GET', url: u, statusCode: c.statusCode || null });
        }
      }
    }
  } catch (e) {}
  try {
    const ca = window.__wmpfCloudAudit;
    if (ca && Array.isArray(ca.calls)) {
      const seen = new Set();
      for (const c of ca.calls) {
        if (c && c.name && !seen.has(c.name) && out.cloud_functions.length < 30) {
          seen.add(c.name);
          out.cloud_functions.push(c.name);
        }
      }
    }
  } catch (e) {}
  return out;
})()`, false, &nativeAudit)

	// Attach L0/L1/L2 source readiness + static page_map if already unpacked.
	var packages []app.Package
	if appid != "" {
		if pk, perr := app.ListPackages(ctx, s.Paths, appid); perr == nil {
			packages = pk
		}
	}
	readiness := s.sourceReadiness(ctx, args, appid, packages)

	apiSurface := map[string]any{
		"total_captured":          totalCaptured,
		"sampled_requests":        sampledRequests,
		"kept_requests":           keptRequests,
		"filtered_noise_requests": filteredNoise,
		"filtered_breakdown":      filteredBreakdown,
		"unique_endpoints":        len(endpoints),
		"endpoints":               endpoints,
	}
	if len(nativeAudit.WXRequests) > 0 {
		apiSurface["wx_request_endpoints"] = nativeAudit.WXRequests
	}
	if len(nativeAudit.CloudFunctions) > 0 {
		apiSurface["cloud_functions"] = nativeAudit.CloudFunctions
	}
	if keptRequests == 0 && len(nativeAudit.WXRequests) == 0 && len(nativeAudit.CloudFunctions) == 0 {
		apiSurface["note"] = "当前 Chromium Network 仅捕获静态/框架资源（见 filtered_breakdown）；若业务走原生 wx.request/云函数，可先启 wxapi.capture/cloud.capture 或执行业务操作后再查"
	}

	out := map[string]any{
		"ok":               true,
		"session_id":       sid,
		"appid":            appid,
		"elapsed_ms":       time.Since(started).Milliseconds(),
		"inspect":          insMap,
		"source_readiness": readiness,
		"api_surface":      apiSurface,
	}
	if includePageMap && appid != "" {
		if dir := s.findNewestUnpackedDir(appid); dir != "" {
			if pm, perr := source.BuildPageMap(dir, 60); perr == nil {
				out["page_map_dir"] = dir
				out["page_map"] = pm
			}
		}
	}
	return out, nil
}
