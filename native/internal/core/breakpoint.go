package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"wmpfworkbench/internal/cdp"
)

// BreakpointTool wraps the CDP Debugger domain into a small, discoverable
// tool. All commands are plain CDP; the value here is per-connection state,
// safe ordering and friendly errors, not new protocol features.
//
// State is keyed by the active *cdp.Session: a bridge reconnect produces a new
// session and resets cursor/pause state, because CDP event cursors are bound to
// one connection and breakpoints belong to the connection that created them.
type BreakpointTool struct {
	mu          sync.Mutex
	boundConn   *cdp.Session
	connKey     string
	cursor      string
	paused      bool
	lastFrames  []any
	breakpoints map[string]map[string]any // breakpointId -> info
	snapshots   map[string]*bpSnapshot    // snapshotId -> captured pause state
	snapOrder   []string
	pauseTimer  *time.Timer
	autoResumed bool
}

// bpSnapshot keeps a paused stack and its variables so they stay readable after
// resume (CDP objectIds become invalid once execution continues).
type bpSnapshot struct {
	ID        string
	TakenAt   time.Time
	Reason    string
	Frames    []any
	Variables []any
}

func newBreakpointTool() *BreakpointTool {
	return &BreakpointTool{breakpoints: map[string]map[string]any{},
		snapshots: map[string]*bpSnapshot{}}
}

var sourceURLSafe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// state returns the state for the given connection, resetting it when the
// connection changed (reconnect or session switch). Callers must not call it
// while holding t.mu.
func (t *BreakpointTool) state(conn *cdp.Session) (cursor string, paused bool, frames []any) {
	key := ""
	if conn != nil {
		key = fmt.Sprintf("%p", conn)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.connKey != key {
		t.connKey = key
		t.cursor, t.paused, t.lastFrames = "", false, nil
		// Breakpoints belong to the connection that created them.
		t.breakpoints = map[string]map[string]any{}
	}
	return t.cursor, t.paused, t.lastFrames
}

func (t *BreakpointTool) saveCursor(conn *cdp.Session, cursor string) {
	t.state(conn)
	if cursor != "" {
		t.mu.Lock()
		t.cursor = cursor
		t.mu.Unlock()
	}
}

const defaultPauseWatchdog = 60 * time.Second

func (t *BreakpointTool) stopPauseTimerLocked() {
	if t.pauseTimer != nil {
		t.pauseTimer.Stop()
		t.pauseTimer = nil
	}
}

func (t *BreakpointTool) savePause(conn *cdp.Session, cursor string, frames []any) {
	t.state(conn)
	t.mu.Lock()
	t.cursor = cursor
	if len(frames) > 0 {
		t.paused = true
		t.autoResumed = false
		t.lastFrames = frames
		t.stopPauseTimerLocked()
		c := conn
		t.pauseTimer = time.AfterFunc(defaultPauseWatchdog, func() {
			t.mu.Lock()
			if !t.paused || t.boundConn != c && t.connKey != fmt.Sprintf("%p", c) {
				t.mu.Unlock()
				return
			}
			t.paused = false
			t.lastFrames = nil
			t.autoResumed = true
			t.pauseTimer = nil
			t.mu.Unlock()
			if c != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_, _ = sendOnConn(ctx, c, "Debugger.resume", nil)
				cancel()
			}
		})
	}
	t.mu.Unlock()
}

func (t *BreakpointTool) clearPause(conn *cdp.Session) {
	t.state(conn)
	t.mu.Lock()
	t.stopPauseTimerLocked()
	t.paused = false
	t.lastFrames = nil
	t.mu.Unlock()
}

func (t *BreakpointTool) Call(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	action := strings.TrimSpace(str(args, "action"))
	if action == "" {
		action = "list"
	}
	switch action {
	case "set_by_name":
		return t.setName(ctx, svc, args)
	case "set_by_script":
		return t.setScript(ctx, svc, args)
	case "hit":
		return t.hit(ctx, svc, args)
	case "step":
		return t.step(ctx, svc, args)
	case "inspect":
		return t.inspect(ctx, svc, args)
	case "resume":
		return t.resume(ctx, svc)
	case "remove":
		return t.remove(ctx, svc, args)
	case "pause_on_exceptions":
		return t.pauseOnExceptions(ctx, svc, args)
	case "evaluate":
		return t.evaluate(ctx, svc, args)
	case "set_variable":
		return t.setVariable(ctx, svc, args)
	case "snapshot":
		return t.readSnapshot(args), nil
	case "snapshots":
		return t.listSnapshots(), nil
	case "list":
		return t.list(svc), nil
	default:
		return map[string]any{"ok": false, "error": "未知 action: " + action}, nil
	}
}

