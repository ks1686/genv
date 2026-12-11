package securefs

import "errors"

// ErrUnsupported is returned on platforms that cannot host the helper.
var ErrUnsupported = errors.New("securefs: unsupported platform")

// ErrInsecure means a path component is not owned by the trusted uid, is
// group or world writable, carries a special mode bit, has an ACL, or fails
// the symlink rules.
var ErrInsecure = errors.New("securefs: insecure path")

// ErrNotRegular means the file is not a regular file.
var ErrNotRegular = errors.New("securefs: not a regular file")

// ErrHashMismatch means the bytes written did not match the pinned hash.
// The destination is left untouched.
var ErrHashMismatch = errors.New("securefs: hash mismatch")

// ErrLockHeld means another install or uninstall holds the lock.
var ErrLockHeld = errors.New("another install is running")
