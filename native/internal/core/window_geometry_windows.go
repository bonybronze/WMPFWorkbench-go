//go:build windows

package core

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"syscall"
	"unsafe"

	"wmpfworkbench/internal/cdp"
)

type cssFrame struct {
	Name   string  `json:"name"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	W      float64 `json:"w"`
	H      float64 `json:"h"`
	Active bool    `json:"active"`
}

type cssLayout struct {
	OK        bool       `json:"ok"`
	ViewportW float64    `json:"viewport_w"`
	ViewportH float64    `json:"viewport_h"`
	Frames    []cssFrame `json:"frames"`
	Active    *cssFrame  `json:"active"`
}

// windowLayoutJS reports the top-document viewport in CSS pixels and the rect of
// every iframe (page frames live in the top document as same-origin iframes).
const windowLayoutJS = `(() => {
  try {
    const out = {
      ok: true,
      viewport_w: document.documentElement ? document.documentElement.clientWidth : window.innerWidth,
      viewport_h: document.documentElement ? document.documentElement.clientHeight : window.innerHeight,
      frames: []
    };
    let active = null;
    try {
      const af = document.querySelector('iframe[name=appContext]');
      const aw = (af && af.contentWindow) || window;
      const pages = (aw && typeof aw.getCurrentPages === 'function') ? (aw.getCurrentPages() || []) : [];
      const top = pages.length ? pages[pages.length - 1] : null;
      const wid = top && top.__wxWebviewId__ != null ? Number(top.__wxWebviewId__) : 0;
      if (wid > 0) active = document.querySelector('iframe[name="page-frame_' + wid + '"]');
      if (!active) active = document.querySelector('iframe.page_frame');
    } catch (e) {}
    document.querySelectorAll('iframe').forEach((f) => {
      const r = f.getBoundingClientRect();
      out.frames.push({
        name: f.name || '', x: r.left, y: r.top, w: r.width, h: r.height,
        active: f === active
      });
    });
    if (active) {
      const r = active.getBoundingClientRect();
      out.active = { name: active.name || '', x: r.left, y: r.top, w: r.width, h: r.height, active: true };
    }
    return out;
  } catch (e) {
    return { ok: false };
  }
})()`

// readWindowRects returns the top-level window rect and the renderer child rect
// (Chrome_RenderWidgetHostHWND) in screen coordinates.
func readWindowRects(hwnd uint64) (winRect, winRect, error) {
	win, err := getWindowRect(uintptr(hwnd))
	if err != nil {
		return winRect{}, winRect{}, err
	}
	child, err := findRendererChild(uintptr(hwnd))
	if err != nil {
		return winRect{}, winRect{}, err
	}
	renderer, err := getWindowRect(child)
	if err != nil {
		return winRect{}, winRect{}, err
	}
	return win, renderer, nil
}

// findRendererChild picks the Chromium renderer child window. The D3D child
// does not process input, so it is only used as a last resort.
func findRendererChild(parent uintptr) (uintptr, error) {
	var fallback uintptr
	cb := syscall.NewCallback(func(ch uintptr, _ uintptr) uintptr {
		var buf [128]uint16
		n, _, _ := procGetClassNameW.Call(ch, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		cls := strings.ToLower(syscall.UTF16ToString(buf[:n]))
		if cls == "chrome_renderwidgethosthwnd" {
			fallback = ch
			return 0 // stop enumeration
		}
		if fallback == 0 && !strings.Contains(cls, "d3d") {
			fallback = ch
		}
		return 1
	})
	_, _, _ = procEnumChildWindows.Call(parent, cb, 0)
	if fallback == 0 {
		return 0, errors.New("找不到渲染子窗口（Chrome_RenderWidgetHostHWND）")
	}
	return fallback, nil
}

// computeFrameGeometry is pure so the CSS→physical mapping can be unit tested.
func computeFrameGeometry(win, renderer winRect, layout cssLayout) (frameGeometry, error) {
	rw := int(renderer.Right - renderer.Left)
	rh := int(renderer.Bottom - renderer.Top)
	if rw <= 0 || rh <= 0 {
		return frameGeometry{}, fmt.Errorf("渲染子窗口尺寸无效: %dx%d", rw, rh)
	}
	if layout.ViewportW <= 0 || layout.ViewportH <= 0 {
		return frameGeometry{}, errors.New("页面 viewport 尺寸无效")
	}
	g := frameGeometry{
		Available:  true,
		FrameCount: len(layout.Frames),
		WindowW:    int(win.Right - win.Left),
		WindowH:    int(win.Bottom - win.Top),
		RendererX:  int(renderer.Left - win.Left),
		RendererY:  int(renderer.Top - win.Top),
		RendererW:  rw,
		RendererH:  rh,
		ViewportW:  layout.ViewportW,
		ViewportH:  layout.ViewportH,
		ScaleX:     float64(rw) / layout.ViewportW,
		ScaleY:     float64(rh) / layout.ViewportH,
	}
	if layout.Active == nil {
		g.Note = "active page-frame 不存在（小游戏/Canvas 或页面尚未就绪）"
		return g, nil
	}
	f := layout.Active
	g.ActiveName = f.Name
	g.ActiveX = g.RendererX + int(math.Round(f.X*g.ScaleX))
	g.ActiveY = g.RendererY + int(math.Round(f.Y*g.ScaleY))
	g.ActiveW = int(math.Round(f.W * g.ScaleX))
	g.ActiveH = int(math.Round(f.H * g.ScaleY))
	if g.ActiveW < 0 {
		g.ActiveW = 0
	}
	if g.ActiveH < 0 {
		g.ActiveH = 0
	}
	g.Coverage = math.Min(1, float64(g.ActiveW*g.ActiveH)/float64(rw*rh))
	g.OffsetX = g.ActiveX - g.RendererX
	g.OffsetY = g.ActiveY - g.RendererY
	// The page frame normally starts below the native titlebar, so a vertical
	// offset is expected; what matters is that it spans the renderer width and
	// its bottom edge reaches the renderer bottom. A horizontal offset or a
	// short frame means a page transition or a split layout.
	bottomGap := g.RendererY + g.RendererH - (g.ActiveY + g.ActiveH)
	g.Stable = absInt(g.OffsetX) <= 2 && absInt(g.ActiveW-g.RendererW) <= 2 && absInt(bottomGap) <= 2
	if !g.Stable {
		g.Note = "active page-frame 未铺满渲染区（页面过渡中或分屏布局）；请使用 active_frame_rect 相对坐标，或等待过渡结束后重试"
	}
	return g, nil
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// windowGeometry evaluates the page layout and maps it into window physical
// pixels. Callers must hold a live CDP connection and a bound HWND.
func (s *Service) windowGeometry(ctx context.Context, conn *cdp.Session, sid string) (frameGeometry, error) {
	hwnd := s.sessionHWND(sid)
	if hwnd == 0 {
		return frameGeometry{}, errors.New("window_hwnd 尚未绑定")
	}
	if conn == nil {
		return frameGeometry{}, errors.New("CDP 未连接，无法读取页面布局")
	}
	var layout cssLayout
	if err := evalJSON(ctx, conn, 0, windowLayoutJS, false, &layout); err != nil {
		return frameGeometry{}, err
	}
	if !layout.OK {
		return frameGeometry{}, errors.New("页面布局不可用")
	}
	win, renderer, err := readWindowRects(hwnd)
	if err != nil {
		return frameGeometry{}, err
	}
	return computeFrameGeometry(win, renderer, layout)
}
