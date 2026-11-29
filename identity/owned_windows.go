//go:build windows

package identity

import "os"

// modeEnforced is false: Windows reports synthetic mode bits, so comparing them says
// nothing about who can open the file.
const modeEnforced = false

// checkOwner has nothing to compare on Windows; see [CheckOwnedFile].
func checkOwner(os.FileInfo) error { return nil }
