//go:build !windows

package samshcore

import "os/exec"

// hideConsole is a no-op off Windows: POSIX has no console window to flash,
// and the child inherits the pipes we set on the command.
func hideConsole(cmd *exec.Cmd) {}
