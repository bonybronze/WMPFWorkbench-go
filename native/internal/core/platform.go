package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"wmpfworkbench/internal/cdp"
)

// platform.spoof talks to tools/native_platform_hook.js, which runs inside the
// WeChatAppEx browser shell. The hook attaches instruction-level probes at the
// three WMPF system-info builders (flue+0x264BF9D / 0x264DE24 / 0x2733492) so
// miniapp-facing wx.getSystemInfo/getSystemInfoSync/getSystemInfoAsync/
// getDeviceInfo report a mobile platform while the shared "windows" literal
// (flue+0xB1F15A6) and __wxConfig.platform stay "windows" for the base library.
//
// Like the phone switch, coordination is a flag file in TempDir; the hook polls
// it and applies or reverts the patch live, so no relaunch is needed.
const platformFlagName = "wmpf-mobile-platform.flag"

// platformOffValues are accepted "restore windows" spellings. "windows" is
// included so a caller can name the thing it wants instead of a negation.
var platformOffValues = map[string]bool{"off": true, "0": true, "windows": true}

func platformFlagPath() string { return filepath.Join(os.TempDir(), platformFlagName) }

// platformRawFlag returns the flag contents, or "" when the file is absent.
func platformRawFlag() string {
	raw, err := os.ReadFile(platformFlagPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// platformEffective maps the flag to what the runtime will report. The hook uses
// the same mapping, so this is a description of the applied state, not a guess:
// absent/off -> windows, android -> android.
func platformEffective(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "android":
		return "android"
	default:
		return "windows"
	}
}

type platformArgs struct {
	Value    string
	HasValue bool
}

func validatePlatformArgs(args map[string]any) (platformArgs, error) {
	out := platformArgs{}
	raw, ok := args["value"]
	if !ok {
		return out, nil
	}
	s, ok := raw.(string)
	if !ok {
		return out, errors.New("value must be a string")
	}
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return out, nil
	}
	if s != "android" && !platformOffValues[s] {
		return out, errors.New(`value must be "android" or "off"`)
	}
	out.Value = s
	out.HasValue = true
	return out, nil
}

// platformTargetFromFlag returns the spoof target ("android") when enabled or
// "" when the switch is off.
func platformTargetFromFlag() string {
	if p := platformEffective(platformRawFlag()); p != "windows" {
		return p
	}
	return ""
}

// androidModeEnabled reports the product switch behind the GUI checkbox and the
// MCP launch argument. A fresh install has no key and the product default is ON,
// so applets open as Android unless someone explicitly turns it off.
func (s *Service) androidModeEnabled() bool {
	if s == nil || s.Config == nil {
		return true
	}
	values, err := s.Config.Read()
	if err != nil {
		return true
	}
	if v, ok := values["android_mode"].(bool); ok {
		return v
	}
	return true
}

// syncPlatformSpoofAll installs or clears the JS platform spoof wrapper across
// all pooled/active CDP connections so concurrent mini-programs stay in step
// with the global native flag.
func (s *Service) syncPlatformSpoofAll(ctx context.Context, target string) int {
	if s == nil || s.Dynamic == nil {
		return 0
	}
	s.mu.Lock()
	conns := []*cdp.Session{}
	seen := map[*cdp.Session]bool{}
	for _, conn := range s.cdpPool {
		if conn != nil && !seen[conn] {
			seen[conn] = true
			conns = append(conns, conn)
		}
	}
	if s.session != nil && !seen[s.session] {
		conns = append(conns, s.session)
	}
	s.mu.Unlock()
	if len(conns) == 0 {
		if _, err := s.Dynamic.PlatformSpoofInstall(ctx, target); err == nil {
			return 1
		}
		return 0
	}
	synced := 0
	for _, conn := range conns {
		if _, err := s.Dynamic.WithCDP(conn).PlatformSpoofInstall(ctx, target); err == nil {
			synced++
		}
	}
	return synced
}

// syncAndroidFlag writes the configured android_mode to the native hook flag
// file without injecting JS into unrelated already-running CDP sessions.
func (s *Service) syncAndroidFlag() {
	if s == nil {
		return
	}
	value := "0"
	if s.androidModeEnabled() {
		value = "android"
	}
	_ = os.WriteFile(platformFlagPath(), []byte(value), 0600)
}

// syncAndroidMode mirrors the switch into the native hook flag and all active
// miniapp JS wrappers. Safe to call repeatedly: the hook polls the flag, and
// re-evaluating the wrapper only replaces its target.
func (s *Service) syncAndroidMode(ctx context.Context) {
	if s == nil {
		return
	}
	s.syncAndroidFlag()
	s.syncPlatformSpoofAll(ctx, platformTargetFromFlag())
}

// platformSpoof implements the platform.spoof MCP tool. A bare call only reads
// the switch, so reporting state never changes it.
func (s *Service) platformSpoof(ctx context.Context, args platformArgs) (any, error) {
	raw := platformRawFlag()
	result := map[string]any{
		"ok":        true,
		"enabled":   strings.EqualFold(raw, "android"),
		"platform":  platformEffective(raw),
		"flag":      raw,
		"flag_path": platformFlagPath(),
		"changed":   false,
	}
	if !args.HasValue {
		return result, nil
	}
	value := args.Value
	if platformOffValues[value] {
		value = "0"
	}
	if err := os.WriteFile(platformFlagPath(), []byte(value), 0600); err != nil {
		result["ok"] = false
		result["error"] = "写入平台开关失败: " + err.Error()
		return result, nil
	}
	result["changed"] = true
	result["enabled"] = value == "android"
	result["platform"] = platformEffective(value)
	result["flag"] = value
	// Keep the GUI checkbox and later MCP launches on the same value: the config
	// key is the durable switch, the flag file is the runtime mirror.
	if s != nil && s.Config != nil {
		_, _ = s.Config.Update(ctx, map[string]any{"android_mode": value == "android"})
	}
	result["sessions_synced"] = s.syncPlatformSpoofAll(ctx, platformTargetFromFlag())
	return result, nil
}
