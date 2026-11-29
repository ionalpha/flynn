package identity

import (
	"errors"
	"fmt"
	"os"
)

// CheckOwnedFile reports whether the file described by info (from [os.Lstat], so a
// symlink is seen as a symlink) is one the host can trust to have been written by
// itself: a regular file, owned by the current user, with none of the permission bits
// in forbidden set. A key file passes 0o077 (no group or world access of any kind); a
// host-owned membership file passes 0o022 (readable by others, writable by no one but
// its owner).
//
// Ownership is checked on Unix. Windows has no Unix mode bits to compare, so there
// only the regular-file check applies and the directory's access control list is the
// protection; deployments that need more place the file in a directory only the
// service account can open.
func CheckOwnedFile(path string, info os.FileInfo, forbidden os.FileMode) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if err := checkOwner(info); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if perm := info.Mode().Perm(); modeEnforced && perm&forbidden != 0 {
		return fmt.Errorf("%s has mode %04o, which grants more than %04o allows", path, perm, 0o777&^forbidden)
	}
	return nil
}

// errNotOwner is returned when the file belongs to another user.
var errNotOwner = errors.New("owned by another user")