func (t *BreakpointTool) connOf(svc *Service) *cdp.Session {
	if t != nil {
		t.mu.Lock()
		c := t.boundConn
		t.mu.Unlock()
		if c != nil {
			return c
		}
	}
	if svc == nil {
		return nil
	}
	return svc.current()
}

func (t *BreakpointTool) send(ctx context.Context, svc *Service, method string, params map[string]any) (map[string]any, error) {
	return sendOnConn(ctx, t.connOf(svc), method, params)
}

// sendOnConn sends a CDP command on a specific *cdp.Session and returns the
// command's `result` object. Session.Send already unwraps the envelope.
func sendOnConn(ctx context.Context, conn *cdp.Session, method string, params map[string]any) (map[string]any, error) {
	if conn == nil {
		return nil, errors.New("CDP 未连接，先调用 cdp_connect")
	}
	rawParams := "{}"
	if params != nil {
		if b, err := json.Marshal(params); err == nil {
			rawParams = string(b)
		}
	}
	raw, err := conn.Send(ctx, method, json.RawMessage(rawParams), "")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	result := map[string]any{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, fmt.Errorf("%s 响应解析失败: %w", method, err)
		}
	}
	return result, nil
}

// sendDebugger sends a CDP command through the active session and returns the
// command's `result` object. Session.Send already unwraps the envelope.
func sendDebugger(ctx context.Context, svc *Service, method string, params map[string]any) (map[string]any, error) {
	return sendOnConn(ctx, svc.current(), method, params)
}

// urlPattern builds a regex matching "<name>.js" literally. A trailing ".js"
// in name is stripped so "foo.js" does not become "foo\.js\.js".
func urlPattern(name string) string {
	name = strings.TrimSuffix(name, ".js")
	return regexp.QuoteMeta(name) + `\.js`
}

func (t *BreakpointTool) setName(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	name := strings.TrimSpace(str(args, "name"))
	if name == "" || !sourceURLSafe.MatchString(name) {
		return map[string]any{"ok": false, "error": "name 必填，仅允许字母数字 _ . -"}, nil
	}
	line, column := 0, 0
	if v, ok := args["line"]; ok {
		line = intValue(v)
	}
	if v, ok := args["column"]; ok {
		column = intValue(v)
	}
	if line < 0 || column < 0 {
		return map[string]any{"ok": false, "error": "line/column 必须 ≥ 0"}, nil
	}
	conn := t.connOf(svc)
	if conn == nil {
		return map[string]any{"ok": false, "error": "CDP 未连接，先调用 cdp_connect"}, nil
	}
	// Reset stale per-connection state before touching this connection.
	t.state(conn)
	if _, err := t.send(ctx, svc, "Debugger.enable", nil); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	_, _ = t.send(ctx, svc, "Debugger.setSkipAllPauses", map[string]any{"skip": false})
	// Capture the cursor BEFORE running any source: a pause that happens during
	// execution must still be visible to a later hit().
	cursor := ""
	if page, err := conn.Buffer.Read(ctx, cdp.ReadOptions{Limit: 1, Since: "now"}); err == nil {
		cursor = page.NextCursor
		t.saveCursor(conn, cursor)
	}
	// Install the breakpoint before running the source; otherwise the script has
	// already finished and the breakpoint can never be hit.
	params := map[string]any{"urlRegex": urlPattern(name), "lineNumber": line, "columnNumber": column}
	if condition := strings.TrimSpace(str(args, "condition")); condition != "" {
		params["condition"] = condition
	}
	result, err := t.send(ctx, svc, "Debugger.setBreakpointByUrl", params)
	if err != nil {
		return map[string]any{"ok": false, "error": friendlyBreakpointError(err, column)}, nil
	}
	id, _ := result["breakpointId"].(string)
	if id == "" {
		return map[string]any{"ok": false, "error": "断点未创建：运行时未返回 breakpointId"}, nil
	}
	t.mu.Lock()
	t.breakpoints[id] = map[string]any{"id": id, "by": "name", "name": name,
		"line": line, "column": column, "locations": result["locations"],
		"condition": params["condition"], "note": strings.TrimSpace(str(args, "note"))}
	t.mu.Unlock()
	// Execute the source asynchronously: a paused runtime makes Runtime.evaluate
	// block until resume, so this call would otherwise hang the tool.
	launched := false
	if source := strings.TrimSpace(str(args, "source")); source != "" {
		expr := source + "\n//# sourceURL=" + strings.TrimSuffix(name, ".js") + ".js"
		go func() {
			defer func() { _ = recover() }()
			runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			params, _ := json.Marshal(map[string]any{"expression": expr, "returnByValue": true,
				"awaitPromise": false})
			_, _ = conn.Send(runCtx, "Runtime.evaluate", json.RawMessage(params), "")
		}()
		launched = true
	}
	return map[string]any{"ok": true, "breakpoint_id": id, "name": name,
		"line": line, "column": column, "locations": result["locations"],
		"source_launched": launched,
		"hint": "脚本已异步执行；用 action=hit 读取命中栈帧。locations 为空表示同名脚本尚未解析，属正常"}, nil
}

