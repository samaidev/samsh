//go:build windows

package samshcore

import "os"

// fileOwnerGroup on Windows reports the running account: the ACL owner is not
// available without extra syscalls, and a real `ls -l` there prints no owner.
func fileOwnerGroup(os.FileInfo) (string, string) { return "-", "-" }
