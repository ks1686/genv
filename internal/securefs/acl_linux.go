//go:build linux

package securefs

import "golang.org/x/sys/unix"

// hasACL reports whether fd has a POSIX access or default ACL.
// Filesystems without xattrs are treated as having no ACL.
func hasACL(fd int) (bool, error) {
	for _, attr := range []string{"system.posix_acl_access", "system.posix_acl_default"} {
		sz, err := unix.Fgetxattr(fd, attr, nil)
		if err != nil {
			if err == unix.ENODATA || err == unix.ENOTSUP || err == unix.EOPNOTSUPP {
				continue
			}
			return false, err
		}
		if sz > 0 {
			return true, nil
		}
	}
	return false, nil
}
