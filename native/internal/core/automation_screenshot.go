package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wmpfworkbench/internal/cdp"
)

type windowHostController interface {
	SessionHWND(sessionID string) uint64
	AcquireScreenshot(ctx context.Context, sessionID string) (func(), error)
}

func (s *Service) sessionHWND(sid string) uint64 {
	if s == nil || s.Runtime == nil || sid == "" {
		return 0
	}
	if wc, ok := s.Runtime.(windowHostController); ok {
		if h := wc.SessionHWND(sid); h > 0 {
			return h
		}
	}
	for _, row := range s.Sessions() {
		if str(row, "session_id") == sid {
			switch v := row["window_hwnd"].(type) {
			case uint64:
				return v
			case int64:
				if v > 0 {
					return uint64(v)
				}
			case float64:
				if v > 0 {
					return uint64(v)
				}
			}
		}
	}
	return 0
}

func computeImageStats(img image.Image) (mean, std, nonZeroRatio float64, nonBlank bool) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return 0, 0, 0, false
	}
	stepX := max(1, w/32)
	stepY := max(1, h/32)
	var sum, sum2 float64
	var n, nonZero int
	for y := b.Min.Y; y < b.Max.Y; y += stepY {
		for x := b.Min.X; x < b.Max.X; x += stepX {
			r, g, bl, _ := img.At(x, y).RGBA()
			rf, gf, bf := float64(r>>8), float64(g>>8), float64(bl>>8)
			lum := 0.299*rf + 0.587*gf + 0.114*bf
			sum += lum
			sum2 += lum * lum
			n++
			if rf > 0 || gf > 0 || bf > 0 {
				nonZero++
			}
		}
	}
	if n == 0 {
		return 0, 0, 0, false
	}
	mean = sum / float64(n)
	variance := math.Max(0, (sum2/float64(n))-(mean*mean))
	std = math.Sqrt(variance)
	nonZeroRatio = float64(nonZero) / float64(n)
	nonBlank = nonZeroRatio > 0.05 && std > 1.5
	return math.Round(mean*10) / 10, math.Round(std*10) / 10, math.Round(nonZeroRatio*1000) / 1000, nonBlank
}

func downscaleRGBA(src *image.RGBA, maxWidth int) (*image.RGBA, float64) {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if maxWidth <= 0 || sw <= maxWidth {
		return src, 1.0
	}
	scale := float64(maxWidth) / float64(sw)
	dw := maxWidth
	dh := max(1, int(math.Round(float64(sh)*scale)))
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		sy := min(sh-1, int(float64(y)/scale))
		for x := 0; x < dw; x++ {
			sx := min(sw-1, int(float64(x)/scale))
			dst.SetRGBA(x, y, src.RGBAAt(b.Min.X+sx, b.Min.Y+sy))
		}
	}
	return dst, scale
}

