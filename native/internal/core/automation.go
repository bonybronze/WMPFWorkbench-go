package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"wmpfworkbench/internal/app"
	"wmpfworkbench/internal/cdp"
)

type uiRef struct {
	Ref       string  `json:"ref"`
	FrameName string  `json:"frame_name"`
	Route     string  `json:"route,omitempty"`
	ContextID int     `json:"context_id,omitempty"`
	IsH5      bool    `json:"is_h5,omitempty"`
	WebviewID int     `json:"webview_id,omitempty"`
	PageGen   int     `json:"page_gen"`
	Tag       string  `json:"tag"`
	Role      string  `json:"role"`
	Text      string  `json:"text"`
	OpenType  string  `json:"open_type,omitempty"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	W         float64 `json:"w"`
	H         float64 `json:"h"`
	FrameX    float64 `json:"frame_x"`
	FrameY    float64 `json:"frame_y"`
}

type actionTraceStep struct {
	Step          int            `json:"step"`
	AtMS          int64          `json:"at_ms"`
	Action        string         `json:"action"`
	ParamsSummary map[string]any `json:"params_summary,omitempty"`
	RouteBefore   string         `json:"route_before,omitempty"`
	RouteAfter    string         `json:"route_after,omitempty"`
	RequestIDs    []string       `json:"request_ids,omitempty"`
	Dialogs       []string       `json:"dialogs,omitempty"`
	OK            bool           `json:"ok"`
	Error         string         `json:"error,omitempty"`
	ElapsedMS     int64          `json:"elapsed_ms"`
}

// SessionAutomation owns per-session automation state (element ref table,
// action mutex, causal trace ring, and page generation counter) so concurrent
// mini-programs and multi-agent tasks never cross-contaminate.
type SessionAutomation struct {
	actionMu sync.Mutex
	mu       sync.Mutex
	pageGen  int
	refs     map[string]uiRef
	refOrder []string
	traceSeq int
	trace    []actionTraceStep
}

func newSessionAutomation() *SessionAutomation {
	return &SessionAutomation{
		refs: map[string]uiRef{},
	}
}

func (a *SessionAutomation) setRefs(pageGen int, list []uiRef) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pageGen = pageGen
	a.refs = make(map[string]uiRef, len(list))
	a.refOrder = make([]string, 0, len(list))
	for _, r := range list {
		a.refs[r.Ref] = r
		a.refOrder = append(a.refOrder, r.Ref)
	}
}

func (a *SessionAutomation) getRef(ref string) (uiRef, int, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.refs[ref]
	return r, a.pageGen, ok
}

func (a *SessionAutomation) snapshotRefs() []uiRef {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]uiRef, 0, len(a.refOrder))
	for _, k := range a.refOrder {
		if r, ok := a.refs[k]; ok {
			out = append(out, r)
		}
	}
	return out
}

func (a *SessionAutomation) appendTrace(step actionTraceStep) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.traceSeq++
	step.Step = a.traceSeq
	a.trace = append(a.trace, step)
	if len(a.trace) > 200 {
		a.trace = append([]actionTraceStep(nil), a.trace[len(a.trace)-200:]...)
	}
	return step.Step
}

func (a *SessionAutomation) listTrace(limit int) []actionTraceStep {
	a.mu.Lock()
	defer a.mu.Unlock()
	if limit <= 0 || limit > len(a.trace) {
		limit = len(a.trace)
	}
	start := len(a.trace) - limit
	out := make([]actionTraceStep, limit)
	copy(out, a.trace[start:])
	return out
}

func (a *SessionAutomation) clearTrace() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := len(a.trace)
	a.trace = nil
	return n
}

func (s *Service) automationFor(ws string, conn *cdp.Session) *SessionAutomation {
	key := ws
	if key == "" && conn != nil {
		key = keyOf(conn)
	}
	if key == "" {
		key = "__default__"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.automations == nil {
		s.automations = map[string]*SessionAutomation{}
	}
	a, ok := s.automations[key]
	if !ok {
		a = newSessionAutomation()
		s.automations[key] = a
	}
	return a
}

// evalJSON evaluates expr in conn (optional contextID when > 0) and unmarshals
// the returnByValue result into out.
func evalJSON(ctx context.Context, conn *cdp.Session, contextID int, expr string, awaitPromise bool, out any) error {
	params := map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  awaitPromise,
	}
	if contextID > 0 {
		params["contextId"] = contextID
	}
	raw, err := conn.Send(ctx, "Runtime.evaluate", params, "")
	if err != nil {
		return err
	}
	var env struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	if env.ExceptionDetails != nil {
		msg := env.ExceptionDetails.Text
		if env.ExceptionDetails.Exception != nil && env.ExceptionDetails.Exception.Description != "" {
			msg = env.ExceptionDetails.Exception.Description
		}
		if msg == "" {
			msg = "JS execution exception"
		}
		return fmt.Errorf("eval exception: %s", msg)
	}
	if out == nil || len(env.Result.Value) == 0 || string(env.Result.Value) == "null" {
		return nil
	}
	return json.Unmarshal(env.Result.Value, out)
}

var staticNoiseExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".webp": true, ".gif": true,
	".svg": true, ".ico": true, ".bmp": true, ".avif": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	".css": true, ".mp3": true, ".mp4": true, ".wav": true, ".m4a": true,
}

var analyticsNoiseHosts = []string{
	"badjs.weixinbridge.com",
	"report.weixin.qq.com",
	"api.datanexus.qq.com",
	"aegis.qq.com",
	"beacon.qq.com",
	"h.trace.qq.com",
	"pingjs.qq.com",
	"tcss.qq.com",
	"oth.eve.mdt.qq.com",
	"dp3.qq.com",
	"log.tbs.qq.com",
	"h5.analytics.126.net",
	"hm.baidu.com",
	"mmstat.com",
	"cnzz.com",
	"sensorsdata",
	"growingio.com",
	"umeng.com",
	"wx.qlogo.cn",
	"thirdwx.qlogo.cn",
}

// noiseCategory classifies a request into a human-readable filter bucket
// ("image", "media", "font", "stylesheet", "servicewechat", "analytics",
// "static_asset", or "" for business traffic).
func noiseCategory(rawURL, resourceType string) string {
	rt := strings.ToLower(strings.TrimSpace(resourceType))
	switch rt {
	case "image", "media", "font", "stylesheet":
		return rt
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "servicewechat.com" {
		return "servicewechat"
	}
	for _, nh := range analyticsNoiseHosts {
		if host == nh || strings.HasSuffix(host, "."+nh) || strings.Contains(host, nh) {
			return "analytics"
		}
	}
	pathLower := strings.ToLower(u.Path)
	for ext := range staticNoiseExts {
		if strings.HasSuffix(pathLower, ext) {
			return "static_asset"
		}
	}
	return ""
}

// isNoiseRequest filters static media/font assets and telemetry beacons out of
// causal_trace so agents focus on business API calls without blowing token budgets.
func isNoiseRequest(rawURL, resourceType string) bool {
	return noiseCategory(rawURL, resourceType) != ""
}

func computeDataDiff(before, after map[string]string) map[string]any {
	added := []string{}
	changed := []string{}
	removed := []string{}
	for k, vAfter := range after {
		vBefore, exists := before[k]
		if !exists {
			added = append(added, k)
		} else if vBefore != vAfter {
			changed = append(changed, k)
		}
	}
	for k := range before {
		if _, exists := after[k]; !exists {
			removed = append(removed, k)
		}
	}
	sort.Strings(added)
	sort.Strings(changed)
	sort.Strings(removed)
	return map[string]any{
		"added_keys":   added,
		"changed_keys": changed,
		"removed_keys": removed,
		"has_changes":  len(added)+len(changed)+len(removed) > 0,
	}
}

func (s *Service) resolveAutomationTarget(ctx context.Context, args map[string]any) (*cdp.Session, string, string, string) {
	conn, ws := s.connAndWSForArgs(ctx, args)
	sid := strings.TrimSpace(str(args, "session_id"))
	if sid == "" {
		sid = s.clientDefaultSessionID(ctx)
	}
	appid := ""
	if sid != "" {
		appid = s.sessionActiveAppID(sid)
	}
	if (sid == "" || appid == "") && ws != "" {
		resolvedSID, resolvedApp := s.launchForWS(ws)
		if sid == "" {
			sid = resolvedSID
		}
		if appid == "" {
			appid = resolvedApp
		}
	}
	if appid == "" && sid != "" {
		appid = s.sessionActiveAppID(sid)
	}
	return conn, ws, sid, appid
}

func (s *Service) appletTrace(ctx context.Context, args map[string]any) (any, error) {
	conn, ws, sid, appid := s.resolveAutomationTarget(ctx, args)
	if conn == nil && ws == "" {
		return notConnected(), nil
	}
	auto := s.automationFor(ws, conn)
	action := strings.ToLower(strings.TrimSpace(str(args, "action")))
	if action == "" {
		action = "list"
	}
	switch action {
	case "clear":
		cleared := auto.clearTrace()
		return map[string]any{"ok": true, "session_id": sid, "appid": appid, "cleared": cleared}, nil
	case "export":
		limit := integer(args, "limit")
		if limit <= 0 {
			limit = 200
		}
		steps := auto.listTrace(limit)
		dir := filepath.Join(s.Paths.Data, "desktop", "sessions", sid)
		if sid == "" || !validSessionID(sid) {
			dir = filepath.Join(s.Paths.Out, "traces")
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		outPath := filepath.Join(dir, fmt.Sprintf("trace-%d.json", time.Now().UnixMilli()))
		payload := map[string]any{
			"session_id":  sid,
			"appid":       appid,
			"exported_at": time.Now().Format(time.RFC3339),
			"count":       len(steps),
			"steps":       steps,
		}
		raw, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		if err := os.WriteFile(outPath, raw, 0600); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		return map[string]any{"ok": true, "session_id": sid, "appid": appid, "count": len(steps), "path": outPath}, nil
	case "list":
		limit := integer(args, "limit")
		if limit <= 0 {
			limit = 50
		}
		steps := auto.listTrace(limit)
		return map[string]any{"ok": true, "session_id": sid, "appid": appid, "count": len(steps), "steps": steps}, nil
	default:
		return map[string]any{"ok": false, "error": "未知 action（支持 list / export / clear）: " + action}, nil
	}
}

func (s *Service) findNewestUnpackedDir(appid string) string {
	if s == nil || appid == "" {
		return ""
	}
	candidates := []string{}
	// Prefer L2 full export unpacked directory if present, then L1 decrypted wxapkg dir.
	if s.Config != nil {
		if dir, err := s.exportDir(); err == nil && dir != "" {
			candidates = append(candidates, filepath.Join(dir, appid))
		}
	}
	if s.Paths.Out != "" {
		candidates = append(candidates, filepath.Join(s.Paths.Out, "wxapkg-export", appid))
		candidates = append(candidates, filepath.Join(s.Paths.Out, "wxapkg", appid))
	}
	bestDir := ""
	var bestMod int64
	for _, base := range candidates {
		if _, err := os.Stat(filepath.Join(base, "app.json")); err == nil {
			if info, err := os.Stat(base); err == nil && info.ModTime().UnixNano() > bestMod {
				bestDir, bestMod = base, info.ModTime().UnixNano()
			}
			continue
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			sub := filepath.Join(base, e.Name())
			for _, probe := range []string{sub, filepath.Join(sub, "unpacked")} {
				if _, err := os.Stat(filepath.Join(probe, "app.json")); err == nil {
					if info, err := os.Stat(probe); err == nil && info.ModTime().UnixNano() > bestMod {
						bestDir, bestMod = probe, info.ModTime().UnixNano()
					}
				}
			}
		}
	}
	return bestDir
}

// sourceReadiness reports progressive L0/L1/L2 source availability for appid so
// agents can start dynamic inspection immediately (L0) without waiting for L2.
func (s *Service) sourceReadiness(ctx context.Context, args map[string]any, appid string, packages []app.Package) map[string]any {
	l0Ready := false
	l0Scripts := 0
	if conn := s.connForArgs(ctx, args); conn != nil {
		l0Ready = true
		l0Scripts = len(conn.Buffer.Scripts())
	}
	l1Files := []string{}
	for _, p := range packages {
		if p.File != "" {
			l1Files = append(l1Files, p.File)
		}
	}
	unpackedDir := s.findNewestUnpackedDir(appid)
	l2 := map[string]any{"available": unpackedDir != "", "unpacked_dir": unpackedDir}
	if s.Exports != nil {
		for _, item := range s.Exports.List(10) {
			if tm, ok := item.(map[string]any); ok && str(tm, "appid") == appid {
				l2["latest_task_id"] = str(tm, "task_id")
				l2["latest_task_state"] = str(tm, "state")
				break
			}
		}
	}
	return map[string]any{
		"l0_memory_ready":     l0Ready,
		"l0_loaded_scripts":   l0Scripts,
		"l1_runtime_packages": l1Files,
		"l2_full_export":      l2,
	}
}
