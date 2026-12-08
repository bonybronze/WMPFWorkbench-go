package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var wxAppIDPattern = regexp.MustCompile(`^wx[0-9a-f]{16}$`)

type jumpArgs struct {
	TargetAppID string
	TimeoutMS   int
	SessionID   string
}

func validateJumpArgs(args map[string]any) (jumpArgs, error) {
	out := jumpArgs{}
	out.TargetAppID, _ = args["target_appid"].(string)
	if !wxAppIDPattern.MatchString(out.TargetAppID) {
		return out, errors.New("target_appid must match wx + 16 lowercase hex characters")
	}
	if raw, ok := args["session_id"]; ok && raw != nil {
		sid, ok := raw.(string)
		if !ok {
			return out, errors.New("session_id must be a string")
		}
		sid = strings.TrimSpace(sid)
		if sid != "" && !validSessionID(sid) {
			return out, errors.New("session_id 无效")
		}
		out.SessionID = sid
	}
	out.TimeoutMS = 20000
	if raw, ok := args["timeout_ms"]; ok {
		switch v := raw.(type) {
		case float64:
			out.TimeoutMS = int(v)
		case int:
			out.TimeoutMS = v
		case int64:
			out.TimeoutMS = int(v)
		default:
			return out, errors.New("timeout_ms must be an integer")
		}
	}
	if out.TimeoutMS < 1000 || out.TimeoutMS > 120000 {
		return out, errors.New("timeout_ms must be between 1000 and 120000")
	}
	return out, nil
}

func jsString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

// buildJumpTriggerScript fires one navigateToMiniProgram from the appContext
// iframe. The native hook (tools/native_appid_hook.js) rewrites the destination
// AppID inside the native JSAPI implementation, so no button, coordinate or
// confirmation-dialog interaction is involved.
func buildJumpTriggerScript(target string) string {
	return fmt.Sprintf(`(() => {
  const target = %s;
  const frame = document.querySelector('iframe[name=appContext]');
  if (!frame || !frame.contentWindow) return {ok:false, stage:'trigger', error:'appContext iframe missing'};
  const w = frame.contentWindow;
  const api = w.wx || w.WeixinJSBridge;
  if (!api || typeof api.navigateToMiniProgram !== 'function') {
    return {ok:false, stage:'trigger', error:'navigateToMiniProgram unavailable'};
  }
  w.__wmpfJumpEvidence = {target: target, state: 'invoked'};
  try {
    api.navigateToMiniProgram({
      appId: target,
      envVersion: 'release',
      success(r) { w.__wmpfJumpEvidence = {target: target, state: 'success', errMsg: (r && r.errMsg) || 'ok'}; },
      fail(r) { w.__wmpfJumpEvidence = {target: target, state: 'fail', errMsg: (r && r.errMsg) || 'fail'}; },
      complete(r) { if (w.__wmpfJumpEvidence) w.__wmpfJumpEvidence.complete = (r && r.errMsg) || 'complete'; }
    });
  } catch (e) {
    return {ok:false, stage:'trigger', error: String(e)};
  }
  return {ok:true, stage:'trigger', target: target};
})()`, jsString(target))
}

func buildJumpEvidenceScript() string {
	return `(() => { const f=document.querySelector('iframe[name=appContext]'); const w=f && f.contentWindow; return w ? (w.__wmpfJumpEvidence || null) : null; })()`
}

func nativeJumpFlagPaths() (targetFlag, armFlag string) {
	dir := os.TempDir()
	return filepath.Join(dir, "wmpf-jump-target-appid.txt"),
		filepath.Join(dir, "wmpf-jump-hook-arm.flag")
}

func armNativeJumpHook(target string) error {
	targetFlag, armFlag := nativeJumpFlagPaths()
	if err := os.WriteFile(targetFlag, []byte(target), 0600); err != nil {
		return err
	}
	return os.WriteFile(armFlag, []byte("1"), 0600)
}

func armNativeJumpHookForSession(sid, target string) error {
	if err := armNativeJumpHook(target); err != nil {
		return err
	}
	if validSessionID(sid) {
		dir := os.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "wmpf-jump-target-"+sid+".txt"), []byte(target), 0600); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "wmpf-jump-hook-arm-"+sid+".flag"), []byte("1"), 0600); err != nil {
			return err
		}
	}
	return nil
}

func clearNativeJumpHookForSession(sid string) {
	if !validSessionID(sid) {
		return
	}
	dir := os.TempDir()
	_ = os.Remove(filepath.Join(dir, "wmpf-jump-target-"+sid+".txt"))
	_ = os.Remove(filepath.Join(dir, "wmpf-jump-hook-arm-"+sid+".flag"))
}

func jumpTimeout(args jumpArgs) time.Duration {
	return time.Duration(args.TimeoutMS) * time.Millisecond
}
