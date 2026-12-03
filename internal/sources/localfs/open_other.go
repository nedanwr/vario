//go:build !windows

package localfs

import "os"

// OpenShared opens a file for reading. On Unix, reading never blocks the
// writer, renames or deletion.
func OpenShared(path string) (*os.File, error) { return os.Open(path) }
