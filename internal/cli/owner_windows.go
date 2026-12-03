package cli

import "os"

// ownedByCurrentUser reports whether fi belongs to the user running vario.
// Windows has no owner in os.FileInfo; the sandbox is in the user's own
// local application data directory.
func ownedByCurrentUser(os.FileInfo) bool { return true }
