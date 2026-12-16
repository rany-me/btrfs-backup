package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func RequireMount(path string) error {
	unmounted := fmt.Errorf("backup target is not mounted: %s", path)
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !current.IsDir() {
		return unmounted
	}

	parent, err := os.Stat(filepath.Join(path, ".."))
	if err != nil {
		return err
	}

	a, b := current.Sys().(*syscall.Stat_t), parent.Sys().(*syscall.Stat_t)
	if a.Dev == b.Dev && a.Ino != b.Ino {
		return unmounted
	}

	return nil
}

func Within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func CanonicalDirectory(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("directory must be an absolute canonical path: %s", path)
	}

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}

	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if resolved != path || !info.IsDir() {
		return fmt.Errorf("directory must exist without symlink components: %s", path)
	}

	return nil
}

// Lock takes a non-blocking flock on one of the receiver's lock files. The
// returned file holds the lock until it is closed.
func Lock(path string, exclusive bool) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}

	file := os.NewFile(uintptr(fd), path)
	var info unix.Stat_t
	if err = unix.Fstat(fd, &info); err == nil {
		if info.Mode&unix.S_IFMT != unix.S_IFREG || info.Uid != 0 || info.Mode&0022 != 0 {
			err = errors.New("receiver lock must be a protected, root-owned regular file")
		}
	}

	if err == nil {
		mode := unix.LOCK_SH
		if exclusive {
			mode = unix.LOCK_EX
		}

		err = unix.Flock(fd, mode|unix.LOCK_NB)
	}

	if err != nil {
		file.Close()
		return nil, err
	}

	return file, nil
}