func (s *Service) appletScreenshot(ctx context.Context, args map[string]any) (any, error) {
	conn, ws, sid, appid := s.resolveAutomationTarget(ctx, args)
	if conn == nil && sid == "" {
		return notConnected(), nil
	}
	if conn == nil && sid != "" && s.sessionHWND(sid) == 0 {
		return s.sessionUnavailableResponse(sid), nil
	}

	// Acquire per-shared-host screenshot semaphore so concurrent agents never spike GPU/RAM.
	if wc, ok := s.Runtime.(windowHostController); ok && sid != "" {
		release, err := wc.AcquireScreenshot(ctx, sid)
		if err != nil {
			return map[string]any{"ok": false, "session_id": sid, "error": "等待截屏并发锁超时: " + err.Error()}, nil
		}
		defer release()
	}

	mode := strings.ToLower(strings.TrimSpace(str(args, "mode")))
	if mode == "" {
		mode = "window"
	}
	format := strings.ToLower(strings.TrimSpace(str(args, "format")))
	if format != "png" {
		format = "jpeg"
	}
	quality := integer(args, "quality")
	if quality < 30 || quality > 95 {
		quality = 80
	}
	maxWidth := integer(args, "max_width")
	if maxWidth <= 0 {
		maxWidth = 960
	}
	annotate := boolean(args, "annotate")
	drawGrid := boolean(args, "grid")
	returnB64 := boolean(args, "return_base64")

	var img *image.RGBA
	origW, origH := 0, 0
	actualMode := mode
	hwnd := s.sessionHWND(sid)
	fallbackReason := ""

	if mode == "window" {
		if hwnd > 0 {
			captured, w, h, err := captureWindowRGBA(hwnd)
			if err == nil && captured != nil {
				img, origW, origH = captured, w, h
			} else if err != nil {
				fallbackReason = err.Error()
			}
		} else {
			fallbackReason = "window_hwnd 尚未绑定"
		}
	}

	// Fallback to CDP Page.captureScreenshot if mode=="cdp" or native window capture unavailable.
	if img == nil {
		if conn == nil {
			return map[string]any{"ok": false, "session_id": sid, "error": "截屏失败: " + fallbackReason}, nil
		}
		actualMode = "cdp"
		raw, err := conn.Send(ctx, "Page.captureScreenshot", map[string]any{"format": "png"}, "")
		if err != nil {
			return map[string]any{"ok": false, "session_id": sid, "error": "CDP 截屏失败: " + err.Error()}, nil
		}
		var env struct {
			Data string `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil || env.Data == "" {
			return map[string]any{"ok": false, "session_id": sid, "error": "CDP 截屏数据为空"}, nil
		}
		decoded, err := base64.StdEncoding.DecodeString(env.Data)
		if err != nil {
			return map[string]any{"ok": false, "session_id": sid, "error": "CDP 截屏解码失败: " + err.Error()}, nil
		}
		srcImg, err := png.Decode(bytes.NewReader(decoded))
		if err != nil {
			return map[string]any{"ok": false, "session_id": sid, "error": "PNG 解析失败: " + err.Error()}, nil
		}
		b := srcImg.Bounds()
		origW, origH = b.Dx(), b.Dy()
		rgba := image.NewRGBA(image.Rect(0, 0, origW, origH))
		for y := 0; y < origH; y++ {
			for x := 0; x < origW; x++ {
				rgba.Set(x, y, srcImg.At(b.Min.X+x, b.Min.Y+y))
			}
		}
		img = rgba
	}

	// Compute image luma stats on the raw captured frame before adding visual overlays
	// so non_blank strictly reflects real mini-program content, not our grid/boxes.
	mean, std, nonZeroRatio, nonBlank := computeImageStats(img)

	// Optional coordinate ruler grid (100px steps in original window coordinates)
	// so vision agents can read exact (x, y) for tap_xy(coord_space="window") with 0 guesswork.
	if drawGrid {
		drawCoordinateGrid(img, 100)
	}

	// Map the active page-frame from CSS pixels into window physical pixels.
	// Everything returned to callers uses this space (same as tap_xy(window)
	// and the captured image), so screenshots and coordinates stay aligned at
	// any DPI scaling.
	var geo frameGeometry
	hasGeo := false
	if conn != nil && hwnd > 0 {
		if g, gerr := s.windowGeometry(ctx, conn, sid); gerr == nil {
			geo, hasGeo = g, true
		}
	}

	// Optional Set-of-Mark annotation boxes + @eN tags for recent elements.
	annotatedCount := 0
	if annotate {
		auto := s.automationFor(ws, conn)
		refs := auto.snapshotRefs()
		red := color.RGBA{R: 230, G: 57, B: 70, A: 255}
		for _, r := range refs {
			if r.IsH5 {
				continue
			}
			ox, oy := r.FrameX+r.X, r.FrameY+r.Y
			ow, oh := r.W, r.H
			if hasGeo {
				ox = float64(geo.RendererX) + (r.FrameX+r.X)*geo.ScaleX
				oy = float64(geo.RendererY) + (r.FrameY+r.Y)*geo.ScaleY
				ow, oh = r.W*geo.ScaleX, r.H*geo.ScaleY
			} else if actualMode == "window" {
				// Legacy fallback when layout/CDP is unavailable.
				ox += 7
			}
			drawAnnotationBox(img, int(ox), int(oy), int(ow), int(oh), red)
			drawBitmapTag(img, int(ox)+2, int(oy)+2, r.Ref, red)
			annotatedCount++
		}
	}

	scaled, scale := downscaleRGBA(img, maxWidth)

	var buf bytes.Buffer
	ext := "jpg"
	if format == "png" {
		ext = "png"
		if err := png.Encode(&buf, scaled); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
	} else {
		if err := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: quality}); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
	}

	dir := filepath.Join(s.Paths.Data, "desktop", "sessions", sid, "screenshots")
	if sid == "" || !validSessionID(sid) {
		dir = filepath.Join(s.Paths.Out, "screenshots")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}
	outPath := filepath.Join(dir, fmt.Sprintf("shot-%s-%d.%s", actualMode, time.Now().UnixMilli(), ext))
	if err := os.WriteFile(outPath, buf.Bytes(), 0600); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, nil
	}

	out := map[string]any{
		"ok":              true,
		"session_id":      sid,
		"appid":           appid,
		"mode":            actualMode,
		"coord_space":     map[bool]string{true: "window", false: "webview"}[actualMode == "window"],
		"path":            outPath,
		"format":          format,
		"bytes":           buf.Len(),
		"window_width":    origW,
		"window_height":   origH,
		"image_width":     scaled.Bounds().Dx(),
		"image_height":    scaled.Bounds().Dy(),
		"scale":           math.Round(scale*1000) / 1000,
		"non_blank":       nonBlank,
		"luma_mean":       mean,
		"luma_std":        std,
		"non_zero_ratio":  nonZeroRatio,
		"annotated_count": annotatedCount,
		"grid_overlay":    drawGrid,
	}
	if drawGrid {
		out["grid_coord_space"] = out["coord_space"]
		out["grid_step_px"] = 100
		out["grid_note"] = "网格刻度已在缩放前按原始窗口坐标绘制，直接读取标尺数字传给 tap_xy(coord_space='" + str(out, "coord_space") + "') 即可，无需再乘除 scale"
	}
	if hasGeo {
		out["geometry"] = geometryMap(geo)
		out["content_rect_space"] = "window_physical"
		out["dpi_scale"] = map[string]any{"x": geo.ScaleX, "y": geo.ScaleY}
		if geo.ActiveW > 0 && geo.ActiveH > 0 {
			out["content_rect"] = map[string]any{"x": geo.ActiveX, "y": geo.ActiveY, "w": geo.ActiveW, "h": geo.ActiveH}
		}
		if !geo.Stable {
			out["geometry_warning"] = geo.Note
		}
	}
	if hwnd > 0 {
		out["window_hwnd"] = hwnd
	}
	if fallbackReason != "" {
		out["fallback_reason"] = fallbackReason
	}
	if returnB64 {
		if buf.Len() <= 35000 {
			out["base64"] = base64.StdEncoding.EncodeToString(buf.Bytes())
		} else {
			out["base64_omitted"] = "图片体积超过 MCP 响应安全上限，请直接读取 path 文件"
		}
	}
	return out, nil
}

func numArg(args map[string]any, key string) (float64, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

func (s *Service) actTapXY(ctx context.Context, conn *cdp.Session, sid string, args map[string]any) (map[string]any, error) {
	x, okX := numArg(args, "x")
	y, okY := numArg(args, "y")
	if !okX || !okY {
		return map[string]any{"ok": false, "error": "tap_xy 需要数字坐标 x 与 y"}, nil
	}
	coordSpace := strings.ToLower(strings.TrimSpace(str(args, "coord_space")))
	if coordSpace == "" {
		coordSpace = "window"
	}
	inputMode := strings.ToLower(strings.TrimSpace(str(args, "input_mode")))
	if inputMode == "" {
		inputMode = "auto"
	}

	if coordSpace == "webview" || inputMode == "cdp" {
		if err := dispatchCDPMouseClick(ctx, conn, x, y); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "coord_space": "webview", "input_mode": "cdp", "point": map[string]any{"x": x, "y": y}}, nil
	}

	hwnd := s.sessionHWND(sid)
	if hwnd == 0 {
		// Graceful fallback to CDP if HWND is not bound (e.g., external CDP target).
		if err := dispatchCDPMouseClick(ctx, conn, x, y); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "coord_space": "webview", "input_mode": "cdp_fallback", "point": map[string]any{"x": x, "y": y}}, nil
	}

	// Preflight: map the active page-frame into window physical pixels. Window
	// coordinates are only trustworthy when the active frame actually covers the
	// renderer; a page transition or a split layout leaves it offset, and a click
	// derived from a stale screenshot would land on the wrong pane.
	var geo frameGeometry
	hasGeo := false
	if conn != nil {
		if g, gerr := s.windowGeometry(ctx, conn, sid); gerr == nil {
			geo, hasGeo = g, true
		}
	}
	if boolean(args, "require_stable") {
		if !hasGeo {
			return map[string]any{"ok": false, "code": "window_unstable", "session_id": sid,
				"error": "无法读取窗口几何（CDP 或 HWND 不可用），已拒绝窗口坐标点击"}, nil
		}
		if geo.Available && !geo.Stable {
			return map[string]any{"ok": false, "code": "window_unstable", "session_id": sid,
				"error":    geo.Note,
				"geometry": geometryMap(geo),
				"hint":     "等待页面过渡完成后重试，或改用 coord_space=\"webview\"/applet.act(tap, ref=...)"}, nil
		}
	}

	px, py := int(math.Round(x)), int(math.Round(y))
	if coordSpace == "viewport_ratio" {
		w, h, err := getWindowDimensions(hwnd)
		if err != nil {
			return nil, err
		}
		px = int(math.Round(x * float64(w)))
		py = int(math.Round(y * float64(h)))
	}
	res, err := clickWindowPoint(hwnd, px, py, inputMode)
	if err != nil {
		return nil, err
	}
	res["coord_space"] = coordSpace
	if hasGeo {
		res["geometry"] = geometryMap(geo)
		if !geo.Stable {
			res["geometry_warning"] = geo.Note
		}
	}
	return res, nil
}

func (s *Service) actSwipe(ctx context.Context, conn *cdp.Session, sid string, args map[string]any) (map[string]any, error) {
	x1, ok1 := numArg(args, "from_x")
	y1, ok2 := numArg(args, "from_y")
	x2, ok3 := numArg(args, "to_x")
	y2, ok4 := numArg(args, "to_y")
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return map[string]any{"ok": false, "error": "swipe 需要 from_x, from_y, to_x, to_y"}, nil
	}
	dur := integer(args, "duration_ms")
	if dur <= 0 {
		dur = 260
	}
	coordSpace := strings.ToLower(strings.TrimSpace(str(args, "coord_space")))
	if coordSpace == "" {
		coordSpace = "window"
	}

	hwnd := s.sessionHWND(sid)
	if coordSpace != "webview" && hwnd > 0 {
		px1, py1, px2, py2 := int(math.Round(x1)), int(math.Round(y1)), int(math.Round(x2)), int(math.Round(y2))
		if coordSpace == "viewport_ratio" {
			w, h, err := getWindowDimensions(hwnd)
			if err != nil {
				return nil, err
			}
			px1, py1 = int(math.Round(x1*float64(w))), int(math.Round(y1*float64(h)))
			px2, py2 = int(math.Round(x2*float64(w))), int(math.Round(y2*float64(h)))
		}
		res, err := swipeWindowPoints(hwnd, px1, py1, px2, py2, dur)
		if err != nil {
			return nil, err
		}
		res["coord_space"] = coordSpace
		return res, nil
	}

	// CDP drag fallback for webview coord_space or unbound HWND.
	if conn == nil {
		return nil, errors.New("CDP 未连接且未绑定窗口 HWND")
	}
	steps := max(4, min(30, dur/25))
	delay := time.Duration(dur/steps) * time.Millisecond
	_, _ = conn.Send(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x1, "y": y1, "button": "none"}, "")
	_, _ = conn.Send(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": x1, "y": y1, "button": "left", "buttons": 1, "clickCount": 1}, "")
	for i := 1; i <= steps; i++ {
		t := float64(i) / float64(steps)
		cx := x1 + (x2-x1)*t
		cy := y1 + (y2-y1)*t
		_, _ = conn.Send(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": cx, "y": cy, "button": "left", "buttons": 1}, "")
		time.Sleep(delay)
	}
	_, _ = conn.Send(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": x2, "y": y2, "button": "left", "buttons": 0, "clickCount": 1}, "")
	return map[string]any{"ok": true, "coord_space": "webview", "input_mode": "cdp", "duration_ms": dur}, nil
}

// 3x5 compact pixel font for crisp zero-dependency coordinate & @eN labels.
var miniGlyphs = map[rune][5]uint8{
	'0': {0b111, 0b101, 0b101, 0b101, 0b111},
	'1': {0b010, 0b110, 0b010, 0b010, 0b111},
	'2': {0b111, 0b001, 0b111, 0b100, 0b111},
	'3': {0b111, 0b001, 0b111, 0b001, 0b111},
	'4': {0b101, 0b101, 0b111, 0b001, 0b001},
	'5': {0b111, 0b100, 0b111, 0b001, 0b111},
	'6': {0b111, 0b100, 0b111, 0b101, 0b111},
	'7': {0b111, 0b001, 0b001, 0b010, 0b010},
	'8': {0b111, 0b101, 0b111, 0b101, 0b111},
	'9': {0b111, 0b101, 0b111, 0b001, 0b111},
	'e': {0b000, 0b111, 0b111, 0b100, 0b111},
	'h': {0b100, 0b100, 0b111, 0b101, 0b101},
	'@': {0b111, 0b101, 0b111, 0b100, 0b111},
}

func drawBitmapTag(img *image.RGBA, x, y int, label string, bg color.RGBA) {
	if img == nil || label == "" {
		return
	}
	scale := 2
	charW := 4 * scale
	pad := 2
	boxW := len(label)*charW + pad*2
	boxH := 5*scale + pad*2
	b := img.Bounds()
	for yy := y; yy < y+boxH; yy++ {
		if yy < b.Min.Y || yy >= b.Max.Y {
			continue
		}
		for xx := x; xx < x+boxW; xx++ {
			if xx < b.Min.X || xx >= b.Max.X {
				continue
			}
			img.SetRGBA(xx, yy, bg)
		}
	}
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	cx := x + pad
	for _, ch := range strings.ToLower(label) {
		g, ok := miniGlyphs[ch]
		if ok {
			for row := 0; row < 5; row++ {
				for col := 0; col < 3; col++ {
					if (g[row]>>(2-col))&1 == 1 {
						for dy := 0; dy < scale; dy++ {
							for dx := 0; dx < scale; dx++ {
								px, py := cx+col*scale+dx, y+pad+row*scale+dy
								if px >= b.Min.X && px < b.Max.X && py >= b.Min.Y && py < b.Max.Y {
									img.SetRGBA(px, py, white)
								}
							}
						}
					}
				}
			}
		}
		cx += charW
	}
}

func drawCoordinateGrid(img *image.RGBA, step int) {
	if img == nil || step < 20 {
		return
	}
	b := img.Bounds()
	blendPixel := func(x, y int, cr, cg, cb uint8) {
		if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
			return
		}
		orig := img.RGBAAt(x, y)
		img.SetRGBA(x, y, color.RGBA{
			R: uint8((int(orig.R)*2 + int(cr)) / 3),
			G: uint8((int(orig.G)*2 + int(cg)) / 3),
			B: uint8((int(orig.B)*2 + int(cb)) / 3),
			A: 255,
		})
	}
	tagBG := color.RGBA{R: 20, G: 90, B: 140, A: 255}
	for x := step; x < b.Dx(); x += step {
		for y := b.Min.Y; y < b.Max.Y; y++ {
			blendPixel(b.Min.X+x, y, 0, 180, 255)
		}
		drawBitmapTag(img, b.Min.X+x+2, b.Min.Y+4, fmt.Sprintf("%d", x), tagBG)
	}
	for y := step; y < b.Dy(); y += step {
		for x := b.Min.X; x < b.Max.X; x++ {
			blendPixel(x, b.Min.Y+y, 0, 180, 255)
		}
		drawBitmapTag(img, b.Min.X+4, b.Min.Y+y+2, fmt.Sprintf("%d", y), tagBG)
	}
}
