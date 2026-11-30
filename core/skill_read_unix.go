//go:build !windows

package core

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// readUnlinkedFile reads path only when it is a regular file with a single
// hard link, owned by uid. A hard link keeps the owner of the file it points
// at, so a link the agent made to a cc-connect file is refused even after the
// file's other names are gone. A symlink at path is not followed, and the
// checks and the read use the same open file.
func readUnlinkedFile(path string, uid int) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("read agent file %s: %w", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || st.Nlink != 1 || int64(st.Uid) != int64(uid) {
		return nil, fmt.Errorf("read agent file %s: not a regular file with a single link, owned by the project's run_as_user", path)
	}
	return io.ReadAll(f)
}
