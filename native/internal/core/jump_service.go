package core

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"wmpfworkbench/internal/cdp"
)

func cdpValue(raw json.RawMessage) (map[string]any, error) {
	var envelope struct {
		Result struct {
			Value map[string]any `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	return envelope.Result.Value, nil
}

func cdpEval(ctx context.Context, conn *cdp.Session, expression string) (map[string]any, error) {
	raw, err := conn.Send(ctx, "Runtime.evaluate", map[string]any{
		"expression": expression, "returnByValue": true, "awaitPromise": false,
	}, "")
	if err != nil {
		return nil, err
	}
	return cdpValue(raw)
}

// jumpMiniProgram triggers one navigateToMiniProgram; the native hook
// (tools/native_appid_hook.js) rewrites the destination AppID inside the native
// JSAPI implementation, so no DOM/button/confirmation interaction is needed.
func (s *Service) jumpMiniProgram(ctx context.Context, args jumpArgs) (any, error) {
	conn, ws := s.connAndWSForArgs(ctx, map[string]any{"session_id": args.SessionID})
	if conn == nil {
		if args.SessionID != "" {
			return map[string]any{"ok": false, "stage": "connect", "session_id": args.SessionID, "error": "会话未就绪或不存在"}, nil
		}
		return notConnected(), nil
	}
	sid := args.SessionID
	if sid == "" && ws != "" {
		if resolved, _ := s.launchForWS(ws); validSessionID(resolved) {
			sid = resolved
		}
	}
	controlID := s.hostControlID(sid)
	if sh := s.sharedHost(); sh != nil && sid != "" && sh.IsSharedHostSession(sid) {
		releaseJump, err := sh.AcquireBridgeJump(ctx, "")
		if err != nil {
			return map[string]any{"ok": false, "stage": "lock", "session_id": sid, "error": err.Error()}, nil
		}
		defer releaseJump()
		if err := sh.SetRoutePort(sid, args.TargetAppID, 0); err != nil {
			return map[string]any{"ok": false, "stage": "route_port", "session_id": sid, "error": err.Error()}, nil
		}
		for _, row := range s.Sessions() {
			if str(row, "session_id") == sid {
				if hidden, _ := row["window_hidden"].(bool); hidden {
					_, _ = sh.SetAppWindowHidden(sid, args.TargetAppID, true)
				}
				break
			}
		}
	}
	var armErr error
	if sid != "" {
		armErr = armNativeJumpHookForSession(sid, args.TargetAppID)
		if armErr == nil && controlID != "" && controlID != sid {
			armErr = armNativeJumpHookForSession(controlID, args.TargetAppID)
		}
		defer clearNativeJumpHookForSession(sid)
		if controlID != "" && controlID != sid {
			defer clearNativeJumpHookForSession(controlID)
		}
	} else {
		armErr = armNativeJumpHook(args.TargetAppID)
	}
	if armErr != nil {
		return map[string]any{"ok": false, "stage": "arm_native_hook", "session_id": sid, "error": armErr.Error()}, nil
	}
	if _, err := conn.Send(ctx, "Runtime.enable", map[string]any{}, ""); err != nil {
		return map[string]any{"ok": false, "stage": "runtime_enable", "session_id": sid, "error": err.Error()}, nil
	}
	trigger, err := cdpEval(ctx, conn, buildJumpTriggerScript(args.TargetAppID))
	if err != nil {
		return map[string]any{"ok": false, "stage": "trigger", "session_id": sid, "error": err.Error()}, nil
	}
	if ok, _ := trigger["ok"].(bool); !ok {
		return map[string]any{"ok": false, "stage": "trigger", "session_id": sid, "error": trigger["error"], "detail": trigger}, nil
	}

	deadline := time.Now().Add(jumpTimeout(args))
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var evidence map[string]any
	for {
		if now := time.Now(); now.After(deadline) {
			break
		}
		evidence, _ = cdpEval(ctx, conn, buildJumpEvidenceScript())
		for _, sess := range s.Sessions() {
			if state, _ := sess["state"].(string); state == "closed" || state == "error" {
				continue
			}
			if sid != "" && str(sess, "session_id") != sid {
				continue
			}
			if sess["active_appid"] == args.TargetAppID || sess["appid"] == args.TargetAppID {
				return map[string]any{
					"ok": true, "stage": "done", "session_id": str(sess, "session_id"),
					"target": args.TargetAppID,
					"active_appid": args.TargetAppID, "jumped": true,
					"native_hook": true, "evidence": evidence,
				}, nil
			}
		}
		if state, _ := evidence["state"].(string); state == "fail" {
			return map[string]any{
				"ok": false, "stage": "jump_api", "session_id": sid, "target": args.TargetAppID,
				"native_hook": true, "evidence": evidence,
			}, nil
		}
		select {
		case <-ctx.Done():
			return map[string]any{"ok": false, "stage": "timeout", "session_id": sid, "error": ctx.Err().Error(), "evidence": evidence}, nil
		case <-ticker.C:
		}
	}
	return map[string]any{
		"ok": false, "stage": "timeout", "session_id": sid, "target": args.TargetAppID,
		"native_hook": true, "evidence": evidence,
		"error": fmt.Sprintf("target %s did not become active within %dms", args.TargetAppID, args.TimeoutMS),
	}, nil
}