func (t *BreakpointTool) setScript(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	scriptID := strings.TrimSpace(str(args, "script_id"))
	if scriptID == "" {
		return map[string]any{"ok": false, "error": "script_id 必填（从 cdp_scripts 获取）"}, nil
	}
	line, column := 0, 0
	if v, ok := args["line"]; ok {
		line = intValue(v)
	}
	if v, ok := args["column"]; ok {
		column = intValue(v)
	}
	if line < 0 || column < 0 {
		return map[string]any{"ok": false, "error": "line/column 必须 ≥ 0"}, nil
	}
	conn := t.connOf(svc)
	if conn == nil {
		return map[string]any{"ok": false, "error": "CDP 未连接，先调用 cdp_connect"}, nil
	}
	t.state(conn)
	if _, err := t.send(ctx, svc, "Debugger.enable", nil); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	_, _ = t.send(ctx, svc, "Debugger.setSkipAllPauses", map[string]any{"skip": false})
	// Record the cursor so a pause produced by the target script is readable.
	if page, err := conn.Buffer.Read(ctx, cdp.ReadOptions{Limit: 1, Since: "now"}); err == nil {
		t.saveCursor(conn, page.NextCursor)
	}
	params := map[string]any{
		"location": map[string]any{"scriptId": scriptID, "lineNumber": line, "columnNumber": column},
	}
	if condition := strings.TrimSpace(str(args, "condition")); condition != "" {
		params["condition"] = condition
	}
	result, err := t.send(ctx, svc, "Debugger.setBreakpoint", params)
	if err != nil {
		return map[string]any{"ok": false, "error": friendlyBreakpointError(err, column)}, nil
	}
	id, _ := result["breakpointId"].(string)
	if id == "" {
		return map[string]any{"ok": false, "error": "断点未创建：运行时未返回 breakpointId"}, nil
	}
	t.mu.Lock()
	t.breakpoints[id] = map[string]any{"id": id, "by": "script", "script_id": scriptID,
		"line": line, "column": column, "actual_location": result["actualLocation"],
		"condition": params["condition"], "note": strings.TrimSpace(str(args, "note"))}
	t.mu.Unlock()
	return map[string]any{"ok": true, "breakpoint_id": id, "script_id": scriptID,
		"line": line, "column": column, "actual_location": result["actualLocation"]}, nil
}

