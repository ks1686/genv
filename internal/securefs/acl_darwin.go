//go:build darwin

package securefs

// hasACL is a no-op on macOS. The verifier does not read ACLs or file flags
// here: there is no cgo and no portable pure-Go ACL API. The Mac run checks
// every Layout path with ls -led.
func hasACL(fd int) (bool, error) {
	_ = fd
	return false, nil
}
