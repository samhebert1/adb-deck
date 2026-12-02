//go:build windows

package core

import (
	"os/exec"
	"syscall"
)

// hideConsoleWindow prevents console-subsystem child tools (adb.exe, scrcpy.exe)
// from flashing a black terminal window when adb-deck is built as a Windows GUI app.
// SDL2 GUI windows created by scrcpy.exe still appear normally.
func hideConsoleWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow: true,
	}
}
