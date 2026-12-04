//go:build windows

package selfupdate

import (
	"fmt"
	"os"
)

// Replace moves staged over target. Windows cannot overwrite a running
// executable, but can rename it: target is moved to OldPath first (deleted by
// a later RemoveOld) and moved back if staged cannot take its place.
func Replace(staged, target string) error {
	old := OldPath(target)
	RemoveOld(target)
	if err := os.Rename(target, old); err != nil {
		return fmt.Errorf("move the current executable aside: %w", err)
	}
	if err := os.Rename(staged, target); err != nil {
		if rerr := os.Rename(old, target); rerr != nil {
			return fmt.Errorf("install the new executable: %w; restoring the previous one also failed: %v (it is at %s)", err, rerr, old)
		}
		return fmt.Errorf("install the new executable: %w", err)
	}
	return nil
}
