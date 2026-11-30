//go:build android

package config

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// linkConfigFile publishes name at the destination without replacing an
// existing file. Android's shared storage lacks usable hard links, and a
// separate existence check would race with another writer, so publish with a
// single no-replace rename instead.
func linkConfigFile(l configFileLocation, name string) (err error) {
	if l.root == nil {
		return configLinkError(unix.Renameat2(unix.AT_FDCWD, name, unix.AT_FDCWD, l.path, unix.RENAME_NOREPLACE))
	}
	dir, err := l.root.OpenFile(".", os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer func() {
		if errClose := dir.Close(); errClose != nil {
			err = errors.Join(err, errClose)
		}
	}()
	return configLinkError(unix.Renameat2(int(dir.Fd()), name, int(dir.Fd()), l.path, unix.RENAME_NOREPLACE))
}

// configLinkError reports a no-replace collision as os.ErrExist so callers can
// distinguish it from other rename failures.
func configLinkError(err error) error {
	if errors.Is(err, unix.EEXIST) {
		return os.ErrExist
	}
	return err
}
