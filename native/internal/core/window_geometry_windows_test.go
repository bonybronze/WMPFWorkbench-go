//go:build windows

package core

import "testing"

func TestComputeFrameGeometryNormal(t *testing.T) {
	win := winRect{Left: 100, Top: 50, Right: 638, Bottom: 1038}          // 538x988
	renderer := winRect{Left: 107, Top: 50, Right: 523, Bottom: 770}      // 416x720 at +7
	layout := cssLayout{OK: true, ViewportW: 416, ViewportH: 720,
		Frames: []cssFrame{{Name: "page-frame_100", W: 416, H: 720, Active: true}},
		Active: &cssFrame{Name: "page-frame_100", W: 416, H: 720, Active: true},
	}
	g, err := computeFrameGeometry(win, renderer, layout)
	if err != nil {
		t.Fatal(err)
	}
	if g.ActiveX != 7 || g.ActiveY != 0 || g.ActiveW != 416 || g.ActiveH != 720 {
		t.Fatalf("unexpected rect: %+v", g)
	}
	if !g.Stable || g.Coverage < 0.99 {
		t.Fatalf("expected stable full coverage, got %+v", g)
	}
}

func TestComputeFrameGeometryDPIScaling(t *testing.T) {
	// 125% DPI: the renderer child is 520x977 physical for a 416x782 CSS viewport.
	win := winRect{Left: 0, Top: 0, Right: 540, Bottom: 990}
	renderer := winRect{Left: 7, Top: 0, Right: 527, Bottom: 977}
	layout := cssLayout{OK: true, ViewportW: 416, ViewportH: 782,
		Frames: []cssFrame{{Name: "page-frame_100", X: 0, Y: 64, W: 416, H: 718, Active: true}},
		Active: &cssFrame{Name: "page-frame_100", X: 0, Y: 64, W: 416, H: 718, Active: true},
	}
	g, err := computeFrameGeometry(win, renderer, layout)
	if err != nil {
		t.Fatal(err)
	}
	if g.ScaleX < 1.24 || g.ScaleX > 1.26 {
		t.Fatalf("expected ~1.25 scale, got %v", g.ScaleX)
	}
	// CSS y=64 must become 80 physical, not 64.
	if g.ActiveY != 80 {
		t.Fatalf("CSS y must be scaled to physical, got %d", g.ActiveY)
	}
	if g.ActiveW != 520 || g.ActiveH != 897 {
		t.Fatalf("expected 520x897 physical frame, got %dx%d", g.ActiveW, g.ActiveH)
	}
	// The frame legitimately starts below the titlebar; it is still stable
	// because it spans the full width and reaches the renderer bottom.
	if !g.Stable {
		t.Fatalf("titlebar offset must not be treated as unstable: %+v", g)
	}
}

func TestComputeFrameGeometryDetectsSplitOrTransition(t *testing.T) {
	win := winRect{Left: 0, Top: 0, Right: 1057, Bottom: 989}
	renderer := winRect{Left: 7, Top: 0, Right: 1050, Bottom: 989}
	layout := cssLayout{OK: true, ViewportW: 846, ViewportH: 791,
		Frames: []cssFrame{
			{Name: "page-frame_100", X: 0, Y: 0, W: 416, H: 791},
			{Name: "page-frame_104", X: 424, Y: 0, W: 416, H: 791, Active: true},
		},
		Active: &cssFrame{Name: "page-frame_104", X: 424, Y: 0, W: 416, H: 791, Active: true},
	}
	g, err := computeFrameGeometry(win, renderer, layout)
	if err != nil {
		t.Fatal(err)
	}
	if g.Stable {
		t.Fatalf("expected unstable geometry for offset frame, got %+v", g)
	}
	if g.OffsetX < 400 {
		t.Fatalf("expected a large horizontal offset, got %d", g.OffsetX)
	}
	if g.Note == "" {
		t.Fatal("expected an explanatory note")
	}
}

func TestComputeFrameGeometryNoActiveFrame(t *testing.T) {
	win := winRect{Right: 400, Bottom: 700}
	renderer := winRect{Left: 7, Right: 393, Bottom: 700}
	g, err := computeFrameGeometry(win, renderer, cssLayout{OK: true, ViewportW: 386, ViewportH: 700})
	if err != nil {
		t.Fatal(err)
	}
	if !g.Available || g.Stable {
		t.Fatalf("minigame/no-frame geometry should be available but not stable: %+v", g)
	}
}

func TestComputeFrameGeometryRejectsBadViewport(t *testing.T) {
	if _, err := computeFrameGeometry(winRect{Right: 10, Bottom: 10}, winRect{Right: 10, Bottom: 10},
		cssLayout{OK: true}); err == nil {
		t.Fatal("zero viewport must be rejected")
	}
}
