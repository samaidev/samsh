//go:build windows

// procattr_windows.go — 子进程控制台窗口抑制（CREATE_NO_WINDOW）。
//
// Why: samsh 的宿主经常是 GUI 程序（PC Guy 桌面端、ZAgent 面板、任何
// Wails/WebView 壳）。Windows 上这类进程本身没有控制台，一旦它 spawn 一个
// 控制台程序（cmd.exe / powershell / git / 任意 CLI），系统就会新建一个
// 控制台窗口——用户看到的就是"每执行一条命令闪一个黑框"。
//
// HideWindow + CREATE_NO_WINDOW(0x08000000) 让子进程不带控制台创建，
// stdout/stderr 仍走我们显式设置的匿名管道，所以输出捕获不受影响。
package samshcore

import (
	"os/exec"
	"syscall"
)

// hideConsole makes a console child invisible to the desktop. It is a no-op
// on non-Windows platforms (see procattr_other.go).
func hideConsole(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= 0x08000000 // CREATE_NO_WINDOW
}