// hit returns the current pause. If the runtime is already paused it returns
// the existing frames instead of waiting for an event that will never come.
func (t *BreakpointTool) hit(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	conn := t.connOf(svc)
	if conn == nil {
		return map[string]any{"ok": false, "error": "CDP 未连接"}, nil
	}
	cursor, paused, frames := t.state(conn)
	if paused && len(frames) > 0 {
		return map[string]any{"ok": true, "hit": true, "already_paused": true,
			"reason": "still_paused", "call_frames": frames, "hit_by_breakpoint": false,
			"hint": "运行时仍处于暂停状态；用 action=step 步进或 action=resume 恢复"}, nil
	}
	if _, err := t.send(ctx, svc, "Debugger.enable", nil); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	_, _ = t.send(ctx, svc, "Debugger.setSkipAllPauses", map[string]any{"skip": false})
	if cursor == "" {
		page, err := conn.Buffer.Read(ctx, readOpts(args, 0))
		if err != nil {
			return map[string]any{"ok": false, "error": "读取游标失败: " + err.Error()}, nil
		}
		cursor = page.NextCursor
	}
	waitMS := 2000
	if v, ok := args["wait_ms"]; ok {
		waitMS = intValue(v)
	}
	if waitMS < 0 || waitMS > 3000 {
		waitMS = 2000
	}
	page, err := conn.Buffer.Read(ctx, readOpts(map[string]any{
		"method_filter": []any{"Debugger.paused"}, "wait_ms": waitMS, "limit": 3,
		"since": cursor,
	}, waitMS))
	if err != nil {
		if errors.Is(err, cdp.ErrCursor) {
			// The cursor belonged to a previous connection; restart from now.
			if page, rerr := conn.Buffer.Read(ctx, readOpts(map[string]any{"limit": 1, "since": "now"}, 0)); rerr == nil {
				t.saveCursor(conn, page.NextCursor)
				return map[string]any{"ok": false, "error": "断点游标已失效（连接已重连），已重置；请重新 set 后 hit",
					"cursor": page.NextCursor}, nil
			}
		}
		return map[string]any{"ok": false, "error": "等待断点失败: " + err.Error()}, nil
	}
	events := page.Events
	if len(events) == 0 {
		return map[string]any{"ok": false, "error": "等待超时，未命中断点（确认脚本已执行；若已暂停请用 action=resume）",
			"cursor": cursor}, nil
	}
	params, _ := events[len(events)-1]["params"].(map[string]any)
	parsed := parseCallFrames(params["callFrames"])
	if len(parsed) == 0 {
		return map[string]any{"ok": false,
			"error": "收到 paused 事件但调用栈为空，可能因事件体积超过 40KB 被截断；可减少 scope 深度或重试",
			"cursor": page.NextCursor}, nil
	}
	t.savePause(conn, page.NextCursor, parsed)
	hitIDs, _ := params["hitBreakpoints"].([]any)
	counts := t.countHits(hitIDs)
	snapshotID, snapshot := t.captureSnapshot(ctx, svc, parsed, str(params, "reason"))
	return map[string]any{"ok": true, "hit": true, "reason": params["reason"],
		"hit_breakpoints": params["hitBreakpoints"],
		"hit_by_breakpoint": len(hitIDs) > 0,
		"hit_counts":        counts,
		"call_frames":       parsed,
		"snapshot_id":       snapshotID,
		"snapshot":          snapshot,
		"cursor":            page.NextCursor,
		"hint": "用 action=step 步进，action=inspect 读变量，action=resume 恢复；" +
			"本引擎 reason 可能为 other，命中与否以 hit_breakpoints 非空为准；" +
			"snapshot_id 可在 resume 后继续用 action=snapshot 回看"},
		nil
}

// countHits increments per-breakpoint hit counters from CDP hitBreakpoints.
// CDP ids are "scriptId:line:column"; ours are keyed by line:column:name, so
// matching happens on the line/column pair.
func (t *BreakpointTool) countHits(hitBreakpoints []any) map[string]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]int{}
	for _, raw := range hitBreakpoints {
		id, _ := raw.(string)
		line, column := parseCDPBreakpointID(id)
		for key, info := range t.breakpoints {
			if intValue(info["line"]) == line && intValue(info["column"]) == column {
				next := intValue(info["hit_count"]) + 1
				info["hit_count"] = next
				out[key] = next
			}
		}
	}
	return out
}

// parseCDPBreakpointID extracts line/column from "scriptId:line:column".
func parseCDPBreakpointID(id string) (line, column int) {
	parts := strings.Split(id, ":")
	if len(parts) < 3 {
		return 0, 0
	}
	line, _ = strconv.Atoi(strings.TrimSpace(parts[len(parts)-2]))
	column, _ = strconv.Atoi(strings.TrimSpace(parts[len(parts)-1]))
	return line, column
}

