//go:build !windows

package core

import (
	"context"
	"errors"

	"wmpfworkbench/internal/cdp"
)

func (s *Service) windowGeometry(ctx context.Context, conn *cdp.Session, sid string) (frameGeometry, error) {
	return frameGeometry{}, errors.New("窗口几何仅在 Windows 上可用")
}
