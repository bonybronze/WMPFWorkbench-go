package core

import (
	"context"
	"image"
	"image/color"
	"path/filepath"
	"testing"
	"time"

	"wmpfworkbench/internal/netdb"
)

func TestIsNoiseRequestFiltersStaticAndTelemetry(t *testing.T) {
	noise := [][2]string{
		{"https://cdn.example.com/banner.png", "Image"},
		{"https://cdn.example.com/app.woff2", "Font"},
		{"https://badjs.weixinbridge.com/report", "XHR"},
		{"https://api.datanexus.qq.com/report", "XHR"},
		{"https://aegis.qq.com/collect", "XHR"},
		{"https://servicewechat.com/wx123/1/page-frame.html", "Document"},
		{"https://wx.qlogo.cn/mmhead/abc", "Image"},
	}
	for _, tc := range noise {
		if !isNoiseRequest(tc[0], tc[1]) {
			t.Fatalf("expected noise=true for %q (%s)", tc[0], tc[1])
		}
	}
	business := [][2]string{
		{"https://api.example.com/v1/goods/list", "XHR"},
		{"https://shop.example.com/order/create?id=1", "Fetch"},
	}
	for _, tc := range business {
		if isNoiseRequest(tc[0], tc[1]) {
			t.Fatalf("expected noise=false for business API %q (%s)", tc[0], tc[1])
		}
	}
}

func TestComputeDataDiff(t *testing.T) {
	before := map[string]string{"loading": "true", "oldKey": "1", "same": "ok"}
	after := map[string]string{"loading": "false", "newKey": "a:3:...", "same": "ok"}
	diff := computeDataDiff(before, after)
	if diff["has_changes"] != true {
		t.Fatalf("expected has_changes=true: %+v", diff)
	}
	added := diff["added_keys"].([]string)
	changed := diff["changed_keys"].([]string)
	removed := diff["removed_keys"].([]string)
	if len(added) != 1 || added[0] != "newKey" || len(changed) != 1 || changed[0] != "loading" || len(removed) != 1 || removed[0] != "oldKey" {
		t.Fatalf("unexpected diff: %+v", diff)
	}
}

func TestSessionAutomationIsolationAndStaleRefs(t *testing.T) {
	svc := &Service{automations: map[string]*SessionAutomation{}}
	autoA := svc.automationFor("ws://127.0.0.1:62000", nil)
	autoB := svc.automationFor("ws://127.0.0.1:62001", nil)
	if autoA == autoB {
		t.Fatal("expected distinct SessionAutomation instances per session")
	}

	autoA.setRefs(1, []uiRef{{Ref: "@e1", PageGen: 1, Text: "App A Button"}})
	autoB.setRefs(1, []uiRef{{Ref: "@e1", PageGen: 1, Text: "App B Button"}})

	rA, gA, okA := autoA.getRef("@e1")
	rB, gB, okB := autoB.getRef("@e1")
	if !okA || !okB || rA.Text != "App A Button" || rB.Text != "App B Button" || gA != 1 || gB != 1 {
		t.Fatalf("ref isolation failed: A=%+v B=%+v", rA, rB)
	}

	// Updating B's refs must not mutate A's generation or refs.
	autoB.setRefs(2, []uiRef{{Ref: "@e1", PageGen: 2, Text: "App B Page 2"}})
	rA2, gA2, _ := autoA.getRef("@e1")
	if gA2 != 1 || rA2.Text != "App A Button" {
		t.Fatalf("updating B corrupted A: gen=%d ref=%+v", gA2, rA2)
	}

	stepID := autoA.appendTrace(actionTraceStep{Action: "tap", RouteBefore: "a", RouteAfter: "b", OK: true})
	if stepID != 1 || len(autoA.listTrace(10)) != 1 || len(autoB.listTrace(10)) != 0 {
		t.Fatalf("trace isolation failed: A=%d B=%d", len(autoA.listTrace(10)), len(autoB.listTrace(10)))
	}
}

