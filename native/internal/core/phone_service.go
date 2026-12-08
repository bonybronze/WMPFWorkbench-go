package core

import (
	"context"
	"os"
	"time"
)

// confirmPhoneDialog implements the confirm_phone_dialog MCP tool. It never
// touches CDP: the phone-auth dialog is Chromium Views, so instead it queues a
// manual action and/or flips the persistent auto-allow switch through the same
// TempDir token files the native hook (tools/native_phone_hook.js) watches.
//
// Semantics:
//   - auto is only written when the caller passed it, so a bare call never
//     changes the switch ("不带参数=单纯手动能力").
//   - a bare call (no action, no auto) defaults to confirming the live dialog.
func (s *Service) confirmPhoneDialog(ctx context.Context, args phoneArgs) (any, error) {
	auto := phoneAutoEnabled()
	result := map[string]any{
		"ok":                true,
		"session_id":        args.SessionID,
		"auto":              auto,
		"auto_changed":      false,
		"manual_dispatched": false,
		"confirmed":         false,
		"result":            "",
	}
	if args.HasAuto {
		if err := setPhoneAutoFlag(args.Auto); err != nil {
			result["ok"] = false
			result["error"] = "写入自动允许开关失败: " + err.Error()
			return result, nil
		}
		result["auto"] = args.Auto
		result["auto_changed"] = true
	}
	if !args.HasAction {
		return result, nil
	}

	sid := args.SessionID
	if sid == "" {
		sid = s.clientDefaultSessionID(ctx)
	}
	controlID := s.hostControlID(sid)
	// Clear any stale result first so an earlier call can never confirm this one.
	for _, path := range phoneControlPaths("wmpf-phone-result", controlID) {
		_ = os.Remove(path)
	}
	actionPaths := phoneActionPaths(controlID)
	token := phoneToken(args.Action)
	for _, path := range actionPaths {
		if err := os.WriteFile(path, []byte(token+"\n"), 0600); err != nil {
			result["ok"] = false
			result["error"] = "写入手动动作失败: " + err.Error()
			return result, nil
		}
	}
	defer func() {
		for _, path := range actionPaths {
			_ = os.Remove(path)
		}
	}()
	result["manual_dispatched"] = true

	deadline := time.Now().Add(time.Duration(args.TimeoutMS) * time.Millisecond)
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		if matchPhoneResult(controlID, token) {
			result["confirmed"] = true
			result["result"] = args.Action
			return result, nil
		}
		if time.Now().After(deadline) {
			result["error"] = "在超时前未观测到 native hook 完成动作（弹窗可能未显示或未就绪）"
			return result, nil
		}
		select {
		case <-ctx.Done():
			result["error"] = ctx.Err().Error()
			return result, nil
		case <-ticker.C:
		}
	}
}