// captureSnapshot stores the paused stack and the first few frames' variables
// so they remain readable after resume.
func (t *BreakpointTool) captureSnapshot(ctx context.Context, svc *Service, frames []any, reason string) (string, map[string]any) {
	id := fmt.Sprintf("snap-%d", time.Now().UnixNano())
	variables := []any{}
	limit := 3
	if len(frames) < limit {
		limit = len(frames)
	}
	for i := 0; i < limit; i++ {
		frame, ok := frames[i].(map[string]any)
		if !ok {
			continue
		}
		callFrameID, _ := frame["call_frame_id"].(string)
		if callFrameID == "" {
			continue
		}
		scopes, _ := frame["scopes"].([]any)
		entry := map[string]any{"frame": i, "scopes": []any{}}
		for _, s := range scopes {
			scope, ok := s.(map[string]any)
			if !ok {
				continue
			}
			objectID, _ := scope["object_id"].(string)
			if objectID == "" {
				continue
			}
			result, err := t.send(ctx, svc, "Runtime.getProperties", map[string]any{
				"objectId": objectID, "ownProperties": true,
			})
			if err != nil {
				continue
			}
			props, _ := result["result"].([]any)
			values := []any{}
			for _, p := range props {
				if len(values) >= 20 {
					break
				}
				prop, ok := p.(map[string]any)
				if !ok {
					continue
				}
				row := map[string]any{"name": prop["name"]}
				if v, ok := prop["value"].(map[string]any); ok {
					row["type"] = v["type"]
					if desc, ok := v["description"]; ok {
						row["value"] = desc
					} else if val, ok := v["value"]; ok {
						row["value"] = val
					}
					if oid, ok := v["objectId"].(string); ok {
						row["object_id"] = oid
					}
				}
				values = append(values, row)
			}
			entry["scopes"] = append(entry["scopes"].([]any), map[string]any{
				"type": scope["type"], "variables": values,
			})
		}
		variables = append(variables, entry)
	}
	snap := &bpSnapshot{ID: id, TakenAt: time.Now(), Reason: reason, Frames: frames, Variables: variables}
	t.mu.Lock()
	t.snapshots[id] = snap
	t.snapOrder = append(t.snapOrder, id)
	// Keep the newest 20 snapshots.
	for len(t.snapOrder) > 20 {
		oldest := t.snapOrder[0]
		t.snapOrder = t.snapOrder[1:]
		delete(t.snapshots, oldest)
	}
	t.mu.Unlock()
	return id, map[string]any{"taken_at": snap.TakenAt.UnixMilli(), "frames": len(frames),
		"variables": variables}
}

// readSnapshot returns a stored snapshot by id, or the newest when id is empty.
func (t *BreakpointTool) readSnapshot(args map[string]any) map[string]any {
	id := strings.TrimSpace(str(args, "snapshot_id"))
	t.mu.Lock()
	defer t.mu.Unlock()
	if id == "" && len(t.snapOrder) > 0 {
		id = t.snapOrder[len(t.snapOrder)-1]
	}
	snap, ok := t.snapshots[id]
	if !ok {
		return map[string]any{"ok": false, "error": "快照不存在（最多保留 20 个）", "snapshot_id": id}
	}
	return map[string]any{"ok": true, "snapshot_id": snap.ID,
		"taken_at": snap.TakenAt.UnixMilli(), "reason": snap.Reason,
		"call_frames": snap.Frames, "variables": snap.Variables}
}

func (t *BreakpointTool) listSnapshots() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	items := []any{}
	for _, id := range t.snapOrder {
		snap := t.snapshots[id]
		if snap == nil {
			continue
		}
		items = append(items, map[string]any{"snapshot_id": snap.ID,
			"taken_at": snap.TakenAt.UnixMilli(), "reason": snap.Reason,
			"frames": len(snap.Frames)})
	}
	return map[string]any{"ok": true, "count": len(items), "snapshots": items}
}

func (t *BreakpointTool) step(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	conn := t.connOf(svc)
	if conn == nil {
		return map[string]any{"ok": false, "error": "CDP 未连接"}, nil
	}
	cursor, paused, _ := t.state(conn)
	if !paused {
		return map[string]any{"ok": false,
			"error": "运行时未暂停，无法步进；先用 action=hit 命中断点"}, nil
	}
	direction := strings.TrimSpace(str(args, "direction"))
	if direction == "" {
		direction = "over"
	}
	method := ""
	switch direction {
	case "over":
		method = "Debugger.stepOver"
	case "into":
		method = "Debugger.stepInto"
	case "out":
		method = "Debugger.stepOut"
	default:
		return map[string]any{"ok": false, "error": "direction 只能是 over/into/out"}, nil
	}
	if _, err := t.send(ctx, svc, method, nil); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	page, err := conn.Buffer.Read(ctx, readOpts(map[string]any{
		"method_filter": []any{"Debugger.paused", "Debugger.resumed"},
		"wait_ms": 1500, "limit": 4, "since": cursor,
	}, 1500))
	if err != nil || len(page.Events) == 0 {
		// The step was accepted but no new pause was observed (script ended).
		t.clearPause(conn)
		return map[string]any{"ok": true, "direction": direction, "resumed": true, "paused": false,
			"hint": "未观察到新暂停位置，可能已执行完；用 action=hit 再确认"}, nil
	}
	frames, reason, resumed := []any{}, "", false
	for _, ev := range page.Events {
		if ev["method"] == "Debugger.resumed" {
			resumed = true
			continue
		}
		if ev["method"] == "Debugger.paused" {
			if p, ok := ev["params"].(map[string]any); ok {
				frames = parseCallFrames(p["callFrames"])
				reason, _ = p["reason"].(string)
			}
		}
	}
	if len(frames) > 0 {
		t.savePause(conn, page.NextCursor, frames)
		return map[string]any{"ok": true, "direction": direction, "resumed": resumed,
			"paused": true, "reason": reason, "call_frames": frames,
			"cursor": page.NextCursor}, nil
	}
	t.clearPause(conn)
	return map[string]any{"ok": true, "direction": direction, "resumed": resumed, "paused": false,
		"hint": "步进后未停在新的调用帧（可能已执行完）"}, nil
}

