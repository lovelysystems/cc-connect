//go:build windows

package core

import "os"

// readUnlinkedFile reads path. Windows has no run_as_user, so no read
// there needs the link checks.
func readUnlinkedFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}
