package core

import (
	"image"
	"image/color"
	"testing"
)

func TestIsNoiseRequestFiltersStaticAndTelemetry(t *testing.T) {
	noise := [][2]string{
		{"https://cdn.example.com/banner.png", "Image"},
		{"https://cdn.example.com/app.woff2", "Font"},
		{"https://badjs.weixinbridge.com/report", "XHR"},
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