func (t *BreakpointTool) inspect(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	conn := t.connOf(svc)
	if conn == nil {
		return map[string]any{"ok": false, "error": "CDP 未连接"}, nil
	}
	_, _, frames := t.state(conn)
	objectID := strings.TrimSpace(str(args, "object_id"))
	frameIndex := 0
	if v, ok := args["frame"]; ok {
		frameIndex = intValue(v)
	}
	if objectID == "" {
		if len(frames) == 0 {
			return map[string]any{"ok": false,
				"error": "当前没有暂停的调用栈；先用 action=hit 命中断点再 inspect"}, nil
		}
		if frameIndex < 0 || frameIndex >= len(frames) {
			frameIndex = 0
		}
		if frame, ok := frames[frameIndex].(map[string]any); ok {
			objectID = pickScope(frame)
		}
	}
	if objectID == "" {
		return map[string]any{"ok": false, "error": "object_id 必填（从 hit 的 call_frames.scopes 获取）"}, nil
	}
	props, err := t.send(ctx, svc, "Runtime.getProperties", map[string]any{
		"objectId": objectID, "ownProperties": true,
	})
	if err != nil {
		return map[string]any{"ok": false, "error": "读取变量失败（若已 resume，objectId 会失效）: " + err.Error()}, nil
	}
	rows := []any{}
	if list, ok := props["result"].([]any); ok {
		for _, item := range list {
			row, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := row["name"].(string)
			entry := map[string]any{"name": name}
			if value, ok := row["value"].(map[string]any); ok {
				entry["type"] = value["type"]
				entry["description"] = value["description"]
				entry["value"] = value["value"]
			}
			rows = append(rows, entry)
		}
	}
	return map[string]any{"ok": true, "object_id": objectID, "frame": frameIndex, "properties": rows}, nil
}

// pickScope prefers local variables over the script scope (only __filename).
func pickScope(frame map[string]any) string {
	scopes, ok := frame["scopes"].([]any)
	if !ok {
		return ""
	}
	fallback := ""
	for _, item := range scopes {
		scope, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := scope["object_id"].(string)
		if id == "" {
			continue
		}
		switch scope["type"] {
		case "local", "block", "catch", "closure":
			return id
		case "script", "global":
		default:
			if fallback == "" {
				fallback = id
			}
		}
	}
	return fallback
}

