//go:build windows

package qoder

import (
	"os/exec"
	"syscall"
)

// createNoWindow CREATE_NO_WINDOW（winbase.h）：不为子进程创建控制台窗口。
const createNoWindow = 0x08000000

// hideConsoleWindow 让 cmd 启动的子进程不弹出控制台窗口。
// runtime-info.exe 是控制台子系统程序，默认 exec 会为它新建一个可见的 cmd 窗口，
// 表现为 umidagent 每次刷新都在桌面上闪出黑框。CREATE_NO_WINDOW 在创建进程时
// 就抑制控制台分配，子进程的标准输入输出仍走管道，功能不受影响。
func hideConsoleWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNoWindow
}
