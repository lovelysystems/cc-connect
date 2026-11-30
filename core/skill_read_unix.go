//go:build !windows

package core

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// readUnlinkedFile reads path only when it is a regular file with a single
// hard link, owned by the owner of the folder holding it. A hard link keeps
// the owner of the file it points at, so a link the agent made to a
// cc-connect file is refused even after the file's other names are gone. A
// symlink at path is not followed, and the checks and the read use the same
// open file, opened relative to the same open folder.
func readUnlinkedFile(path string) ([]byte, error) {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	dirInfo, err := dir.Stat()
	if err != nil {
		return nil, err
	}
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(path), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	dirSt, dirOK := dirInfo.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || !dirOK || st.Nlink != 1 || st.Uid != dirSt.Uid {
		return nil, errors.New("not a regular file with a single link, owned by its folder's owner")
	}
	return io.ReadAll(f)
}
