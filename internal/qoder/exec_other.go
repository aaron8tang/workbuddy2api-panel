//go:build !windows

package qoder

import "os/exec"

// hideConsoleWindow 非 Windows 平台无需抑制控制台窗口（空实现）。
func hideConsoleWindow(cmd *exec.Cmd) {}
