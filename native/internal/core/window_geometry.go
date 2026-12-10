package core

// frameGeometry describes how the active mini-program page frame maps onto the
// native window. It exists because three coordinate spaces meet here:
//
//   - CSS pixels returned by getBoundingClientRect() inside the renderer;
//   - physical pixels used by PrintWindow / PostMessage / tap_xy(window);
//   - DPI-scaled logical pixels reported by external Win32 tools.
//
// Everything exposed to MCP callers is in window physical pixels, matching
// tap_xy(coord_space="window") and the captured screenshot.
type frameGeometry struct {
	Available  bool    `json:"available"`
	FrameCount int     `json:"frame_count"`
	WindowW    int     `json:"window_width"`
	WindowH    int     `json:"window_height"`
	RendererX  int     `json:"renderer_x"`
	RendererY  int     `json:"renderer_y"`
	RendererW  int     `json:"renderer_width"`
	RendererH  int     `json:"renderer_height"`
	ViewportW  float64 `json:"viewport_css_width"`
	ViewportH  float64 `json:"viewport_css_height"`
	ScaleX     float64 `json:"scale_x"`
	ScaleY     float64 `json:"scale_y"`
	ActiveName string  `json:"active_frame,omitempty"`
	ActiveX    int     `json:"active_x"`
	ActiveY    int     `json:"active_y"`
	ActiveW    int     `json:"active_width"`
	ActiveH    int     `json:"active_height"`
	Coverage   float64 `json:"coverage"`
	OffsetX    int     `json:"offset_x"`
	OffsetY    int     `json:"offset_y"`
	Stable     bool    `json:"stable"`
	Note       string  `json:"note,omitempty"`
}

// geometryMap converts a geometry into the JSON shape returned by MCP tools.
func geometryMap(g frameGeometry) map[string]any {
	return map[string]any{
		"available":           g.Available,
		"frame_count":         g.FrameCount,
		"window_width":        g.WindowW,
		"window_height":       g.WindowH,
		"renderer_rect":       map[string]any{"x": g.RendererX, "y": g.RendererY, "w": g.RendererW, "h": g.RendererH},
		"viewport_css":        map[string]any{"w": g.ViewportW, "h": g.ViewportH},
		"dpi_scale":           map[string]any{"x": g.ScaleX, "y": g.ScaleY},
		"active_frame":        g.ActiveName,
		"active_frame_rect":   map[string]any{"x": g.ActiveX, "y": g.ActiveY, "w": g.ActiveW, "h": g.ActiveH},
		"coverage":            g.Coverage,
		"offset":              map[string]any{"x": g.OffsetX, "y": g.OffsetY},
		"stable":              g.Stable,
		"coordinate_space":    "window_physical",
		"note":                g.Note,
	}
}
