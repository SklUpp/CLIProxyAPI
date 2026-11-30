//go:build android

package store

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// publishGitCheckout publishes temp at name without replacing an existing file.
// Android's shared storage lacks usable hard links, so publish with a single
// no-replace rename and report that the temp name no longer exists.
func publishGitCheckout(root *os.Root, temp, name string) (consumed bool, err error) {
	dir, err := root.OpenFile(".", os.O_RDONLY, 0)
	if err != nil {
		return false, err
	}
	defer func() {
		if errClose := dir.Close(); errClose != nil {
			err = errors.Join(err, errClose)
		}
	}()
	if errRename := unix.Renameat2(int(dir.Fd()), temp, int(dir.Fd()), name, unix.RENAME_NOREPLACE); errRename != nil {
		if errors.Is(errRename, unix.EEXIST) {
			return false, os.ErrExist
		}
		return false, errRename
	}
	return true, nil
}