func TestComputeImageStatsAndDownscale(t *testing.T) {
	// Pure black image must report nonBlank=false.
	black := image.NewRGBA(image.Rect(0, 0, 128, 128))
	_, _, _, nonBlank := computeImageStats(black)
	if nonBlank {
		t.Fatal("pure black image must be detected as blank")
	}

	// Patterned image must report nonBlank=true and downscale cleanly.
	patterned := image.NewRGBA(image.Rect(0, 0, 400, 800))
	for y := 0; y < 800; y++ {
		for x := 0; x < 400; x++ {
			if (x+y)%64 < 32 {
				patterned.SetRGBA(x, y, color.RGBA{R: 240, G: 240, B: 240, A: 255})
			} else {
				patterned.SetRGBA(x, y, color.RGBA{R: 30, G: 80, B: 200, A: 255})
			}
		}
	}
	mean, std, nonZero, ok := computeImageStats(patterned)
	if !ok || std < 20 || nonZero < 0.9 || mean <= 0 {
		t.Fatalf("patterned image stats invalid: mean=%v std=%v nonZero=%v nonBlank=%v", mean, std, nonZero, ok)
	}
	scaled, scale := downscaleRGBA(patterned, 200)
	if scaled.Bounds().Dx() != 200 || scaled.Bounds().Dy() != 400 || scale != 0.5 {
		t.Fatalf("unexpected downscale: %v scale=%v", scaled.Bounds(), scale)
	}
}

func TestActTapRejectsStaleRouteRef(t *testing.T) {
	svc := &Service{automations: map[string]*SessionAutomation{}}
	auto := svc.automationFor("ws://127.0.0.1:62000", nil)
	auto.setRefs(1, []uiRef{{
		Ref:       "@e11",
		Route:     "pages/index/index",
		WebviewID: 10,
		PageGen:   1,
		Text:      "文案提取",
	}})
	res, err := svc.actTap(context.Background(), nil, auto, causalSnap{
		Route:     "pages/md5/videoeditor",
		WebviewID: 11,
	}, map[string]any{"ref": "@e11"})
	if err != nil {
		t.Fatal(err)
	}
	if res["ok"] != false || res["code"] != "stale_ref" {
		t.Fatalf("expected stale_ref on route mismatch, got %+v", res)
	}
}

