package contract

import (
	"encoding/json"
	"testing"
)

func TestFrozenCatalog(t *testing.T) {
	tools, resources, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) < 40 || len(resources) < 4 {
		t.Fatalf("catalog: %d tools / %d resources", len(tools), len(resources))
	}
	hasSelect := false
	for _, tool := range tools {
		if tool.Name == "cdp_select" {
			hasSelect = true
		}
	}
	if !hasSelect {
		t.Fatal("cdp_select must be in the frozen catalog for explicit multi-session switching")
	}
	seen := map[string]bool{}
	for _, tool := range tools {
		if seen[tool.Name] || tool.Name == "source_export" {
			t.Fatalf("unexpected tool %s", tool.Name)
		}
		seen[tool.Name] = true
		var schema map[string]any
		if json.Unmarshal(tool.InputSchema, &schema) != nil || schema["type"] != "object" {
			t.Fatalf("invalid schema %s", tool.Name)
		}
	}
	if !seen["cdp_events"] {
		t.Fatal("missing event tool")
	}
	if !seen["set_window_visibility"] {
		t.Fatal("missing set_window_visibility tool for per-applet window control")
	}
	mustSupportSessionID := []string{
		"close_runtime", "set_window_visibility", "jump_mini_program", "confirm_phone_dialog",
		"cdp_connect", "cdp_select", "cdp_evaluate", "cdp_send", "cdp_events", "cdp_scripts",
		"cdp.breakpoint", "fetch", "network", "console.list", "console.eval",
		"cloud_capture.install", "cloud_capture.list", "cloud_capture.replay", "cloud_capture.delete",
		"wxapi.capture", "wxapi.list", "wxapi.replay", "wxapi.delete",
		"route.list", "route.navigate", "route.guard", "userscript.reload",
		"get_app_detail", "extract_api_surface", "decrypt_wxapkg", "export_mini_program",
		"scan.run", "package.resolve",
		"applet.inspect", "applet.act", "applet.screenshot", "applet.trace",
	}
	byName := map[string]Tool{}
	for _, tool := range tools {
		byName[tool.Name] = tool
	}
	for _, name := range mustSupportSessionID {
		tool, ok := byName[name]
		if !ok {
			t.Fatalf("expected tool %s in catalog", name)
		}
		var schema map[string]any
		_ = json.Unmarshal(tool.InputSchema, &schema)
		props, _ := schema["properties"].(map[string]any)
		if props == nil || props["session_id"] == nil {
			t.Fatalf("tool %s must declare session_id in inputSchema.properties", name)
		}
	}
}
