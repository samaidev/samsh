package samshcore

// shell_pick.go — [v0.3.12 wsl-guard] Never resolve `bash` to the WSL launcher.
//
// shellInvocation() used to end its Windows candidate list with the bare name
// "bash", which exec.LookPath resolves to C:\Windows\System32\bash.exe —
// Windows' WSL launcher, not a POSIX shell. On a host without Git for Windows
// but with a WSL distro installed, every line that reached the real-shell path
// silently ran inside a Linux VM: a different filesystem, a different PATH, its
// own /proc. That is a correctness hole, not a performance detail — `df -hT`
// reports the VM's disks, `cat /proc/meminfo` reports the VM's RAM, and the
// caller cannot tell.
//
// Field case 2026-12-15 (oneapi agent, i5-4258U host): asked for C: usage, the
// agent ran `df -hT` and got the WSL rootfs; it then scanned a 9p mount of C:
// from inside the VM, burned 120 s per round against the tool timeout, and the
// task died on an upstream channel error with nothing written back.
//
// Rule from here on: Git for Windows, or cmd.exe. The WSL launcher is never a
// shell.

import (
	"os/exec"
	"strings"
)

// wslLauncherStub reports whether p is Windows' bash.exe WSL launcher rather
// than a real POSIX shell. String matching only, so it stays testable on any
// GOOS (os.Stat semantics differ per platform).
func wslLauncherStub(p string) bool {
	s := strings.ToLower(strings.TrimSpace(p))
	if s == "" {
		return false
	}
	s = strings.ReplaceAll(s, "/", `\`)
	if s != "bash" && s != "bash.exe" &&
		!strings.HasSuffix(s, `\bash`) && !strings.HasSuffix(s, `\bash.exe`) {
		return false
	}
	// System32 holds the launcher; SysWOW64 and Sysnative are the same file
	// seen through the WOW64 redirection.
	for _, dir := range []string{`\system32\`, `\syswow64\`, `\sysnative\`} {
		if strings.Contains(s, dir) {
			return true
		}
	}
	return false
}

// posixBashWindows returns a real POSIX shell available on this host, or ""
// when there is none. Only Git for Windows counts on a Windows host.
func posixBashWindows() string {
	for _, cand := range []string{
		`C:\Program Files\Git\bin\bash.exe`,
		`C:\Program Files\Git\usr\bin\bash.exe`,
	} {
		if _, err := exec.LookPath(cand); err == nil {
			return cand
		}
	}
	if p, err := exec.LookPath("bash"); err == nil && !wslLauncherStub(p) {
		return p
	}
	return ""
}
