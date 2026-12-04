//go:build !windows

package selfupdate

import "os"

// Replace moves staged over target in one atomic rename. A running process
// keeps executing the file it started from.
func Replace(staged, target string) error {
	return os.Rename(staged, target)
}
