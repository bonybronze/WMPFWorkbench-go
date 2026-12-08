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

	// Optional Set-of-Mark annotation boxes for recent @eN elements.
	annotatedCount := 0
	if annotate {
		auto := s.automationFor(ws, conn)
		refs := auto.snapshotRefs()
		red := color.RGBA{R: 230, G: 57, B: 70, A: 255}
		for _, r := range refs {
			if r.IsH5 {
				continue
			}
			// Approximate client offset for full window mode (7px left border typical on Win11 WMPF).
			ox, oy := r.FrameX+r.X, r.FrameY+r.Y
			if actualMode == "window" {
				ox += 7
			}
			drawAnnotationBox(img, int(ox), int(oy), int(r.W), int(r.H), red)
			annotatedCount++
		}
	}

	mean, std, nonZeroRatio, nonBlank := computeImageStats(img)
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
