// Package core is shared by MCP and the desktop presentation layer.
package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"wmpfworkbench/contract"
	"wmpfworkbench/internal/account"
	"wmpfworkbench/internal/app"
	"wmpfworkbench/internal/catalog"
	"wmpfworkbench/internal/cdp"
	"wmpfworkbench/internal/config"
	"wmpfworkbench/internal/dumpclient"
	"wmpfworkbench/internal/dynamic"
	"wmpfworkbench/internal/export"
	"wmpfworkbench/internal/hostruntime"
	"wmpfworkbench/internal/launch"
	"wmpfworkbench/internal/loginsvc"
	"wmpfworkbench/internal/netlog"
	"wmpfworkbench/internal/netdb"
	"wmpfworkbench/internal/wechat"
	"wmpfworkbench/internal/source"
	"wmpfworkbench/internal/wxapkg"
)

type Runtime interface {
	Launch(context.Context, string, string, int, *bool) (any, error)
	CloseSession(context.Context, string) (any, error)
	Sessions() []map[string]any
	Close()
}

type sharedHostController interface {
	IsSharedHostSession(sessionID string) bool
	HostControlID(sessionID string) string
	AcquireBridgeJump(ctx context.Context, accountKey string) (func(), error)
	SetRoutePort(sessionID, appid string, targetPort int) error
	ClearRoutePort(sessionID, appid string) error
	SetAppWindowHidden(sessionID, appid string, hidden bool) (bool, error)
	CloseAppletOnHost(sessionID, appid string) (bool, error)
}

func (s *Service) sharedHost() sharedHostController {
	if s == nil || s.Runtime == nil {
		return nil
	}
	sh, _ := s.Runtime.(sharedHostController)
	return sh
}

func (s *Service) hostControlID(sid string) string {
	if sh := s.sharedHost(); sh != nil && sid != "" {
		if cid := sh.HostControlID(sid); cid != "" {
			return cid
		}
	}
	return sid
}

// session IDs are only ever used as a filename fragment. Deny separators,
// drive letters and dot-only names so a caller cannot reach outside TempDir.
var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,128}$`)

func validSessionID(id string) bool {
	return sessionIDPattern.MatchString(id) && id != "." && id != ".."
}

func isTransientNetworkText(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "eof") ||
		strings.Contains(low, "timeout") ||
		strings.Contains(low, "deadline exceeded") ||
		strings.Contains(low, "connection reset") ||
		strings.Contains(low, "连接失败") ||
		strings.Contains(low, "http 5")
}

func recoverableReadyFailure(reason string) bool {
	switch reason {
	case "host_timeout", "repeated_reset", "host_reset", "bad_preload", "preload_only", "login_failed", "watchdog", "observer_failed":
		return true
	default:
		return false
	}
}

func recoverableReadyFailureWithDetail(reason, detail string) bool {
	if recoverableReadyFailure(reason) {
		return true
	}
	return reason == "session_error" && isTransientNetworkText(detail)
}

func launchFailureMeta(reason, errText string) (code string, retriable bool, hint string) {
	if strings.Contains(errText, "已在运行中") {
		return "already_running", false, "该小程序已在运行中，请直接使用返回的 existing_session_id，或调用 launch(appid=..., reuse_if_running=true) 自动复用"
	}
	if isTransientNetworkText(errText) {
		return "upstream_network_timeout", true, "上游应用宝/登录网络瞬断或超时，请稍后重试（或传 force_two_hop=true 走跳板二跳）"
	}
	switch reason {
	case "host_reset", "repeated_reset":
		return "host_reset", true, "共享宿主启动阶段异常重置（已自动驱逐旧宿主），重新调用 launch 即可拉起干净宿主"
	case "host_timeout", "watchdog":
		return "host_timeout", true, "小程序启动等待超时，请重试 launch（网络较慢时可适当重试）"
	case "preload_only", "bad_preload":
		return "preload_only", true, "WMPF 仅进入预加载槽位未拉起目标小程序，请重试 launch"
	case "login_required", "login_kicked":
		return reason, false, "微信登录态失效或被踢，请先调用 login_status 并在桌面 GUI 重新扫码登录"
	case "host_exited":
		return "host_exited", false, "宿主/观测进程提前退出；若在受限沙箱内运行，请先在桌面手动启动主 wmpf-gui.exe 再接入"
	case "observer_failed", "login_failed":
		return reason, true, "观测器或本次自动登录临时失败，请检查账号在线状态后重试 launch"
	default:
		if strings.Contains(errText, "未登录") || strings.Contains(errText, "login_required") {
			return "login_required", false, "请先在桌面 GUI 扫码登录账号后重试"
		}
		return "launch_failed", true, "启动失败，请结合 error 详情排查或重试 launch"
	}
}

func (s *Service) launchListing(ctx context.Context, target string, forceTwoHop bool) (launch.Listing, bool, string) {
	if !app.AppID.MatchString(target) {
		return launch.Listing{AppID: target, State: "invalid", Reason: "appid 格式不合法"}, false, ""
	}
	if forceTwoHop {
		return launch.Listing{AppID: target, State: "unlisted", Reason: "调用方显式指定 force_two_hop=true"}, true, "force_two_hop"
	}
	if s.Listing == nil {
		return launch.Listing{AppID: target, State: "listed", Listed: true}, false, ""
	}
	row, err := s.Listing(ctx, target)
	if err != nil || row.State == "invalid" {
		// Transient YingYongBao network/EOF errors must not block valid launches
		// when a bridge_appid is configured: automatically fall back to two-hop.
		if s.BridgeAppID != "" && app.AppID.MatchString(s.BridgeAppID) {
			reason := "应用宝详情校验瞬时失败，已自动降级二跳"
			if err != nil {
				reason += ": " + err.Error()
			}
			return launch.Listing{AppID: target, State: "unlisted", Reason: reason}, true, reason
		}
		return launch.Listing{AppID: target, State: "invalid", Reason: fmt.Sprint(err)}, false, ""
	}
	return row, row.State == "unlisted", ""
}

func (s *Service) activeAppID() string {
	if _, appid := s.activeLaunch(); appid != "" {
		return appid
	}
	rows := s.Sessions()
	for i := len(rows) - 1; i >= 0; i-- {
		state, _ := rows[i]["state"].(string)
		if state == "closed" || state == "error" {
			continue
		}
		if id, _ := rows[i]["active_appid"].(string); id != "" {
			return id
		}
		if id, _ := rows[i]["appid"].(string); id != "" {
			return id
		}
	}
	return ""
}

// appIDForArgs resolves the target appid from explicit appid, explicit
// session_id (never silently falling back to another session when session_id is
// explicitly given), the calling MCP client's bound default session, or the
// globally selected/active session.
func (s *Service) appIDForArgs(ctx context.Context, args map[string]any) string {
	if id := strings.TrimSpace(str(args, "appid")); id != "" {
		return id
	}
	if sid := strings.TrimSpace(str(args, "session_id")); sid != "" {
		return s.sessionActiveAppID(sid)
	}
	if clientSID := s.clientDefaultSessionID(ctx); clientSID != "" {
		if id := s.sessionActiveAppID(clientSID); id != "" {
			return id
		}
	}
	return s.activeAppID()
}

// resolveRunningSessionID returns the target running session_id for tools that
// accept an optional session_id, preferring explicit session_id, then the
// calling MCP client's bound default session, then the globally selected CDP
// session, then the latest non-closed runtime session.
func (s *Service) resolveRunningSessionID(ctx context.Context, args map[string]any) (string, map[string]any, error) {
	sid := strings.TrimSpace(str(args, "session_id"))
	rows := s.Sessions()
	if sid != "" {
		if !validSessionID(sid) {
			return "", nil, errors.New("session_id 无效")
		}
		for _, row := range rows {
			if str(row, "session_id") == sid {
				state := str(row, "state")
				if state == "closed" || state == "error" {
					return sid, row, errors.New("会话已关闭或处于错误状态")
				}
				return sid, row, nil
			}
		}
		return sid, nil, errors.New("找不到此会话")
	}
	if clientSID := s.clientDefaultSessionID(ctx); clientSID != "" {
		for _, row := range rows {
			if str(row, "session_id") == clientSID {
				state := str(row, "state")
				if state != "closed" && state != "error" {
					return clientSID, row, nil
				}
			}
		}
	}
	if activeSID, _ := s.activeLaunch(); activeSID != "" && validSessionID(activeSID) {
		for _, row := range rows {
			if str(row, "session_id") == activeSID {
				state := str(row, "state")
				if state != "closed" && state != "error" {
					return activeSID, row, nil
				}
			}
		}
	}
	for i := len(rows) - 1; i >= 0; i-- {
		state := str(rows[i], "state")
		if state == "closed" || state == "error" {
			continue
		}
		if id := str(rows[i], "session_id"); id != "" {
			return id, rows[i], nil
		}
	}
	return "", nil, errors.New("当前没有运行中的小程序会话")
}

func (s *Service) listingState(ctx context.Context, id string) (launch.Listing, bool) {
	if id == "" || s.Listing == nil {
		return launch.Listing{AppID: id, State: "listed", Listed: true}, false
	}
	row, err := s.Listing(ctx, id)
	if err != nil || row.State == "invalid" {
		return launch.Listing{AppID: id, State: "invalid"}, false
	}
	return row, row.State == "unlisted"
}

func (s *Service) freshSessionRow(id string) any {
	for _, row := range s.Sessions() {
		if sid, _ := row["session_id"].(string); sid == id {
			return row
		}
	}
	return map[string]any{"session_id": id}
}

func (s *Service) sessionWebsocket(id string) string {
	for _, row := range s.Sessions() {
		if sid, _ := row["session_id"].(string); sid == id {
			state, _ := row["state"].(string)
			if state == "closed" || state == "error" || state == "starting" {
				return ""
			}
			ws, _ := row["cdp_websocket"].(string)
			if ws != "" {
				return ws
			}
			// Two-hop sessions close the bridge applet and clear cdp_websocket,
			// but cdp_port is still reported. Rebuild the ws from that port so
			// SelectSession can switch to such a session instead of silently
			// landing on the active bridge.
			if port := row["cdp_port"]; port != nil {
				switch v := port.(type) {
				case int:
					if v > 0 {
						return fmt.Sprintf("ws://127.0.0.1:%d", v)
					}
				case float64:
					if int(v) > 0 {
						return fmt.Sprintf("ws://127.0.0.1:%d", int(v))
					}
				}
			}
			return ""
		}
	}
	return ""
}

func (s *Service) directJump(ctx context.Context, target string) error {
	return s.directJumpOn(ctx, s.current(), target)
}

func (s *Service) directJumpOn(ctx context.Context, conn *cdp.Session, target string) error {
	if conn == nil {
		return errors.New("CDP 未连接，无法直接跳转")
	}
	expr := fmt.Sprintf(`(() => new Promise(resolve => {
  const frames = [window, ...Array.from(document.querySelectorAll('iframe')).map(f => f.contentWindow).filter(Boolean)];
  for (const w of frames) {
    const b = w.WeixinJSBridge || (w.wx && typeof w.wx.invoke === 'function' ? w.wx : null);
    if (!b || typeof b.invoke !== 'function') continue;
    let settled = false;
    const finish = ok => { if (!settled) { settled = true; resolve({ok: !!ok}); } };
    try {
      b.invoke('navigateToMiniProgram', {appId:%q, envVersion:'release'},
        res => finish(!res || !res.errMsg || res.errMsg.indexOf(':ok') !== -1),
        () => finish(false));
      setTimeout(() => finish(false), 8000);
    } catch (e) { finish(false); }
    return;
  }
  resolve({ok:false});
}))()`, target)
	raw, err := conn.Send(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true}, "")
	if err != nil {
		return err
	}
	var response struct {
		Result struct {
			Value struct {
				OK bool `json:"ok"`
			} `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &response) != nil || !response.Result.Value.OK {
		return errors.New("直接 navigateToMiniProgram 调用失败")
	}
	return nil
}

