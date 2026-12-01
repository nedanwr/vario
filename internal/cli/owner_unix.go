//go:build !windows

package cli

import (
	"os"
	"syscall"
)

// ownedByCurrentUser reports whether fi belongs to the user running vario.
func ownedByCurrentUser(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
