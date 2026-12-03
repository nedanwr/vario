//go:build !windows

package cli

import "os"

// enableVT reports whether f understands ANSI escape sequences; Unix
// terminals always do.
func enableVT(*os.File) bool { return true }