type readyWaiter interface {
	WaitReady(context.Context, string) (any, error)
}

func waitBudget(ctx context.Context, twoHop, allowRestart bool) (context.Context, context.CancelFunc) {
	const maxAttemptWait = 60 * time.Second
	limit := time.Duration(0)
	if twoHop {
		limit = maxAttemptWait
	}
	if allowRestart {
		if deadline, ok := ctx.Deadline(); ok {
			if rem := time.Until(deadline); rem > 0 {
				half := rem / 2
				if limit == 0 || half < limit {
					limit = half
				}
			}
		}
		if limit == 0 || limit > maxAttemptWait {
			limit = maxAttemptWait
		}
	}
	if limit > 0 {
		return context.WithTimeout(ctx, limit)
	}
	return ctx, func() {}
}

func (s *Service) waitForReady(ctx context.Context, sessionID string, twoHop, allowRestart bool) (any, error) {
	waitCtx, cancel := waitBudget(ctx, twoHop, allowRestart)
	defer cancel()
	if waiter, ok := s.Runtime.(readyWaiter); ok {
		ready, err := waiter.WaitReady(waitCtx, sessionID)
		if err != nil {
			return nil, err
		}
		if twoHop && s.sessionWebsocket(sessionID) == "" {
			return s.waitBridgeReady(waitCtx, sessionID)
		}
		return ready, nil
	}
	if twoHop {
		return s.waitBridgeReady(waitCtx, sessionID)
	}
	return nil, nil
}

func (s *Service) waitBridgeReady(ctx context.Context, sessionID string) (any, error) {
	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		for _, row := range s.Sessions() {
			id, _ := row["session_id"].(string)
			if id != sessionID {
				continue
			}
			setup, _ := row["setup_seen"].(bool)
			cdpOK, _ := row["cdp_ok"].(bool)
			ws, _ := row["cdp_websocket"].(string)
			state, _ := row["state"].(string)
			if (setup || cdpOK) && ws != "" && state == "debug_ready" {
				return row, nil
			}
			if state == "error" || state == "closed" {
				reason, _ := row["ready_failure"].(string)
				if reason == "" {
					reason = "session_error"
				}
				detail, _ := row["error"].(string)
				if detail == "" {
					detail = fmt.Sprintf("桥会话在就绪前已终止（state=%s）", state)
				}
				return nil, &hostruntime.ReadyFailure{Reason: reason, Detail: detail}
			}
		}
		select {
		case <-waitCtx.Done():
			return nil, &hostruntime.ReadyFailure{Reason: "watchdog", Detail: waitCtx.Err().Error()}
		case <-ticker.C:
		}
	}
}

