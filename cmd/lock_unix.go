//go:build unix

package cmd

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

var errLocked = errors.New("file is locked")

// openLocked opens or creates a file that one process can hold at a time. The
// lock ends with the process. Some network file systems have no locks; there
// the file is opened without one.
func openLocked(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err != syscall.EINTR {
			break
		}
	}
	if err == nil || errors.Is(err, errors.ErrUnsupported) {
		return file, nil
	}
	file.Close()
	if err == syscall.EWOULDBLOCK {
		return nil, errLocked
	}
	return nil, fmt.Errorf("locking %s failed: %w", path, err)
}
