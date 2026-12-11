//go:build !windows

package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// checkMountPathParents returns an error if any existing directory above the
// path is owned by the user containers run as, or is writable by its group or
// other users.
func checkMountPathParents(p string, containerUid int) error {
	for d := filepath.Dir(p); ; d = filepath.Dir(d) {
		st, err := os.Lstat(d)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		} else if st.IsDir() {
			sys, ok := st.Sys().(*syscall.Stat_t)
			if !ok {
				return fmt.Errorf("unable to determine owner of %s", d)
			}
			if containerUid != os.Geteuid() && int(sys.Uid) == containerUid {
				return fmt.Errorf("%s is owned by the user servers run as", d)
			}
			if st.Mode().Perm()&0o022 != 0 {
				return fmt.Errorf("%s is writable by users other than its owner", d)
			}
		}
		if d == mountPathCheckRoot || d == "/" {
			return nil
		}
	}
}