func (t *BreakpointTool) resume(ctx context.Context, svc *Service) (any, error) {
	conn := t.connOf(svc)
	if conn == nil {
		return map[string]any{"ok": false, "error": "CDP 未连接"}, nil
	}
	_, was, _ := t.state(conn)
	_, err := t.send(ctx, svc, "Debugger.resume", nil)
	if err != nil {
		if strings.Contains(err.Error(), "while paused") {
			t.clearPause(conn)
			return map[string]any{"ok": true, "resumed": false,
				"note": "运行时未处于暂停状态，无需恢复"}, nil
		}
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.clearPause(conn)
	return map[string]any{"ok": true, "resumed": true, "was_paused": was}, nil
}

// pauseOnExceptions toggles exception breakpoints. state is one of
// none/caught/uncaught/all; omitted state defaults to "all".
func (t *BreakpointTool) pauseOnExceptions(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	state := strings.TrimSpace(str(args, "state"))
	if state == "" {
		state = "all"
	}
	switch state {
	case "none", "caught", "uncaught", "all":
	default:
		return map[string]any{"ok": false, "error": "state 只能是 none/caught/uncaught/all"}, nil
	}
	if _, err := t.send(ctx, svc, "Debugger.enable", nil); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	_, _ = t.send(ctx, svc, "Debugger.setSkipAllPauses", map[string]any{"skip": false})
	if _, err := t.send(ctx, svc, "Debugger.setPauseOnExceptions", map[string]any{"state": state}); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	return map[string]any{"ok": true, "state": state,
		"hint": "异常触发后可用 action=hit 读取暂停栈；用 state=none 关闭"}, nil
}

// evaluate runs an expression in the paused frame's scope. This is how an agent
// actually inspects or calls things at a breakpoint: local variables, closures
// and functions are all reachable, and object results carry an objectId for
// further property expansion.
func (t *BreakpointTool) evaluate(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	conn := t.connOf(svc)
	if conn == nil {
		return map[string]any{"ok": false, "error": "CDP 未连接"}, nil
	}
	_, paused, frames := t.state(conn)
	if !paused || len(frames) == 0 {
		return map[string]any{"ok": false, "error": "运行时未暂停；先用 action=hit 命中断点再求值"}, nil
	}
	frameIndex := 0
	if v, ok := args["frame"]; ok {
		frameIndex = intValue(v)
	}
	if frameIndex < 0 || frameIndex >= len(frames) {
		frameIndex = 0
	}
	frame, _ := frames[frameIndex].(map[string]any)
	callFrameID, _ := frame["call_frame_id"].(string)
	if callFrameID == "" {
		return map[string]any{"ok": false, "error": "该栈帧缺少 call_frame_id"}, nil
	}
	expression := strings.TrimSpace(str(args, "expression"))
	if expression == "" {
		return map[string]any{"ok": false, "error": "expression 必填"}, nil
	}
	result, err := t.send(ctx, svc, "Debugger.evaluateOnCallFrame", map[string]any{
		"callFrameId": callFrameID, "expression": expression,
		"returnByValue": true, "generatePreview": true,
	})
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	out := map[string]any{"ok": true, "frame": frameIndex, "expression": expression}
	if value, ok := result["result"].(map[string]any); ok {
		out["result"] = normalizeRemoteObject(value)
	}
	if exc, ok := result["exceptionDetails"].(map[string]any); ok && exc != nil {
		out["ok"] = false
		out["exception"] = normalizeException(exc)
	}
	return out, nil
}

// setVariable assigns a new value to a paused variable. scope_index is the
// position in the frame's scope chain (0-based), matching the scopes returned
// by hit.
func (t *BreakpointTool) setVariable(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	conn := t.connOf(svc)
	if conn == nil {
		return map[string]any{"ok": false, "error": "CDP 未连接"}, nil
	}
	_, paused, frames := t.state(conn)
	if !paused || len(frames) == 0 {
		return map[string]any{"ok": false, "error": "运行时未暂停；先用 action=hit 命中断点"}, nil
	}
	frameIndex := 0
	if v, ok := args["frame"]; ok {
		frameIndex = intValue(v)
	}
	if frameIndex < 0 || frameIndex >= len(frames) {
		frameIndex = 0
	}
	frame, _ := frames[frameIndex].(map[string]any)
	callFrameID, _ := frame["call_frame_id"].(string)
	if callFrameID == "" {
		return map[string]any{"ok": false, "error": "该栈帧缺少 call_frame_id"}, nil
	}
	variable := strings.TrimSpace(str(args, "variable"))
	if variable == "" {
		return map[string]any{"ok": false, "error": "variable 必填"}, nil
	}
	scopeIndex := 0
	if v, ok := args["scope_index"]; ok {
		scopeIndex = intValue(v)
	}
	rawValue := str(args, "value")
	callArg := map[string]any{"value": decodeLiteral(rawValue)}
	result, err := t.send(ctx, svc, "Debugger.setVariableValue", map[string]any{
		"scopeNumber": scopeIndex, "variableName": variable,
		"newValue": callArg, "callFrameId": callFrameID,
	})
	if err != nil {
		return map[string]any{"ok": false, "error": friendlyVariableError(err)}, nil
	}
	return map[string]any{"ok": true, "frame": frameIndex, "scope_index": scopeIndex,
		"variable": variable, "value": callArg["value"], "result": result}, nil
}

// normalizeRemoteObject turns a CDP RemoteObject into a compact shape.
func normalizeRemoteObject(value map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"type", "subtype", "className", "description", "value", "objectId", "unserializableValue"} {
		if v, ok := value[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}

// normalizeException extracts the useful fields from exceptionDetails.
func normalizeException(exc map[string]any) map[string]any {
	out := map[string]any{}
	if text, ok := exc["text"].(string); ok {
		out["text"] = text
	}
	if line, ok := exc["lineNumber"]; ok {
		out["line"] = line
	}
	if ex, ok := exc["exception"].(map[string]any); ok {
		out["exception"] = normalizeRemoteObject(ex)
	}
	return out
}

// decodeLiteral converts "123"/"true"/"null"/JSON text into a typed value so a
// string assignment of a number does not write a string.
func decodeLiteral(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var decoded any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err == nil {
		return decoded
	}
	return raw
}

func friendlyVariableError(err error) string {
	text := err.Error()
	if strings.Contains(text, "Invalid scope number") || strings.Contains(text, "scope") {
		return "作用域序号无效：scope_index 对应 hit 返回的 scopes 下标（0 开始），local 通常是 0"
	}
	return text
}

func (t *BreakpointTool) remove(ctx context.Context, svc *Service, args map[string]any) (any, error) {
	id := strings.TrimSpace(str(args, "breakpoint_id"))
	if id == "" {
		return map[string]any{"ok": false, "error": "breakpoint_id 必填（从 set_* 或 list 获取）"}, nil
	}
	if _, err := t.send(ctx, svc, "Debugger.removeBreakpoint", map[string]any{"breakpointId": id}); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	t.mu.Lock()
	delete(t.breakpoints, id)
	t.mu.Unlock()
	return map[string]any{"ok": true, "removed": id}, nil
}

func (t *BreakpointTool) list(svc *Service) map[string]any {
	conn := t.connOf(svc)
	if conn != nil {
		t.state(conn) // reset state if the connection changed
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rows := []any{}
	for _, bp := range t.breakpoints {
		rows = append(rows, bp)
	}
	return map[string]any{"ok": true, "breakpoints": rows, "paused": t.paused,
		"note": "仅列出本工具当前连接下的断点；DevTools 面板的断点按 CDP 连接隔离，不会同步。命中判定请看 hit 返回的 hit_breakpoints（reason 可能为 other）"}
}

func parseCallFrames(raw any) []any {
	out := []any{}
	frames, ok := raw.([]any)
	if !ok {
		return out
	}
	for _, item := range frames {
		frame, ok := item.(map[string]any)
		if !ok {
			continue
		}
		row := map[string]any{}
		if id, ok := frame["callFrameId"].(string); ok {
			row["call_frame_id"] = id
		}
		if name, ok := frame["functionName"].(string); ok {
			row["function"] = name
		}
		if loc, ok := frame["location"].(map[string]any); ok {
			row["script_id"] = loc["scriptId"]
			row["line"] = loc["lineNumber"]
			row["column"] = loc["columnNumber"]
		}
		if url, ok := frame["url"].(string); ok && url != "" {
			row["url"] = url
		}
		scopes := []any{}
		if chain, ok := frame["scopeChain"].([]any); ok {
			for idx, s := range chain {
				scope, ok := s.(map[string]any)
				if !ok {
					continue
				}
				entry := map[string]any{"type": scope["type"], "index": idx}
				if name, ok := scope["name"].(string); ok && name != "" {
					entry["name"] = name
				}
				if obj, ok := scope["object"].(map[string]any); ok {
					entry["object_id"] = obj["objectId"]
					entry["description"] = obj["description"]
				}
				scopes = append(scopes, entry)
			}
		}
		row["scopes"] = scopes
		out = append(out, row)
	}
	return out
}

func readOpts(args map[string]any, waitMS int) cdp.ReadOptions {
	methods := []string{}
	if list, ok := args["method_filter"].([]any); ok {
		for _, m := range list {
			if s, ok := m.(string); ok {
				methods = append(methods, s)
			}
		}
	}
	limit := 50
	if v, ok := args["limit"]; ok {
		limit = intValue(v)
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	since, _ := args["since"].(string)
	if v, ok := args["wait_ms"]; ok {
		waitMS = intValue(v)
	}
	if waitMS < 0 || waitMS > 3000 {
		waitMS = 0
	}
	return cdp.ReadOptions{Methods: methods, Limit: limit, Since: since, WaitMS: waitMS, MaxBytes: 40000}
}

func friendlyBreakpointError(err error, column int) string {
	text := err.Error()
	if strings.Contains(text, "Could not resolve breakpoint") {
		return fmt.Sprintf("断点位置无法解析：列 %d 可能超出脚本可执行范围，试试更小的值（如 0 或从 cdp_scripts 确认脚本长度）", column)
	}
	if strings.Contains(text, "Invalid scriptId") || strings.Contains(text, "No script for id") {
		return "脚本 ID 无效：脚本可能已被卸载，重新调用 cdp_scripts 获取最新 script_id"
	}
	return text
}

func intValue(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}