func TestNetworkOfflineQueryAndCaseInsensitiveType(t *testing.T) {
	dir := t.TempDir()
	store, err := netdb.Open(filepath.Join(dir, "network.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UnixMilli()
	store.Enqueue(&netdb.Record{
		RequestID:    "req-1",
		SessionID:    "sess-b",
		AppID:        "wx141bfb9b73c970a9",
		URL:          "https://shu.easygame2021.com/sync_xcx",
		Method:       "POST",
		ResourceType: "XHR",
		Status:       200,
		StartedMS:    now,
	})
	store.Enqueue(&netdb.Record{
		RequestID:    "req-2",
		SessionID:    "sess-b",
		AppID:        "wx141bfb9b73c970a9",
		URL:          "https://api.datanexus.qq.com/report",
		Method:       "POST",
		ResourceType: "XHR",
		Status:       200,
		StartedMS:    now + 10,
	})
	store.Flush(2 * time.Second)

	svc := &Service{netDB: store, network: newNetworkTool()}
	// Offline query (conn == nil) with lowercase type="xhr" must succeed against persisted DB.
	res, err := svc.network.Call(context.Background(), svc, map[string]any{
		"action":     "list",
		"session_id": "sess-b",
		"type":       "xhr",
		"limit":      20,
	})
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["ok"] != true || m["total"] != 2 {
		t.Fatalf("expected 2 offline xhr items, got %+v", m)
	}
	// Verify items key is populated (which collectCausalEvents reads).
	items, ok := m["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("expected items slice len 2, got %+v", m["items"])
	}
	// Offline query without session_id/appid still returns not_connected.
	res2, err := svc.network.Call(context.Background(), svc, map[string]any{"action": "list"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.(map[string]any)["code"] != "not_connected" {
		t.Fatalf("expected not_connected without target, got %+v", res2)
	}

	// Offline summary must deduplicate endpoints and strip analytics noise.
	res3, err := svc.network.Call(context.Background(), svc, map[string]any{
		"action":     "summary",
		"session_id": "sess-b",
	})
	if err != nil {
		t.Fatal(err)
	}
	sm := res3.(map[string]any)
	if sm["ok"] != true || sm["unique_endpoints"] != 1 || sm["filtered_noise_requests"] != 1 {
		t.Fatalf("unexpected offline summary: %+v", sm)
	}
}

func TestDrawCoordinateGridAndBitmapTag(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 420, 620))
	drawCoordinateGrid(img, 100)
	drawBitmapTag(img, 20, 40, "@e12", color.RGBA{R: 230, G: 57, B: 70, A: 255})
	if px := img.RGBAAt(100, 150); px.B == 0 {
		t.Fatalf("expected cyan grid line at (100,150), got %+v", px)
	}
	if px := img.RGBAAt(21, 41); px.R == 0 {
		t.Fatalf("expected red tag background at (21,41), got %+v", px)
	}
}

func TestSummarizeBusinessEndpointsClosedAccounting(t *testing.T) {
	records := []netdb.Record{
		{RequestID: "1", URL: "", Method: "GET", ResourceType: "Other"},
		{RequestID: "2", URL: "data:image/png;base64,AAAA", Method: "GET", ResourceType: "Other"},
		{RequestID: "3", URL: "wxfile://usr/cache.bin", Method: "GET", ResourceType: "Other"},
		{RequestID: "4", URL: "https://cdn.example.com/a.png", Method: "GET", ResourceType: "Image"},
		{RequestID: "5", URL: "https://api.datanexus.qq.com/report", Method: "POST", ResourceType: "XHR"},
		{RequestID: "6", URL: "https://api.biz.example.com/v1/order?id=1", Method: "POST", ResourceType: "XHR", Status: 200},
		{RequestID: "7", URL: "https://api.biz.example.com/v1/order?id=2", Method: "POST", ResourceType: "XHR", Status: 200},
	}
	eps, kept, filtered, breakdown := summarizeBusinessEndpoints(records, false, 40)
	if kept+filtered != len(records) {
		t.Fatalf("accounting mismatch: kept(%d) + filtered(%d) != total(%d)", kept, filtered, len(records))
	}
	if kept != 2 || filtered != 5 || len(eps) != 1 {
		t.Fatalf("expected kept=2 filtered=5 unique=1, got kept=%d filtered=%d unique=%d", kept, filtered, len(eps))
	}
	sumBreakdown := 0
	for _, c := range breakdown {
		sumBreakdown += c
	}
	if sumBreakdown != filtered || breakdown["image"] != 1 || breakdown["analytics"] != 1 || breakdown["empty_or_non_http"] != 3 {
		t.Fatalf("unexpected filtered breakdown: %+v (sum=%d, filtered=%d)", breakdown, sumBreakdown, filtered)
	}
}

func TestLaunchFailureMetaAndRecoverability(t *testing.T) {
	if !recoverableReadyFailureWithDetail("session_error", `Post "https://yybadaccess.3g.qq.com/pc_yyb_client/pcyyb_get_app_detail": EOF`) {
		t.Fatal("transient upstream EOF must be recoverable")
	}
	if !recoverableReadyFailureWithDetail("preload_only", "preload-5") {
		t.Fatal("preload_only must be recoverable")
	}
	if !recoverableReadyFailureWithDetail("host_reset", "host.applet_event code=200") {
		t.Fatal("host_reset must be recoverable")
	}
	if recoverableReadyFailureWithDetail("login_required", "error_code=-10") {
		t.Fatal("login_required must NOT be recoverable")
	}
	code, retriable, hint := launchFailureMeta("session_error", "context deadline exceeded")
	if code != "upstream_network_timeout" || !retriable || hint == "" {
		t.Fatalf("unexpected upstream timeout meta: code=%q retriable=%v hint=%q", code, retriable, hint)
	}
	code2, retriable2, _ := launchFailureMeta("login_required", "error_code=-10")
	if code2 != "login_required" || retriable2 {
		t.Fatalf("unexpected login_required meta: code=%q retriable=%v", code2, retriable2)
	}
	code3, retriable3, hint3 := launchFailureMeta("session_error", "该账号下小程序 wx1111111111111111 已在运行中（session_id=abc123）")
	if code3 != "already_running" || retriable3 || hint3 == "" {
		t.Fatalf("unexpected already_running meta: code=%q retriable=%v hint=%q", code3, retriable3, hint3)
	}
}