func (s *Service) waitTargetActive(ctx context.Context, sessionID, target string) error {
	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		for _, row := range s.Sessions() {
			id, _ := row["session_id"].(string)
			if id != sessionID {
				continue
			}
			active, _ := row["active_appid"].(string)
			if active == target {
				return nil
			}
			state, _ := row["state"].(string)
			if state == "error" || state == "closed" {
				detail, _ := row["error"].(string)
				if detail != "" {
					return fmt.Errorf("二跳目标 %s 激活前会话已终止（state=%s）: %s", target, state, detail)
				}
				return fmt.Errorf("二跳目标 %s 激活前会话已终止（state=%s）", target, state)
			}
		}
		select {
		case <-waitCtx.Done():
			return waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Service) closeSessionResources(ctx context.Context, sid string) (any, error) {
	if sid == "" || s.Runtime == nil {
		return nil, nil
	}
	closingWS := s.sessionWebsocket(sid)
	if validSessionID(sid) {
		_ = os.Remove(filepath.Join(os.TempDir(), "wmpf-unhide-"+sid+".flag"))
		_ = os.Remove(filepath.Join(os.TempDir(), "wmpf-window-mode-"+sid+".txt"))
		_ = os.Remove(filepath.Join(os.TempDir(), "wmpf-close-bridge-"+sid+".txt"))
		clearNativeJumpHookForSession(sid)
		clearPhoneDialogForSession(sid)
	}
	var closingConn *cdp.Session
	var closingNet *NetworkTool
	var closingFetch *FetchTool
	s.mu.Lock()
	delete(s.twoHop, sid)
	for cid, boundSID := range s.clientSessions {
		if boundSID == sid {
			delete(s.clientSessions, cid)
		}
	}
	if closingWS != "" {
		if s.networks != nil {
			closingNet = s.networks[closingWS]
			delete(s.networks, closingWS)
		}
		if s.fetches != nil {
			closingFetch = s.fetches[closingWS]
			delete(s.fetches, closingWS)
		}
		if s.breakpointsMap != nil {
			delete(s.breakpointsMap, closingWS)
		}
		if s.automations != nil {
			delete(s.automations, closingWS)
		}
	}
	if closingWS != "" && s.cdpPool != nil {
		closingConn = s.cdpPool[closingWS]
		delete(s.cdpPool, closingWS)
		if s.activeWS == closingWS {
			s.activeWS = ""
			s.session = nil
			for ws, conn := range s.cdpPool {
				s.activeWS = ws
				s.session = conn
				break
			}
		}
	}
	s.mu.Unlock()
	if closingFetch != nil {
		closingFetch.Stop()
	}
	if closingNet != nil {
		closingNet.Stop()
	}
	if closingConn != nil {
		closingConn.Close()
	}
	return s.Runtime.CloseSession(ctx, sid)
}

// cleanupFailedSession tears down a session that failed or timed out during
// launch using a fresh bounded context, so cleanup still completes even when
// the caller's launch context has already expired.
func (s *Service) cleanupFailedSession(sid string) {
	if sid == "" || s.Runtime == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = s.closeSessionResources(closeCtx, sid)
}

func (s *Service) rememberTwoHop(sessionID string, hop twoHopSession) {
	s.mu.Lock()
	if s.twoHop == nil {
		s.twoHop = map[string]twoHopSession{}
	}
	s.twoHop[sessionID] = hop
	s.mu.Unlock()
}

func (s *Service) markTwoHop(sessionID string, fn func(*twoHopSession)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hop, ok := s.twoHop[sessionID]
	if !ok {
		return
	}
	fn(&hop)
	s.twoHop[sessionID] = hop
}

func (s *Service) sessionActiveAppID(sessionID string) string {
	s.mu.Lock()
	hop, hasHop := s.twoHop[sessionID]
	s.mu.Unlock()
	if hasHop && hop.TargetActive && hop.RequestedAppID != "" {
		return hop.RequestedAppID
	}
	for _, row := range s.Sessions() {
		if str(row, "session_id") == sessionID {
			if active := str(row, "active_appid"); active != "" {
				return active
			}
			return str(row, "appid")
		}
	}
	if hasHop {
		if hop.TargetActive && hop.RequestedAppID != "" {
			return hop.RequestedAppID
		}
		return hop.LauncherAppID
	}
	return ""
}

// SetSessionWindowHidden toggles visibility of owned mini-program windows for a
// running session via the shared-host per-appid window policy (when available)
// or the legacy worker control files, without restarting the bridge.
func (s *Service) SetSessionWindowHidden(sessionID string, hidden bool) error {
	if !validSessionID(sessionID) {
		return errors.New("session_id 无效")
	}
	if sh := s.sharedHost(); sh != nil && sh.IsSharedHostSession(sessionID) {
		activeApp := s.sessionActiveAppID(sessionID)
		handled, err := sh.SetAppWindowHidden(sessionID, activeApp, hidden)
		if err != nil {
			return err
		}
		if handled {
			s.markTwoHop(sessionID, func(h *twoHopSession) {
				h.TargetRevealed = !hidden
			})
			return nil
		}
	}
	modePath := filepath.Join(os.TempDir(), "wmpf-window-mode-"+sessionID+".txt")
	unhidePath := filepath.Join(os.TempDir(), "wmpf-unhide-"+sessionID+".flag")
	if hidden {
		if err := os.WriteFile(modePath, []byte("hide"), 0600); err != nil {
			return err
		}
		_ = os.Remove(unhidePath)
	} else {
		if err := os.WriteFile(modePath, []byte("show"), 0600); err != nil {
			return err
		}
		if err := os.WriteFile(unhidePath, []byte("1"), 0600); err != nil {
			return err
		}
	}
	if setter, ok := s.Runtime.(interface {
		SetWindowHidden(string, bool) bool
	}); ok {
		setter.SetWindowHidden(sessionID, hidden)
	}
	s.markTwoHop(sessionID, func(h *twoHopSession) {
		h.TargetRevealed = !hidden
	})
	return nil
}

// finishTwoHopWindow closes the hidden bridge applet first and only reveals the
// target mini-program window when the user did not ask to hide it. Waiting
// briefly after CloseApplet lets the bridge HWND close before restoring windows
// so the bridge never flashes on screen.
func (s *Service) finishTwoHopWindow(ctx context.Context, sid string, hop *twoHopSession) {
	closedOnShared := false
	if sh := s.sharedHost(); sh != nil && sh.IsSharedHostSession(sid) {
		if handled, err := sh.CloseAppletOnHost(sid, hop.LauncherAppID); err == nil && handled {
			closedOnShared = true
		}
	}
	if !closedOnShared {
		s.closeBridgeSession(sid, hop.LauncherAppID)
	}
	clearNativeJumpHookForSession(s.hostControlID(sid))
	hop.TargetActive = true
	hop.BridgeClosed = true
	s.markTwoHop(sid, func(h *twoHopSession) {
		h.TargetActive = true
		h.BridgeClosed = true
	})
	if !hop.UserHideWindow {
		timer := time.NewTimer(350 * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
		_ = s.SetSessionWindowHidden(sid, false)
		hop.TargetRevealed = true
	}
	s.markTwoHop(sid, func(h *twoHopSession) {
		h.TargetActive = true
		h.BridgeClosed = true
		h.TargetRevealed = hop.TargetRevealed
	})
}

// closeBridgeSession asks the owned host to call IAppletManagerV3::CloseApplet
// for the launcher appid only. The host watches this file and never closes the
// active target appid.
func (s *Service) closeBridgeSession(sessionID, launcherAppID string) {
	if !validSessionID(sessionID) || launcherAppID == "" {
		return
	}
	path := filepath.Join(os.TempDir(), "wmpf-close-bridge-"+sessionID+".txt")
	_ = os.WriteFile(path, []byte(launcherAppID), 0600)
}

func (s *Service) scanRun(ctx context.Context, args map[string]any) (any, error) {
	root := strings.TrimSpace(str(args, "path"))
	appid, version := "", ""
	if root == "" {
		appid = s.appIDForArgs(ctx, args)
		if appid == "" {
			return map[string]any{"ok": false, "reason": "当前没有打开的小程序，无法确定扫描目标"}, nil
		}
		base := filepath.Join(s.Paths.Out, "wxapkg", appid)
		entries, err := os.ReadDir(base)
		if err == nil {
			var newest os.DirEntry
			var newestTime int64
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				info, err := entry.Info()
				if err != nil {
					continue
				}
				if newest == nil || info.ModTime().UnixNano() > newestTime {
					newest, newestTime = entry, info.ModTime().UnixNano()
				}
			}
			if newest != nil {
				version = newest.Name()
				root = filepath.Join(base, version)
			}
		}
		if root == "" {
			task := s.Jobs.Start(wxapkg.Options{AppID: appid, Source: "runtime_profile", Timeout: 180})
			return map[string]any{"ok": false, "action": "decrypt_started", "appid": appid, "task": task,
				"message": "当前小程序尚未还原源码，已自动提交解密任务；完成后再点击扫描。"}, nil
		}
	}
	result, err := s.Dynamic.ScanRun(map[string]any{"path": root, "appid": appid, "version": version})
	if err != nil {
		return nil, err
	}
	if row, ok := result.(map[string]any); ok {
		if appid != "" {
			row["target_appid"] = appid
		}
		if version != "" {
			row["target_version"] = version
		}
		row["target_path"] = root
	}
	return result, nil
}

func annotateLaunch(row any, target string, hop twoHopSession) any {
	obj, ok := row.(map[string]any)
	if !ok {
		obj = map[string]any{}
	}
	active, _ := obj["active_appid"].(string)
	obj["appid"] = target
	obj["requested_appid"] = target
	obj["active_appid"] = active
	obj["jumped"] = active == target
	obj["launch_mode"] = "two_hop"
	obj["listing_state"] = hop.ListingState
	obj["bridge_hidden"] = hop.BridgeHidden
	obj["bridge_closed"] = hop.BridgeClosed
	obj["requested_hide_window"] = hop.UserHideWindow
	if hop.TargetActive {
		obj["hide_window"] = !hop.TargetRevealed
	}
	return obj
}

type twoHopSession struct {
	RequestedAppID string
	LauncherAppID  string
	ListingState   string
	TargetActive   bool
	BridgeHidden   bool
	BridgeClosed   bool
	UserHideWindow bool
	TargetRevealed bool
}

type Service struct {
	Paths    app.Paths
	Config   *config.Store
	Account  *account.Client
	Local    *catalog.Local
	Online   *catalog.Online
	Wechat   *wechat.Searcher
	Jobs     *wxapkg.Manager
	LoginSvc *loginsvc.Manager
	Dump     *dumpclient.Client
	Exports  *export.Manager
	Dynamic  *dynamic.Manager
	Runtime  Runtime
	// RemoteHome and DumpWorkspace are resolved at construction and exposed for
	// login diagnostics. Credentials are never stored here.
	RemoteHome    string
	DumpWorkspace string
	// Listing classifies an appid as YingYongBao-listed or not. Tests replace it.
	Listing func(context.Context, string) (launch.Listing, error)
	// BridgeAppID is the listed appid used as an invisible jump launcher.
	BridgeAppID string
	twoHop      map[string]twoHopSession
	mu          sync.Mutex
	// lastQRIdentity caches the identity returned by the confirmed QR poll;
	// the final confirm step must not re-poll (the session is consumed).
	lastQRIdentity map[string]any
	// lastAccountCheck records when the user explicitly checked the account.
	// The sidecar's lastRefreshAt only changes on token refresh, not on a
	// manual check, so the GUI's "最近检查" column needs its own timestamp.
	lastAccountCheck time.Time
	connection       sync.Mutex
	session          *cdp.Session
	cdpPool          map[string]*cdp.Session
	activeWS         string
	clientSessions   map[string]string
	// cdpUA caches the user-agent reported by each bridge so a reused
	// connection can answer cdp_connect without another round-trip.
	cdpUA map[string]any
	// connectionCheck is replaced in tests to fake bridge liveness.
	connectionCheck func(*cdp.Session) bool
	// breakpoints manages the cdp.breakpoint tool state (breakpoint ids,
	// event cursor and pause state). It is independent of CDP connections.
	breakpoints    *BreakpointTool
	fetch          *FetchTool
	network        *NetworkTool
	breakpointsMap map[string]*BreakpointTool
	fetches        map[string]*FetchTool
	networks       map[string]*NetworkTool
	automations    map[string]*SessionAutomation
	netDB          *netdb.Store
	maintStop      chan struct{}
}

func New(p app.Paths) *Service {
	path := os.Getenv("WMPF_CONSOLE_CONFIG")
	if path == "" {
		path = filepath.Join(p.Data, "desktop", "config.json")
	}
	cfg := config.New(path)
	cv, _ := cfg.Read()
	remoteHome := config.String(cv, "remote_home")
	if remoteHome == "" {
		remoteHome = os.Getenv("WXAPKG_REMOTE_HOME")
	}
	if remoteHome == "" {
		remoteHome = filepath.Join(p.Data, "desktop", "remote")
	}
	if os.Getenv("WXAPKG_REMOTE_HOME") == "" {
		_ = os.Setenv("WXAPKG_REMOTE_HOME", remoteHome)
	}
	_ = account.MigrateDumpRemoteHome(remoteHome)
	a := account.New(cfg)
	tool := filepath.Join(p.Root, "build", "wxapkg-offline.exe")
	if v := os.Getenv("WMPF_WXAPKG_TOOL"); v != "" {
		tool = v
	}
	// wxapkg-dump sidecar for login + arbitrary package export. Values are read
	// at construction; runtime changes (ports/paths) take effect after restart.
	dumpPort := config.Int(cv, "dump_port")
	if dumpPort < 1 || dumpPort > 65535 {
		dumpPort = 8788
	}
	workspace := config.String(cv, "dump_workspace")
	if workspace == "" {
		workspace = filepath.Join(p.Data, "desktop", "workspace")
	}
	_ = os.MkdirAll(workspace, 0700)
	dump := dumpclient.New(dumpclient.Options{
		BaseURL:    fmt.Sprintf("http://127.0.0.1:%d", dumpPort),
		ExePath:    config.String(cv, "dump_exe"),
		Workspace:  workspace,
		RemoteHome: remoteHome,
		AdminKey:   config.String(cv, "dump_admin_key"),
		AutoStart:  true,
		ManagedDir: filepath.Join(p.Data, "bin"),
	})
	launchClient := launch.New(a)
	runtimeManager := hostruntime.New(p, cfg, a)
	svc := &Service{Paths: p, Config: cfg, Account: a, Local: catalog.NewLocal(p), Online: catalog.NewOnline(a), Wechat: &wechat.Searcher{Exe: wechat.Locate(p.Data), Store: remoteHome}, Jobs: wxapkg.New(p, tool), LoginSvc: loginsvc.New(p, cfg), Dump: dump, Exports: export.New(dump), Runtime: runtimeManager, RemoteHome: remoteHome, DumpWorkspace: workspace, twoHop: map[string]twoHopSession{}, breakpoints: newBreakpointTool(), fetch: newFetchTool(), network: newNetworkTool(), breakpointsMap: map[string]*BreakpointTool{}, fetches: map[string]*FetchTool{}, networks: map[string]*NetworkTool{}, automations: map[string]*SessionAutomation{}}
	if store, err := netdb.Open(filepath.Join(p.Data, "desktop", "network.db")); err == nil {
		svc.netDB = store
		svc.maintStop = make(chan struct{})
		// Capture data is bounded two ways: drop anything older than seven days
		// and keep at most netMaxRequests rows. Re-checked every hour so a long
		// running GUI cannot grow the database without limit.
		go func(stop <-chan struct{}) {
			prune := func() {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				_ = store.Cleanup(ctx, time.Now().Add(-7*24*time.Hour))
				_ = store.CleanupWSFrames(ctx, time.Now().Add(-7*24*time.Hour))
				_ = store.CleanupSearchCache(ctx, time.Now().Add(-24*time.Hour))
				_, _ = store.TrimToLimit(ctx, netMaxRequests)
			}
			prune()
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					prune()
				case <-stop:
					return
				}
			}
		}(svc.maintStop)
	}
	svc.Listing = launchClient.ClassifyApp
	svc.Dynamic = dynamic.New(filepath.Join(p.Data, "desktop", "dynamic"), func() dynamic.CDP {
		session := svc.current()
		if session == nil {
			return nil
		}
		return session
	})
	runtimeManager.OnSetupSession = func(ctx context.Context, sessionID, appid string) {
		defer func() { _ = recover() }()
		// Apply the android-mode flag before the wrapper is installed, so a
		// fresh session starts on the value the GUI checkbox / config carries.
		svc.syncAndroidFlag()
		if svc.Dynamic == nil {
			return
		}
		ws := svc.sessionWebsocket(sessionID)
		if ws == "" {
			return
		}
		dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := svc.ensureSessionConn(dialCtx, ws)
		cancel()
		if err != nil || conn == nil {
			return
		}
		dyn := svc.Dynamic.WithCDP(conn)
		_, _ = dyn.PlatformSpoofInstall(ctx, platformTargetFromFlag())
		_, _ = dyn.UserscriptReloadFor(ctx, appid)
		_, _ = dyn.CloudInstall(ctx)
		_, _ = dyn.WxapiCapture(ctx, map[string]any{"request": true, "storage": true, "bridge": true})
	}
	// Materialise the default switch (ON) once at startup so a launch that never
	// touches the GUI, e.g. a bare MCP client, still opens applets as Android.
	svc.syncAndroidMode(context.Background())
	svc.BridgeAppID = config.String(cv, "bridge_appid")
	if svc.BridgeAppID == "" {
		svc.BridgeAppID = "wx1644df8e4fe6f725"
	}
	return svc
}
func (s *Service) Close() {
	s.mu.Lock()
	maintStop := s.maintStop
	s.maintStop = nil
	store := s.netDB
	s.netDB = nil
	toClose := []*cdp.Session{}
	seen := map[*cdp.Session]bool{}
	for _, conn := range s.cdpPool {
		if conn != nil && !seen[conn] {
			seen[conn] = true
			toClose = append(toClose, conn)
		}
	}
	if s.session != nil && !seen[s.session] {
		toClose = append(toClose, s.session)
	}
	var allNets []*NetworkTool
	var allFetches []*FetchTool
	for _, n := range s.networks {
		if n != nil {
			allNets = append(allNets, n)
		}
	}
	for _, f := range s.fetches {
		if f != nil {
			allFetches = append(allFetches, f)
		}
	}
	s.networks = nil
	s.fetches = nil
	s.breakpointsMap = nil
	s.automations = nil
	s.cdpPool = nil
	s.session = nil
	s.activeWS = ""
	s.mu.Unlock()
	if maintStop != nil {
		close(maintStop)
	}
	for _, f := range allFetches {
		f.Stop()
	}
	for _, n := range allNets {
		n.Stop()
	}
	if s.fetch != nil {
		s.fetch.Stop()
	}
	if s.network != nil {
		s.network.Stop()
	}
	if store != nil {
		_ = store.Close()
	}
	for _, conn := range toClose {
		conn.Close()
	}
	if s.Runtime != nil {
		s.Runtime.Close()
	}
	if s.Dump != nil {
		s.Dump.Stop()
	}
	if s.Jobs != nil {
		s.Jobs.Close()
	}
	if s.LoginSvc != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = s.LoginSvc.Stop(stopCtx)
		cancel()
	}
}
func (s *Service) Sessions() []map[string]any {
	rows := []map[string]any{}
	if s.Runtime != nil {
		rows = s.Runtime.Sessions()
	}
	s.mu.Lock()
	twoHop := map[string]twoHopSession{}
	for id, hop := range s.twoHop {
		twoHop[id] = hop
	}
	s.mu.Unlock()
	for _, row := range rows {
		id, _ := row["session_id"].(string)
		hop, ok := twoHop[id]
		if !ok {
			continue
		}
		active, _ := row["active_appid"].(string)
		targetActive := active == hop.RequestedAppID
		display := any(hop.LauncherAppID)
		if targetActive {
			display = hop.RequestedAppID
		}
		row["appid"] = display
		row["requested_appid"] = hop.RequestedAppID
		row["active_appid"] = active
		row["launch_mode"] = "two_hop"
		row["listing_state"] = hop.ListingState
		row["jumped"] = targetActive
		row["bridge_hidden"] = hop.BridgeHidden
		row["bridge_closed"] = hop.BridgeClosed
		row["requested_hide_window"] = hop.UserHideWindow
	}
	return rows
}
func str(args map[string]any, key string) string { v, _ := args[key].(string); return v }
func integer(args map[string]any, key string) int {
	switch n := args[key].(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}
func boolean(args map[string]any, key string) bool { b, _ := args[key].(bool); return b }
func (s *Service) current() *cdp.Session { s.mu.Lock(); defer s.mu.Unlock(); return s.session }

// networkStore returns the SQLite-backed network recorder, if it opened.
func (s *Service) networkStore() *netdb.Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.netDB
}

