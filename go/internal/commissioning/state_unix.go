//go:build unix

package commissioning

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// stateOwnershipError refuses a registry state file another account owns. A
// file the caller cannot be sure it wrote itself is not a floor it can trust,
// however its mode bits read.
func stateOwnershipError(path string, info fs.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("registry state %s: owner cannot be determined", path)
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("registry state %s is owned by uid %d, not this process's uid %d", path, st.Uid, os.Geteuid())
	}
	return nil
}

// stateDirectoryError refuses a state directory in which another account could
// rename its own file into place: group- or world-writable without the sticky
// bit, which is what lets a shared directory restrict renames to the owner.
func stateDirectoryError(dir string, info fs.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (st.Uid != 0 && int(st.Uid) != os.Geteuid()) {
		return fmt.Errorf("registry state directory %s must be owned by this service or root", dir)
	}
	if info.Mode().Perm()&0o022 != 0 && info.Mode()&fs.ModeSticky == 0 {
		return fmt.Errorf("registry state directory %s is group- or world-writable without the sticky bit (mode %04o); another account could replace the state file", dir, info.Mode().Perm())
	}
	return nil
}

func lockStateDirectory(dir *os.File) error {
	return syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
func unlockStateDirectory(dir *os.File) { _ = syscall.Flock(int(dir.Fd()), syscall.LOCK_UN) }

func syncStateDirectory(dir *os.File) error {
	err := dir.Sync()
	// Some filesystems explicitly do not implement fsync on directories.
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		return nil
	}
	return err
}
