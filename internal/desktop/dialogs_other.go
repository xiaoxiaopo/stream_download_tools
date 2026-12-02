//go:build !windows

package desktop

import (
	"errors"
)

// 下面是非 Windows 平台的占位实现：项目只针对 Windows 发布，
// 保留它们只是为了让 go build / go vet 在其它平台也能通过。

var errWindowsOnly = errors.New("这个功能目前仅支持 Windows")

func pickNativeFolder(string) (string, error)       { return "", errWindowsOnly }
func pickNativeFile(string, string) (string, error) { return "", errWindowsOnly }
func openInExplorer(string) error                   { return errWindowsOnly }
func openURL(string) error                          { return errWindowsOnly }