// activeSessionKey identifies the current bridge connection for record grouping.
func (s *Service) activeSessionKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeWS
}

// activeLaunch returns the running session id and appid for the active bridge.
// Falls back to the bridge address when no session row matches.
func (s *Service) activeLaunch() (string, string) {
	return s.launchForWS(s.activeSessionKey())
}

// launchForWS returns the running session id and active appid for a specific
// bridge websocket URL. Always prefers active (non-closed/non-error) sessions
// so a reused loopback port (e.g. after close_runtime(keep_host_warm=true))
// never maps back to an earlier closed session.
func (s *Service) launchForWS(ws string) (string, string) {
	if s.Runtime == nil || ws == "" {
		return ws, ""
	}
	rows := s.Sessions()
	matchRow := func(row map[string]any) bool {
		if row["cdp_websocket"] == ws {
			return true
		}
		if port := integer(row, "cdp_port"); port > 0 && fmt.Sprintf("ws://127.0.0.1:%d", port) == ws {
			return true
		}
		return false
	}
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		st := str(row, "state")
		if st == "closed" || st == "error" {
			continue
		}
		if matchRow(row) {
			appID := str(row, "active_appid")
			if appID == "" {
				appID = str(row, "appid")
			}
			return str(row, "session_id"), appID
		}
	}
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		if matchRow(row) {
			appID := str(row, "active_appid")
			if appID == "" {
				appID = str(row, "appid")
			}
			return str(row, "session_id"), appID
		}
	}
	return ws, ""
}

// ensureSessionConn dials or reuses the pooled CDP connection for ws without
// switching the user's active session when another bridge is already selected.
func (s *Service) ensureSessionConn(ctx context.Context, ws string) (*cdp.Session, error) {
	if ws == "" {
		return nil, errors.New("websocket 地址为空")
	}
	if !isLoopbackCDPURL(ws) {
		return nil, errors.New("CDP 连接仅允许本机回环地址（127.0.0.1 / localhost / ::1）")
	}
	s.connection.Lock()
	defer s.connection.Unlock()
	s.mu.Lock()
	existing := s.cdpPool[ws]
	s.mu.Unlock()
	if existing != nil && s.reusable(ctx, existing) {
		return existing, nil
	}
	conn, err := cdp.Dial(ctx, ws)
	if err != nil {
		return nil, err
	}
	version, err := conn.Send(ctx, "Runtime.evaluate", map[string]any{"expression": "navigator.userAgent", "returnByValue": true}, "")
	if err != nil {
		conn.Close()
		return nil, err
	}
	var response map[string]any
	_ = json.Unmarshal(version, &response)
	result, _ := response["result"].(map[string]any)
	s.mu.Lock()
	if s.cdpPool == nil {
		s.cdpPool = map[string]*cdp.Session{}
	}
	if s.cdpUA == nil {
		s.cdpUA = map[string]any{}
	}
	previous := s.cdpPool[ws]
	s.cdpPool[ws] = conn
	s.cdpUA[ws] = result["value"]
	if s.session == nil {
		s.activeWS = ws
		s.session = conn
	}
	s.mu.Unlock()
	if previous != nil && previous != conn {
		previous.Close()
	}
	return conn, nil
}

// SelectSession switches the active CDP connection to the specified running
// session without closing connections owned by other concurrent bridges.
func (s *Service) SelectSession(ctx context.Context, sid string) (map[string]any, error) {
	ws := s.sessionWebsocket(sid)
	if ws == "" {
		return map[string]any{"ok": false, "session_id": sid, "error": "会话未就绪或不存在"}, nil
	}
	s.mu.Lock()
	existing := s.cdpPool[ws]
	s.mu.Unlock()
	if existing != nil {
		if s.reusable(ctx, existing) {
			s.mu.Lock()
			if s.cdpPool[ws] == existing {
				s.activeWS = ws
				s.session = existing
				s.mu.Unlock()
				return map[string]any{"ok": true, "session_id": sid, "cdp_websocket": ws, "reused": true}, nil
			}
			s.mu.Unlock()
		} else {
			// The pooled bridge is dead (for example a two-hop session whose
			// launcher closed). Drop it outside the lock so other callers are
			// never blocked on network I/O.
			s.mu.Lock()
			if s.cdpPool[ws] == existing {
				delete(s.cdpPool, ws)
			}
			if s.session == existing {
				s.session = nil
				s.activeWS = ""
			}
			s.mu.Unlock()
			existing.Close()
		}
	}
	res, err := s.connect(ctx, ws, "")
	if err != nil {
		return map[string]any{"ok": false, "session_id": sid, "cdp_websocket": ws,
			"error": "会话调试桥不可用（可能已关闭）: " + err.Error()}, nil
	}
	if m, ok := res.(map[string]any); ok {
		m["session_id"] = sid
		m["cdp_websocket"] = ws
		if available, _ := m["ok"].(bool); !available {
			if reason, _ := m["error"].(string); reason != "" {
				m["error"] = "会话调试桥不可用（可能已关闭）: " + reason
			}
		}
		return m, nil
	}
	return map[string]any{"ok": true, "session_id": sid, "cdp_websocket": ws}, nil
}

