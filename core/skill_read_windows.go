//go:build windows

package core

import "os"

// readUnlinkedFile reads path. Windows has no run_as_user, so no read
// there needs the link and owner checks.
func readUnlinkedFile(path string, _ int) ([]byte, error) {
	return os.ReadFile(path)
}
