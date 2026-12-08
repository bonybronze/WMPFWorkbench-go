//go:build !windows

package core

import (
	"errors"
	"image"
	"image/color"
)

func captureWindowRGBA(uint64) (*image.RGBA, int, int, error) {
	return nil, 0, 0, errors.New("native window capture is only supported on Windows")
}

func clickWindowPoint(uint64, int, int, string) (map[string]any, error) {
	return nil, errors.New("native window click is only supported on Windows")
}

func swipeWindowPoints(uint64, int, int, int, int, int) (map[string]any, error) {
	return nil, errors.New("native window swipe is only supported on Windows")
}

func getWindowDimensions(uint64) (int, int, error) {
	return 0, 0, errors.New("native window dimensions are only supported on Windows")
}

func drawAnnotationBox(*image.RGBA, int, int, int, int, color.RGBA) {}