// reusable reports whether a pooled connection can be switched to. It is a
// method so tests can stub liveness via connectionCheck.
func (s *Service) reusable(ctx context.Context, conn *cdp.Session) bool {
	if conn == nil {
		return false
	}
	if s.connectionCheck != nil {
		return s.connectionCheck(conn)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	_, err := conn.Send(probeCtx, "Runtime.evaluate",
		map[string]any{"expression": "1", "returnByValue": true}, "")
	return err == nil
}

func (s *Service) connAndWSForArgs(ctx context.Context, args map[string]any) (*cdp.Session, string) {
	sid := strings.TrimSpace(str(args, "session_id"))
	if sid == "" {
		sid = s.clientDefaultSessionID(ctx)
	}
	if sid == "" {
		s.mu.Lock()
		conn, ws := s.session, s.activeWS
		s.mu.Unlock()
		return conn, ws
	}
	ws := s.sessionWebsocket(sid)
	if ws == "" {
		return nil, ""
	}
	conn, err := s.ensureSessionConn(ctx, ws)
	if err != nil {
		return nil, ws
	}
	return conn, ws
}

func (s *Service) connForArgs(ctx context.Context, args map[string]any) *cdp.Session {
	conn, _ := s.connAndWSForArgs(ctx, args)
	return conn
}

func (s *Service) networkFor(conn *cdp.Session, ws string) *NetworkTool {
	key := ws
	if key == "" && conn != nil {
		key = keyOf(conn)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == "" {
		if s.network == nil {
			s.network = newNetworkTool()
		}
		return s.network
	}
	if s.networks == nil {
		s.networks = map[string]*NetworkTool{}
	}
	tool, ok := s.networks[key]
	if !ok {
		tool = newNetworkTool()
		s.networks[key] = tool
	}
	tool.mu.Lock()
	tool.boundConn = conn
	tool.boundWS = ws
	tool.mu.Unlock()
	return tool
}

func (s *Service) fetchFor(conn *cdp.Session, ws string) *FetchTool {
	key := ws
	if key == "" && conn != nil {
		key = keyOf(conn)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == "" {
		if s.fetch == nil {
			s.fetch = newFetchTool()
		}
		return s.fetch
	}
	if s.fetches == nil {
		s.fetches = map[string]*FetchTool{}
	}
	tool, ok := s.fetches[key]
	if !ok {
		tool = newFetchTool()
		s.fetches[key] = tool
	}
	tool.mu.Lock()
	tool.boundConn = conn
	tool.boundWS = ws
	tool.mu.Unlock()
	return tool
}

func (s *Service) breakpointsFor(conn *cdp.Session, ws string) *BreakpointTool {
	key := ws
	if key == "" && conn != nil {
		key = keyOf(conn)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == "" {
		if s.breakpoints == nil {
			s.breakpoints = newBreakpointTool()
		}
		return s.breakpoints
	}
	if s.breakpointsMap == nil {
		s.breakpointsMap = map[string]*BreakpointTool{}
	}
	tool, ok := s.breakpointsMap[key]
	if !ok {
		tool = newBreakpointTool()
		s.breakpointsMap[key] = tool
	}
	tool.mu.Lock()
	tool.boundConn = conn
	tool.mu.Unlock()
	return tool
}

func (s *Service) dynamicForArgs(ctx context.Context, args map[string]any) *dynamic.Manager {
	if s.Dynamic == nil {
		return nil
	}
	if strings.TrimSpace(str(args, "session_id")) == "" && s.clientDefaultSessionID(ctx) == "" {
		return s.Dynamic
	}
	conn := s.connForArgs(ctx, args)
	if conn == nil {
		return s.Dynamic.WithCDP(nil)
	}
	return s.Dynamic.WithCDP(conn)
}

func notConnected() map[string]any {
	return map[string]any{"ok": false, "error": "当前无可用 CDP 会话：请先调用 launch(appid=..., wait_ready=true) 等待就绪，或传已运行会话的 session_id / 先调 cdp_connect"}
}

// netMaxRequests caps captured requests so the database cannot grow without
// bound during long sessions; the oldest rows are dropped first.
const netMaxRequests = 50000

// searchCacheTTL bounds how long a keyword result is served from the local
// SQLite cache. WeChat's own response carries cache_seconds=600, so ten minutes
// matches what the service itself considers fresh.
const searchCacheTTL = 10 * time.Minute

// lookupSearchCache serves a keyword from the local cache when the cached
// result has at least as many items as the caller asked for. Asking for more
// than what is cached re-queries the service instead of returning a short list.
func (s *Service) lookupSearchCache(ctx context.Context, source, keyword string, limit int) (map[string]any, bool) {
	store := s.networkStore()
	if store == nil {
		return nil, false
	}
	entry, err := store.GetSearchCache(ctx, source+"|"+keyword, searchCacheTTL)
	if err != nil || entry == nil {
		return nil, false
	}
	if entry.ItemCount < limit {
		return nil, false
	}
	var items []any
	if json.Unmarshal(entry.Items, &items) != nil || len(items) < limit {
		return nil, false
	}
	if len(items) > limit {
		items = items[:limit]
	}
	out := map[string]any{
		"keyword": keyword, "source": source, "grade": "confirmed",
		"items": items, "count": len(items), "cached": true,
		"cached_age_seconds": int(time.Since(time.UnixMilli(entry.CreatedMS)).Seconds()),
		"note_cached":        "本地缓存命中，未重复请求服务端；超过缓存时间后会自动重新获取",
	}
	if len(entry.Extra) > 0 {
		var extra map[string]any
		if json.Unmarshal(entry.Extra, &extra) == nil {
			for k, v := range extra {
				if _, exists := out[k]; !exists && v != nil {
					out[k] = v
				}
			}
		}
	}
	return out, true
}

// saveSearchCache persists an online search result so identical keywords reuse it.
func (s *Service) saveSearchCache(ctx context.Context, source, keyword string, payload map[string]any) {
	store := s.networkStore()
	if store == nil || payload == nil {
		return
	}
	list, ok := payload["items"].([]any)
	if !ok || len(list) == 0 {
		return
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return
	}
	extra, _ := json.Marshal(map[string]any{
		"note":          payload["note"],
		"cache_seconds": payload["cache_seconds"],
	})
	_ = store.PutSearchCache(ctx, netdb.SearchCacheEntry{
		Key: source + "|" + keyword, Source: source, Keyword: keyword,
		Items: raw, ItemCount: len(list), Extra: extra, CreatedMS: time.Now().UnixMilli(),
	})
}

func (s *Service) searchMiniPrograms(ctx context.Context, args map[string]any) (any, error) {
	keyword := str(args, "keyword")
	limit := integer(args, "limit")
	if limit < 1 || limit > 100 {
		limit = 30
	}
	source := strings.ToLower(strings.TrimSpace(str(args, "source")))
	if source == "" {
		// Wechat is the preferred source when installed; otherwise 应用宝.
		if s.Wechat != nil && s.Wechat.Available() {
			source = "wechat"
		} else {
			source = "yyb"
		}
	}
	// Online sources hit the account's upstream service; a cached result with
	// enough items is reused instead of re-requesting.
	online := source == "wechat" || source == "yyb" || source == "online"
	if online {
		if hit, ok := s.lookupSearchCache(ctx, source, keyword, limit); ok {
			return hit, nil
		}
	}
	switch source {
	case "wechat":
		if s.Wechat == nil || !s.Wechat.Available() {
			// The source does not exist without the sidecar; refuse rather than
			// silently substituting another backend.
			return map[string]any{"keyword": keyword, "source": "wechat",
				"grade": "unavailable",
				"error": "微信搜索不可用：本机未安装 wx-search.exe，该来源不存在"},
				nil
		}
		out, err := s.Wechat.Search(ctx, keyword, limit, s.activeAppID())
		if err != nil {
			// Keep whatever partial payload the sidecar produced (code/stage).
			merged := map[string]any{"keyword": keyword, "source": "wechat",
				"grade": "blocked", "error": err.Error()}
			for k, v := range out {
				if k != "ok" {
					merged[k] = v
				}
			}
			return merged, nil
		}
		out["keyword"] = keyword
		out["grade"] = "confirmed"
		out["source"] = "wechat"
		out["note"] = "微信客户端同源接口（pcmsgchannel），结果与微信「搜索小程序」一致；服务端有风控，请勿连续或批量调用，高频请求可能导致账号被临时限制"
		// WeChat cards carry no kind; mark them so the UI does not filter them
		// out as non-mini-program entries.
		if items, ok := out["items"].([]any); ok {
			for _, raw := range items {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if _, exists := item["kind"]; !exists {
					item["kind"] = "mini_program"
				}
				if _, exists := item["match_note"]; !exists {
					item["match_note"] = "微信搜索结果"
				}
			}
		}
		s.saveSearchCache(ctx, source, keyword, out)
		return out, nil
	case "yyb", "online":
		out, err := s.Online.Search(ctx, keyword, limit)
		if err != nil {
			return map[string]any{"keyword": keyword, "source": "yyb", "grade": "blocked", "error": err.Error()}, nil
		}
		out["source"] = "yyb"
		s.saveSearchCache(ctx, source, keyword, out)
		return out, nil
	default: // offline
		items, err := s.Local.Search(ctx, keyword, limit)
		grade := "candidate"
		if len(items) > 0 {
			grade = "confirmed"
		}
		return map[string]any{"keyword": keyword, "hits": len(items), "items": items,
			"grade": grade, "source": "offline",
			"note": "只覆盖本机已下载索引；在线搜索请把 source 设为 wechat 或 yyb"}, err
	}
}

// WechatSearchAvailable reports whether the optional sidecar is usable.
func (s *Service) WechatSearchAvailable() bool {
	return s.Wechat != nil && s.Wechat.Available()
}
func (s *Service) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	switch name {
	case "search_mini_programs":
		return s.searchMiniPrograms(ctx, args)
	case "index":
		return s.index(ctx, args)
	case "get_app_detail":
		id := s.appIDForArgs(ctx, args)
		if id == "" {
			return nil, errors.New("appid 为空且当前没有活动会话")
		}
		listing, _ := s.listingState(ctx, id)
		indexed, err := s.Local.Get(ctx, id)
		if err != nil {
			indexed = nil
		}
		pk, err := app.ListPackages(ctx, s.Paths, id)
		if err != nil {
			return nil, err
		}
		pt, err := source.Collect(ctx, s.Paths, id)
		if err != nil {
			return nil, err
		}
		total := int64(0)
		all := len(pk) > 0
		for _, p := range pk {
			total += p.Bytes
			all = all && p.Encrypted
		}
		libs := []string{}
		for _, l := range pt.BaseLibrary {
			libs = append(libs, l.RealName)
		}
		packageSource := "local_index"
		if len(pk) > 0 {
			packageSource = pk[0].Source
		}
		return map[string]any{"appid": id, "display_appid": id, "listing_state": listing.State, "listing_reason": listing.Reason, "listed": listing.Listed, "launch_mode_hint": map[bool]string{true: "direct", false: "two_hop"}[listing.Listed], "package_source": packageSource, "indexed": indexed, "packages": pk, "package_bytes": total, "packages_all_encrypted": all, "plaintext_file_count": pt.PlaintextFiles, "base_library": libs, "source_readiness": s.sourceReadiness(ctx, args, id, pk)}, nil
	case "extract_api_surface":
		id := s.appIDForArgs(ctx, args)
		listing, _ := s.listingState(ctx, id)
		row, err := source.API(ctx, s.Paths, id, integer(args, "limit"), integer(args, "offset"))
		if row == nil {
			row = map[string]any{}
		}
		row["appid"] = id
		row["listing_state"] = listing.State
		if boolean(args, "include_page_map") && id != "" {
			if dir := s.findNewestUnpackedDir(id); dir != "" {
				if pm, perr := source.BuildPageMap(dir, 80); perr == nil {
					row["page_map_dir"] = dir
					row["page_map"] = pm
				}
			}
		}
		return row, err
	case "decrypt_wxapkg":
		switch str(args, "action") {
		case "start":
			id := s.appIDForArgs(ctx, args)
			started := s.Jobs.Start(wxapkg.Options{AppID: id, OutDir: str(args, "out_dir"), Version: str(args, "version"), Source: str(args, "source"), Restore: boolean(args, "restore"), Pretty: boolean(args, "pretty"), Timeout: integer(args, "timeout")})
			if !boolean(args, "wait") {
				return started, nil
			}
			taskID := str(started, "task_id")
			if taskID == "" || started["ok"] != true {
				return started, nil
			}
			waitSec := integer(args, "wait_timeout_sec")
			if waitSec <= 0 {
				waitSec = 30
			}
			if waitSec > 90 {
				waitSec = 90
			}
			deadline := time.Now().Add(time.Duration(waitSec) * time.Second)
			for {
				st := s.Jobs.Status(taskID)
				state := strings.ToLower(str(st, "state"))
				if state == "succeeded" || state == "completed" || state == "failed" || state == "cancelled" || state == "error" {
					return st, nil
				}
				if time.Now().After(deadline) {
					st["wait_timed_out"] = true
					return st, nil
				}
				select {
				case <-ctx.Done():
					return st, nil
				case <-time.After(200 * time.Millisecond):
				}
			}
		case "status":
			return s.Jobs.Status(str(args, "task_id")), nil
		case "list":
			return s.Jobs.List(10), nil
		case "cancel":
			return s.Jobs.Cancel(str(args, "task_id")), nil
		}
	case "export_mini_program":
		return s.exportPackage(ctx, args)
	case "export_status":
		return s.exportStatus(args)
	case "netlog":
		if str(args, "action") == "discover" {
			roots := []string{}
			for _, r := range s.Paths.Roots {
				roots = append(roots, r.Path)
			}
			items, err := netlog.Discover(roots)
			return map[string]any{"dirs": items}, err
		}
		if str(args, "path") == "" {
			return map[string]any{"ok": false, "grade": "blocked", "action": "analyze", "reason": "analyze 需要 path；先跑 action=discover 定位已有 NetLog"}, nil
		}
		out, err := netlog.Analyze(str(args, "path"))
		if err != nil {
			return map[string]any{"ok": false, "grade": "blocked", "action": "analyze", "path": str(args, "path"), "reason": err.Error()}, nil
		}
		return out, nil
	case "login_status":
		cfg, err := s.Config.Read()
		if err != nil {
			return nil, err
		}
		// New login backend: read the account from the local auth sidecar in
		// the same response shape the GUI already understands.
		if config.String(cfg, "login_mode") == "dump" {
			return s.dumpAccountForStatus(ctx)
		}
		var service any
		if s.LoginSvc != nil {
			service = s.LoginSvc.Status(ctx)
		}
		// login_url blank on a fresh config falls back to the login port inside
		// account.Client, so a service that is already up is reached instead of
		// reporting "登录服务尚未启动".
		accounts, err := s.Account.Request(ctx, "/accounts", "GET", nil)
		if err != nil {
			return map[string]any{"accounts": []any{}, "selected_account": "", "error": err.Error(), "login_service": service}, nil
		}
		return map[string]any{"accounts": accounts, "selected_account": config.String(cfg, "selected_account"), "login_service": service}, nil
	case "runtime_status":
		out := map[string]any{"sessions": s.Sessions(), "runtime_available": s.Paths.Describe()["exe"]}
		if boolean(args, "include_processes") {
			out["diagnostics"] = s.Paths.Describe()
			out["processes"] = []any{}
			out["diagnostics_note"] = "native process inventory not yet connected"
			if s.Runtime != nil {
				if inventory, ok := s.Runtime.(interface{ ProcessInventory() []map[string]any }); ok {
					out["processes"] = inventory.ProcessInventory()
					out["diagnostics_note"] = "process pids reported by the native observer (process.seen events); not a system-wide listing"
				}
			}
		}
		return out, nil
	case "launch":
		seconds := integer(args, "seconds")
		target := str(args, "appid")
		if !app.AppID.MatchString(target) {
			return nil, errors.New("appid 不合法")
		}
		if err := hostruntime.ValidateSessionSeconds(seconds); err != nil {
			return nil, err
		}
		if s.Runtime == nil {
			return map[string]any{"ok": false, "grade": "blocked", "reason": "原生观测 worker 尚未接入，默认启动入口仍为已验收旧版"}, nil
		}
		if boolean(args, "reuse_if_running") {
			for _, row := range s.Sessions() {
				state := str(row, "state")
				if state == "closed" || state == "error" || state == "stopping" {
					continue
				}
				if str(row, "active_appid") == target || str(row, "appid") == target {
					existingSID := str(row, "session_id")
					if existingSID != "" {
						s.bindClientSession(ctx, existingSID)
						if waitReady, _ := args["wait_ready"].(bool); waitReady && state != "debug_ready" {
							if ready, rerr := s.waitForReady(ctx, existingSID, false, false); rerr == nil {
								if rm, ok := ready.(map[string]any); ok {
									out := map[string]any{}
									for k, v := range rm {
										out[k] = v
									}
									out["reused"] = true
									return out, nil
								}
							}
						}
						out := map[string]any{}
						for k, v := range row {
							out[k] = v
						}
						out["reused"] = true
						return out, nil
					}
				}
			}
		}
		listing, twoHop, fallbackReason := s.launchListing(ctx, target, boolean(args, "force_two_hop"))
		if listing.State == "invalid" {
			return map[string]any{"ok": false, "grade": "blocked", "reason": "应用宝详情校验失败", "listing_state": "invalid", "detail": listing.Reason}, nil
		}
		launchAppID := target
		hop := twoHopSession{RequestedAppID: target, LauncherAppID: target, ListingState: listing.State}
		_ = fallbackReason
		if twoHop {
			if s.BridgeAppID == "" || !app.AppID.MatchString(s.BridgeAppID) {
				return map[string]any{"ok": false, "grade": "blocked",
					"reason": "未配置可用的跳板小程序（bridge_appid）；请在设置里填入本机已安装小程序的 appid"}, nil
			}
			// Serialize two-hop launches per account on shared hosts so two
			// concurrent unlisted launches never fight over the same bridge appid.
			if sh := s.sharedHost(); sh != nil {
				releaseJump, jerr := sh.AcquireBridgeJump(ctx, "")
				if jerr != nil {
					return map[string]any{"ok": false, "grade": "blocked", "reason": "等待二跳锁超时或取消", "error": jerr.Error()}, jerr
				}
				defer releaseJump()
			}
			// Arm the native AppID hook before the bridge host is spawned so the
			// Frida script can read the real target from the system temp dir.
			if err := armNativeJumpHook(target); err != nil {
				return map[string]any{"ok": false, "grade": "blocked", "reason": "二跳 hook 准备失败", "error": err.Error()}, nil
			}
			launchAppID = s.BridgeAppID
			hop.LauncherAppID = s.BridgeAppID
		}
		userHide := false
		if s.Config != nil {
			if cv, cerr := s.Config.Read(); cerr == nil {
				userHide, _ = cv["hide_miniapp_window"].(bool)
			}
		}
		var hide *bool
		if b, ok := args["hide_window"].(bool); ok {
			userHide = b
			hide = &b
		}
		hop.UserHideWindow = userHide
		// android_mode comes from the GUI checkbox or an explicit MCP argument;
		// when neither is present the persistent config value applies, whose
		// product default is ON. Sync before the observer spawns so the native
		// hook sees the right flag on its first poll.
		if b, ok := args["android_mode"].(bool); ok {
			if s.Config != nil {
				_, _ = s.Config.Update(ctx, map[string]any{"android_mode": b})
			}
			s.syncAndroidMode(ctx)
		} else {
			s.syncAndroidFlag()
		}
		if twoHop {
			// Always keep the temporary bridge applet hidden while jumping; once the
			// target applet becomes active, finishTwoHopWindow restores the target
			// window iff userHide is false.
			hidden := true
			hide = &hidden
			hop.BridgeHidden = true
		}
		launchOnce := func() (any, error) {
			return s.Runtime.Launch(ctx, launchAppID, str(args, "path"), seconds, hide)
		}
		sessionID := func(v any) string {
			if row, ok := v.(map[string]any); ok {
				id, _ := row["session_id"].(string)
				return id
			}
			return ""
		}
		prepareTwoHopSession := func(sid string) {
			if sid == "" {
				return
			}
			s.rememberTwoHop(sid, hop)
			_ = armNativeJumpHookForSession(sid, target)
			if controlID := s.hostControlID(sid); controlID != "" && controlID != sid {
				_ = armNativeJumpHookForSession(controlID, target)
			}
			if sh := s.sharedHost(); sh != nil && sh.IsSharedHostSession(sid) {
				_ = sh.SetRoutePort(sid, target, 0)
				_, _ = sh.SetAppWindowHidden(sid, target, true)
			}
		}
		restartBad, _ := args["restart_on_bad_preload"].(bool)
		restartAny, _ := args["restart_on_failure"].(bool)
		allowRestart := restartBad || restartAny
		result, err := launchOnce()
		if err != nil && allowRestart && isTransientNetworkText(err.Error()) && ctx.Err() == nil {
			result, err = launchOnce()
		}
		if err == nil {
			s.bindClientSession(ctx, sessionID(result))
			if twoHop {
				prepareTwoHopSession(sessionID(result))
			}
		}
		waitReady, _ := args["wait_ready"].(bool)
		if err != nil || (!waitReady && !twoHop) {
			if err != nil {
				code, retriable, hint := launchFailureMeta("session_error", err.Error())
				payload := map[string]any{
					"ok":             false,
					"code":           code,
					"failure_reason": "session_error",
					"retriable":      retriable,
					"restarted":      allowRestart && isTransientNetworkText(err.Error()),
					"error":          err.Error(),
					"hint":           hint,
				}
				if code == "already_running" {
					for _, row := range s.Sessions() {
						st := str(row, "state")
						if st == "closed" || st == "error" || st == "stopping" {
							continue
						}
						if str(row, "active_appid") == target || str(row, "appid") == target {
							if esid := str(row, "session_id"); esid != "" {
								payload["existing_session_id"] = esid
								break
							}
						}
					}
				}
				if twoHop {
					payload = annotateLaunch(payload, target, hop).(map[string]any)
				}
				return payload, err
			}
			if twoHop {
				result = annotateLaunch(result, target, hop)
			}
			return result, err
		}
		_, hasWaiter := s.Runtime.(readyWaiter)
		if !hasWaiter && !twoHop {
			return result, nil
		}
		completeTwoHop := func(sid string) (any, error) {
			var jumpErr error
			ws := s.sessionWebsocket(sid)
			if _, jumpErr = s.connect(ctx, ws, ""); jumpErr == nil {
				s.mu.Lock()
				bridgeConn := s.cdpPool[ws]
				if bridgeConn == nil {
					bridgeConn = s.session
				}
				s.mu.Unlock()
				if sh := s.sharedHost(); sh != nil && sh.IsSharedHostSession(sid) {
					// Ensure target route & hidden policy are written with the bound target_port
					// right before navigateToMiniProgram fires.
					_ = sh.SetRoutePort(sid, target, 0)
					_, _ = sh.SetAppWindowHidden(sid, target, true)
				}
				jumpErr = s.directJumpOn(ctx, bridgeConn, target)
			}
			if jumpErr == nil {
				jumpErr = s.waitTargetActive(ctx, sid, target)
			}
			if jumpErr == nil {
				s.finishTwoHopWindow(ctx, sid, &hop)
			}
			row := annotateLaunch(s.freshSessionRow(sid), target, hop)
			if jumpErr != nil {
				// Never leave a hidden bridge session running after a failed jump.
				clearNativeJumpHookForSession(s.hostControlID(sid))
				s.cleanupFailedSession(sid)
			}
			return row, jumpErr
		}
		firstSID := sessionID(result)
		ready, err := s.waitForReady(ctx, firstSID, twoHop, allowRestart)
		if err == nil {
			if row, ok := ready.(map[string]any); ok {
				row["restarted"] = false
			}
			if twoHop {
				ready, err = completeTwoHop(firstSID)
			}
			return ready, err
		}
		failureReasonOf := func(e error) string {
			var failure *hostruntime.ReadyFailure
			if errors.As(e, &failure) {
				return failure.Reason
			}
			return ""
		}
		reason := failureReasonOf(err)
		withReason := func(v any, e error, didRestart bool) (any, error) {
			r := failureReasonOf(e)
			if r == "" {
				r = reason
			}
			errText := ""
			if e != nil {
				errText = e.Error()
			}
			code, retriable, hint := launchFailureMeta(r, errText)
			if row, ok := v.(map[string]any); ok {
				row["ok"] = false
				row["code"] = code
				row["failure_reason"] = r
				row["retriable"] = retriable
				row["restarted"] = didRestart
				row["hint"] = hint
				if errText != "" {
					row["error"] = errText
				}
			} else if e != nil {
				v = map[string]any{
					"ok":             false,
					"code":           code,
					"failure_reason": r,
					"retriable":      retriable,
					"restarted":      didRestart,
					"error":          errText,
					"hint":           hint,
				}
			}
			if twoHop {
				v = annotateLaunch(v, target, hop)
			}
			return v, e
		}
		// Always close and clean up the failed first session before either
		// returning the error or starting a clean retry attempt.
		s.cleanupFailedSession(firstSID)
		shouldRestart := allowRestart && recoverableReadyFailureWithDetail(reason, err.Error()) && ctx.Err() == nil
		if !shouldRestart {
			return withReason(ready, err, false)
		}
		result, err = launchOnce()
		if err != nil {
			return withReason(result, err, true)
		}
		secondSID := sessionID(result)
		if secondSID != "" {
			s.bindClientSession(ctx, secondSID)
		}
		if twoHop && secondSID != "" {
			prepareTwoHopSession(secondSID)
		}
		ready, err = s.waitForReady(ctx, secondSID, twoHop, false)
		if err == nil {
			if row, ok := ready.(map[string]any); ok {
				row["restarted"] = true
				row["restart_reason"] = reason
			}
			if twoHop {
				ready, err = completeTwoHop(secondSID)
			}
			return ready, err
		}
		s.cleanupFailedSession(secondSID)
		return withReason(ready, err, true)
	case "close_runtime":
		if boolean(args, "all") {
			if s.Runtime == nil {
				return map[string]any{"ok": true, "closed_count": 0, "idle_hosts_stopped": 0}, nil
			}
			closed := 0
			for _, row := range s.Sessions() {
				st := str(row, "state")
				if st == "closed" || st == "error" {
					continue
				}
				if id := str(row, "session_id"); id != "" {
					if wc, ok := s.Runtime.(interface{ SetSessionKeepHostWarm(string, bool) }); ok {
						wc.SetSessionKeepHostWarm(id, false)
					}
					_, _ = s.closeSessionResources(ctx, id)
					closed++
				}
			}
			idleStopped := 0
			if wc, ok := s.Runtime.(interface{ ShutdownIdleHosts(context.Context) int }); ok {
				idleStopped = wc.ShutdownIdleHosts(ctx)
			}
			return map[string]any{"ok": true, "closed_count": closed, "idle_hosts_stopped": idleStopped}, nil
		}
		sid := str(args, "session_id")
		if !validSessionID(sid) {
			return map[string]any{"ok": false, "session_id": "", "state": "unknown", "reason": "session_id 无效"}, nil
		}
		if s.Runtime == nil {
			return map[string]any{"ok": false, "session_id": sid, "state": "unknown", "reason": "找不到此会话"}, nil
		}
		keepWarm := boolean(args, "keep_host_warm")
		if wc, ok := s.Runtime.(interface{ SetSessionKeepHostWarm(string, bool) }); ok {
			wc.SetSessionKeepHostWarm(sid, keepWarm)
		}
		res, err := s.closeSessionResources(ctx, sid)
		if err == nil && keepWarm {
			if m, ok := res.(map[string]any); ok {
				m["host_kept_warm"] = true
			}
		}
		return res, err
	case "set_window_visibility":
		hide, ok := args["hide"].(bool)
		if !ok {
			return nil, errors.New("hide 必须为布尔值")
		}
		sid, row, err := s.resolveRunningSessionID(ctx, args)
		if err != nil {
			return map[string]any{"ok": false, "session_id": sid, "error": err.Error()}, nil
		}
		if err := s.SetSessionWindowHidden(sid, hide); err != nil {
			return map[string]any{"ok": false, "session_id": sid, "error": err.Error()}, nil
		}
		appid := s.sessionActiveAppID(sid)
		if appid == "" && row != nil {
			appid = str(row, "appid")
		}
		return map[string]any{
			"ok":          true,
			"session_id":  sid,
			"appid":       appid,
			"hide_window": hide,
			"visible":     !hide,
		}, nil
	case "cdp_local_targets":
		return s.targets(ctx, str(args, "base"))
	case "cdp_connect":
		base := str(args, "base")
		if sid := strings.TrimSpace(str(args, "session_id")); sid != "" {
			ws := s.sessionWebsocket(sid)
			if ws == "" {
				return map[string]any{"ok": false, "error": "会话未就绪或不存在", "session_id": sid}, nil
			}
			if MCPClientID(ctx) != "" {
				conn, err := s.ensureSessionConn(ctx, ws)
				if err != nil || conn == nil {
					return map[string]any{"ok": false, "error": "CDP 连接失败", "session_id": sid}, nil
				}
				s.bindClientSession(ctx, sid)
				s.mu.Lock()
				ua := s.cdpUA[ws]
				s.mu.Unlock()
				return map[string]any{
					"ok": true, "session_id": sid,
					"target":  map[string]any{"id": "owned-runtime", "type": "page", "webSocketDebuggerUrl": ws},
					"version": ua,
				}, nil
			}
			base = ws
		}
		return s.connect(ctx, base, str(args, "target_substr"))
	case "cdp_select":
		sid := strings.TrimSpace(str(args, "session_id"))
		if sid == "" {
			return map[string]any{"ok": false, "error": "session_id 必填"}, nil
		}
		if MCPClientID(ctx) != "" {
			ws := s.sessionWebsocket(sid)
			if ws == "" {
				return map[string]any{"ok": false, "session_id": sid, "error": "会话未就绪或不存在"}, nil
			}
			conn, err := s.ensureSessionConn(ctx, ws)
			if err != nil || conn == nil {
				msg := "会话调试桥不可用（可能已关闭）"
				if err != nil {
					msg += ": " + err.Error()
				}
				return map[string]any{"ok": false, "session_id": sid, "cdp_websocket": ws, "error": msg}, nil
			}
			s.bindClientSession(ctx, sid)
			return map[string]any{"ok": true, "session_id": sid, "cdp_websocket": ws, "client_scoped": true}, nil
		}
		return s.SelectSession(ctx, sid)
	case "cdp_evaluate":
		conn := s.connForArgs(ctx, args)
		if conn == nil {
			return notConnected(), nil
		}
		params := map[string]any{"expression": str(args, "expression"), "awaitPromise": false}
		if b, ok := args["by_value"].(bool); !ok || b {
			params["returnByValue"] = true
		}
		return conn.Send(ctx, "Runtime.evaluate", params, "")
	case "cdp_send":
		if str(args, "method") == "Page.getFrameTree" {
			return map[string]any{"ok": false, "error": "当前引擎禁用 Page.getFrameTree：已确认帧过滤器缺陷"}, nil
		}
		conn := s.connForArgs(ctx, args)
		if conn == nil {
			return notConnected(), nil
		}
		var params any
		if json.Unmarshal([]byte(str(args, "params_json")), &params) != nil {
			return nil, errors.New("params_json 无效")
		}
		value, err := conn.Send(ctx, str(args, "method"), params, str(args, "cdp_session_id"))
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "result": value}, nil
	case "jump_mini_program":
		parsed, err := validateJumpArgs(args)
		if err != nil {
			return nil, err
		}
		return s.jumpMiniProgram(ctx, parsed)
	case "confirm_phone_dialog":
		parsed, err := validatePhoneArgs(args)
		if err != nil {
			return nil, err
		}
		return s.confirmPhoneDialog(ctx, parsed)
	case "platform.spoof":
		parsed, err := validatePlatformArgs(args)
		if err != nil {
			return nil, err
		}
		return s.platformSpoof(ctx, parsed)
	case "cdp_events":
		conn := s.connForArgs(ctx, args)
		if conn == nil {
			return map[string]any{"ok": false, "code": "not_connected", "error": "当前无可用 CDP 会话：请先调用 launch(appid=..., wait_ready=true) 等待就绪，或传 session_id / 先调 cdp_connect"}, nil
		}
		methods := []string{}
		switch list := args["method_filter"].(type) {
		case []any:
			for _, m := range list {
				if text, ok := m.(string); ok {
					methods = append(methods, text)
				}
			}
		case []string:
			methods = append(methods, list...)
		}
		out, err := conn.Buffer.Read(ctx, cdp.ReadOptions{Methods: methods, Limit: integer(args, "limit"), Since: str(args, "since"), WaitMS: integer(args, "wait_ms"), MaxBytes: integer(args, "max_bytes")})
		if err != nil {
			code := "invalid_arguments"
			if errors.Is(err, cdp.ErrCursor) {
				code = "cursor_invalid"
			}
			return map[string]any{"ok": false, "code": code, "error": err.Error()}, nil
		}
		return out, nil
	case "cdp_scripts":
		return s.scripts(ctx, args)
	case "cdp.breakpoint":
		conn, ws := s.connAndWSForArgs(ctx, args)
		return s.breakpointsFor(conn, ws).Call(ctx, s, args)
	case "console.list":
		return s.consoleList(ctx, args)
	case "console.eval":
		return s.consoleEval(ctx, args)
	case "fetch":
		conn, ws := s.connAndWSForArgs(ctx, args)
		return s.fetchFor(conn, ws).Call(ctx, s, args)
	case "network":
		conn, ws := s.connAndWSForArgs(ctx, args)
		return s.networkFor(conn, ws).Call(ctx, s, args)
	case "cloud_capture.install":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.dynamicForArgs(ctx, args).CloudInstall(ctx)
	case "cloud_capture.list":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.dynamicForArgs(ctx, args).CloudList(ctx)
	case "cloud_capture.replay":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.dynamicForArgs(ctx, args).CloudReplay(ctx, args)
	case "cloud_capture.delete":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		ids := []string{}
		if raw, ok := args["ids"].([]any); ok {
			for _, item := range raw {
				if text, ok := item.(string); ok && text != "" {
					ids = append(ids, text)
				}
			}
		}
		return s.dynamicForArgs(ctx, args).CloudDelete(ctx, ids)
	case "userscript.add":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.Dynamic.UserscriptAdd(args)
	case "userscript.list":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.Dynamic.UserscriptList()
	case "userscript.get":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.Dynamic.UserscriptGet(str(args, "id"))
	case "userscript.update":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.Dynamic.UserscriptUpdate(args)
	case "userscript.remove":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.Dynamic.UserscriptRemove(str(args, "id"))
	case "userscript.enable":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.Dynamic.UserscriptSetEnabled(str(args, "id"), true)
	case "userscript.disable":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.Dynamic.UserscriptSetEnabled(str(args, "id"), false)
	case "userscript.reload":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		dyn := s.dynamicForArgs(ctx, args)
		if appid := s.appIDForArgs(ctx, args); appid != "" {
			return dyn.UserscriptReloadFor(ctx, appid)
		}
		return dyn.UserscriptReload(ctx)
	case "wxapi.capture":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.dynamicForArgs(ctx, args).WxapiCapture(ctx, args)
	case "wxapi.list":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.dynamicForArgs(ctx, args).WxapiList(ctx, str(args, "category"))
	case "wxapi.replay":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.dynamicForArgs(ctx, args).WxapiReplay(ctx, args)
	case "wxapi.delete":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		ids := []string{}
		if raw, ok := args["ids"].([]any); ok {
			for _, item := range raw {
				if text, ok := item.(string); ok && text != "" {
					ids = append(ids, text)
				}
			}
		}
		return s.dynamicForArgs(ctx, args).WxapiDelete(ctx, ids)
	case "route.list":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.dynamicForArgs(ctx, args).RouteList(ctx)
	case "route.navigate":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.dynamicForArgs(ctx, args).RouteNavigate(ctx, args)
	case "route.guard":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.dynamicForArgs(ctx, args).RouteGuard(ctx, args["enabled"] == true)
	case "scan.rules":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.Dynamic.ScanRules(args)
	case "scan.run":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.scanRun(ctx, args)
	case "scan.report":
		if s.Dynamic == nil {
			return nil, errors.New("动态分析未初始化")
		}
		return s.Dynamic.ScanReport()
	case "applet.inspect":
		return s.appletInspect(ctx, args)
	case "applet.act":
		return s.appletAct(ctx, args)
	case "applet.batch":
		return s.appletBatch(ctx, args)
	case "applet.recon":
		return s.appletRecon(ctx, args)
	case "applet.screenshot":
		return s.appletScreenshot(ctx, args)
	case "applet.trace":
		return s.appletTrace(ctx, args)
	case "package.resolve":
		id := s.appIDForArgs(ctx, args)
		if id == "" {
			return nil, errors.New("appid 为空且当前没有活动会话")
		}
		indexed, err := s.Local.Get(ctx, id)
		if err != nil {
			indexed = nil
		}
		packages, err := app.ListPackages(ctx, s.Paths, id)
		if err != nil {
			return nil, err
		}
		packageSource := "none"
		if len(packages) > 0 {
			packageSource = packages[0].Source
		}
		return map[string]any{"appid": id, "indexed": indexed, "packages": packages, "package_source": packageSource, "source_readiness": s.sourceReadiness(ctx, args, id, packages)}, nil
	}
	return nil, errors.New("unsupported tool or action")
}
func (s *Service) index(ctx context.Context, args map[string]any) (any, error) {
	switch str(args, "action") {
	case "stats":
		return s.Local.Stats(ctx)
	case "rebuild":
		idx, err := s.Local.Rebuild(ctx)
		if err != nil {
			return nil, err
		}
		stats, err := s.Local.Stats(ctx)
		if err != nil {
			return nil, err
		}
		if stats == nil {
			stats = map[string]any{}
		}
		stats["app_count"] = idx.AppCount
		stats["db"] = s.Local.DBPath()
		stats["json"] = s.Local.JSONPath()
		return stats, nil
	case "browse":
		limit, offset := integer(args, "limit"), integer(args, "offset")
		if limit < 1 || limit > 200 || offset < 0 {
			return nil, errors.New("invalid pagination")
		}
		idx, err := s.Local.Load(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"total": idx.AppCount, "offset": offset, "items": idx.Apps[min(offset, len(idx.Apps)):min(offset+limit, len(idx.Apps))]}, nil
	case "packages":
		idx, err := s.Local.Load(ctx)
		if err != nil {
			return nil, err
		}
		per := map[string]any{}
		count := 0
		bytes := int64(0)
		for _, a := range idx.Apps {
			rows, err := app.ListPackages(ctx, s.Paths, a.AppID)
			if err != nil {
				return nil, err
			}
			if len(rows) == 0 {
				continue
			}
			total := int64(0)
			files := []string{}
			all := true
			for _, r := range rows {
				total += r.Bytes
				all = all && r.Encrypted
				if !contains(files, r.File) {
					files = append(files, r.File)
				}
			}
			per[a.AppID] = map[string]any{"n": len(rows), "bytes": total, "all_encrypted": all, "files": files}
			count += len(rows)
			bytes += total
		}
		return map[string]any{"apps_with_packages": len(per), "total_packages": count, "total_bytes": bytes, "per_app": per}, nil
	}
	return nil, errors.New("unknown index action")
}
func contains(ss []string, s string) bool {
	for _, v := range ss {
		if s == v {
			return true
		}
	}
	return false
}
func getJSON(ctx context.Context, base, path string, target any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return err
	}
	resp, err := account.HTTPClient(4 * time.Second).Do(req)
	if err != nil {
		return errors.New("标准 HTTP 发现不可用")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("标准 HTTP 发现不可用")
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(target)
}
func isLoopbackCDPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ws", "wss":
	default:
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if host == "127.0.0.1" || host == "::1" {
		return true
	}
	return strings.HasPrefix(host, "127.")
}

func (s *Service) targets(ctx context.Context, base string) (any, error) {
	if base == "" {
		rows := []any{}
		for _, r := range s.Sessions() {
			if ws, ok := r["cdp_websocket"].(string); ok && ws != "" {
				// active_appid is the applet the host is rendering right now; it
				// differs from the launched appid after an in-app jump to a mini
				// program that is not in the app store. The websocket is the same
				// bridge port either way, so the target is debuggable.
				rows = append(rows, map[string]any{
					"id": r["session_id"], "appid": r["active_appid"],
					"launched_appid": r["appid"], "jumped": r["jumped"],
					"type": "page", "webSocketDebuggerUrl": ws,
				})
			}
		}
		return map[string]any{"targets": rows, "source": "owned_runtime"}, nil
	}
	if !isLoopbackCDPURL(base) {
		return map[string]any{"base": base, "grade": "blocked", "error": "CDP 发现仅允许本机回环地址（127.0.0.1 / localhost / ::1）"}, nil
	}
	var targets, version any
	err := getJSON(ctx, base, "/json/list", &targets)
	if err == nil {
		err = getJSON(ctx, base, "/json/version", &version)
	}
	if err != nil {
		return map[string]any{"base": base, "grade": "blocked", "error": err.Error()}, nil
	}
	return map[string]any{"base": base, "version": version, "targets": targets}, nil
}
func (s *Service) preferredCDPBase(base string) string {
	if base != "" {
		return base
	}
	sessions := s.Sessions()
	s.mu.Lock()
	active := s.activeWS
	s.mu.Unlock()
	if active != "" {
		for _, row := range sessions {
			if ws, _ := row["cdp_websocket"].(string); ws == active {
				return ws
			}
		}
	}
	for _, row := range sessions {
		if ws, _ := row["cdp_websocket"].(string); ws != "" {
			return ws
		}
	}
	if base == "" {
		return "ws://127.0.0.1:62000"
	}
	return base
}

func (s *Service) connect(ctx context.Context, base, substr string) (any, error) {
	s.connection.Lock()
	defer s.connection.Unlock()
	base = s.preferredCDPBase(base)
	u, err := url.Parse(base)
	if err != nil {
		return nil, errors.New("invalid CDP base")
	}
	if !isLoopbackCDPURL(base) {
		return nil, errors.New("CDP 连接仅允许本机回环地址（127.0.0.1 / localhost / ::1）")
	}
	var target map[string]any
	ws := base
	if u.Scheme == "http" || u.Scheme == "https" {
		var targets []map[string]any
		if err = getJSON(ctx, base, "/json/list", &targets); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		for _, t := range targets {
			if v, ok := t["webSocketDebuggerUrl"].(string); ok && v != "" && isLoopbackCDPURL(v) && strings.Contains(fmt.Sprint(t["url"], t["title"]), substr) {
				target = t
				ws = v
				break
			}
		}
		if target == nil {
			return map[string]any{"ok": false, "error": "没有可用的 CDP 目标"}, nil
		}
	} else if u.Scheme == "ws" || u.Scheme == "wss" {
		target = map[string]any{"id": "owned-runtime", "type": "page", "webSocketDebuggerUrl": base}
		if u.Host == "127.0.0.1:62000" {
			ready := false
			for _, r := range s.Sessions() {
				if r["cdp_websocket"] != nil {
					ready = true
				}
			}
			if !ready {
				return map[string]any{"ok": false, "error": "请先独立启动并等待会话调试连接就绪"}, nil
			}
		}
	} else {
		return nil, errors.New("invalid CDP scheme")
	}
	// cdp_connect is idempotent: if this bridge is already connected and
	// healthy, reuse it instead of redialing and tearing down live CDP state
	// (scripts, Network domains, event buffer). Only mark it active.
	s.mu.Lock()
	existing := s.cdpPool[ws]
	cachedUA := s.cdpUA[ws]
	s.mu.Unlock()
	if existing != nil && s.reusable(ctx, existing) {
		s.mu.Lock()
		s.activeWS = ws
		s.session = existing
		s.mu.Unlock()
		return map[string]any{"ok": true, "target": target, "version": cachedUA, "reused": true}, nil
	}
	conn, err := cdp.Dial(ctx, ws)
	if err != nil {
		return map[string]any{"ok": false, "error": "CDP 连接失败"}, nil
	}
	version, err := conn.Send(ctx, "Runtime.evaluate", map[string]any{"expression": "navigator.userAgent", "returnByValue": true}, "")
	if err != nil {
		conn.Close()
		return nil, err
	}
	var response map[string]any
	json.Unmarshal(version, &response)
	result, _ := response["result"].(map[string]any)
	s.mu.Lock()
	if s.cdpPool == nil {
		s.cdpPool = map[string]*cdp.Session{}
	}
	if s.cdpUA == nil {
		s.cdpUA = map[string]any{}
	}
	previous := s.cdpPool[ws]
	s.cdpPool[ws] = conn
	s.cdpUA[ws] = result["value"]
	s.activeWS = ws
	s.session = conn
	s.mu.Unlock()
	if previous != nil && previous != conn {
		previous.Close()
	}
	return map[string]any{"ok": true, "target": target, "version": result["value"]}, nil
}
func (s *Service) scripts(ctx context.Context, args map[string]any) (any, error) {
	conn := s.connForArgs(ctx, args)
	if conn == nil {
		return notConnected(), nil
	}
	id, uri := str(args, "script_id"), str(args, "url")
	rows := conn.Buffer.Scripts()
	if id == "" && uri == "" {
		items := []any{}
		for _, r := range rows[:min(len(rows), 300)] {
			items = append(items, map[string]any{"scriptId": r["scriptId"], "url": r["url"], "length": r["length"]})
		}
		return map[string]any{"ok": true, "count": len(rows), "index": conn.Buffer.ScriptStatus(), "items": items}, nil
	}
	offset, limit := integer(args, "offset"), integer(args, "max_bytes")
	if offset < 0 || limit < 1 || limit > 40000 {
		return nil, errors.New("offset 应 ≥ 0，max_bytes 应为 1–40000")
	}
	if id == "" {
		for _, r := range rows {
			if r["url"] == uri {
				id = fmt.Sprint(r["scriptId"])
				break
			}
		}
	}
	if id == "" {
		return nil, errors.New("找不到该 URL 的脚本")
	}
	raw, err := conn.Send(ctx, "Debugger.getScriptSource", map[string]any{"scriptId": id}, "")
	if err != nil {
		return nil, err
	}
	var response map[string]any
	json.Unmarshal(raw, &response)
	text, _ := response["scriptSource"].(string)
	chars := []rune(text)
	end := min(offset+limit, len(chars))
	start := min(offset, len(chars))
	var next any
	if end < len(chars) {
		next = end
	}
	return map[string]any{"ok": true, "bytes": len(chars), "total_bytes": len(chars), "offset": offset, "returned_bytes": end - start, "truncated": end < len(chars), "next_offset": next, "scriptSource": string(chars[start:end])}, nil
}
func (s *Service) Resource(uri string) (any, error) {
	switch uri {
	case "wmpf://status":
		return s.Paths.Describe(), nil
	case "wmpf://reference/netlog":
		return netlog.Trigger(), nil
	}
	refs, err := contract.References()
	if err != nil {
		return nil, err
	}
	if raw := refs[uri]; raw != nil {
		return raw, nil
	}
	return nil, errors.New("resource not found")
}
