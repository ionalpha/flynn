//go:build !windows

package identity

import (
	"os"
	"syscall"
)

// modeEnforced is true where permission bits mean what they say.
const modeEnforced = true

// checkOwner requires the file to belong to the current user. Root-owned files are
// refused too, unless the process runs as root: a file another account controls is
// exactly the one that must not be believed.
func checkOwner(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errNotOwner
	}
	if int(st.Uid) != os.Geteuid() {
		return errNotOwner
	}
	return nil
}
