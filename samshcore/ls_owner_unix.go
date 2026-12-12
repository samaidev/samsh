//go:build !windows

package samshcore

import (
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// fileOwnerGroup resolves the owner/group names a `ls -l` line shows. Falls
// back to numeric ids when the lookup fails (containers, proot).
func fileOwnerGroup(fi os.FileInfo) (string, string) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "-", "-"
	}
	uid, gid := strconv.FormatUint(uint64(st.Uid), 10), strconv.FormatUint(uint64(st.Gid), 10)
	name, gname := uid, gid
	if u, err := user.LookupId(uid); err == nil && u.Username != "" {
		name = u.Username
	}
	if g, err := user.LookupGroupId(gid); err == nil && g.Name != "" {
		gname = g.Name
	}
	return name, gname
}
