//go:build unix

package securefs

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// AcquireLock opens name in dir. A symlink, fifo, device or foreign-owned
// file is refused. The lock never waits.
func AcquireLock(dir Dir, name string, uid uint32) (*Lock, error) {
	var st unix.Stat_t
	err := unix.Fstatat(dir.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	created := false
	var fd int
	if err == unix.ENOENT {
		fd, err = unix.Openat(dir.fd, name, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_RDWR|unix.O_CLOEXEC, 0o600)
		if err != nil {
			return nil, err
		}
		created = true
		if err := fchownExact(fd, uid, dir.gid); err != nil {
			_ = unix.Close(fd)
			_ = unix.Unlinkat(dir.fd, name, 0)
			return nil, err
		}
		if err := unix.Fchmod(fd, 0o600); err != nil {
			_ = unix.Close(fd)
			_ = unix.Unlinkat(dir.fd, name, 0)
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else {
		typ := st.Mode & unix.S_IFMT
		if typ != unix.S_IFREG {
			return nil, fmt.Errorf("%w: lock %s", ErrNotRegular, name)
		}
		if st.Uid != uid || st.Mode&0o7777 != 0o600 {
			return nil, fmt.Errorf("%w: lock %s", ErrInsecure, name)
		}
		fd, err = unix.Openat(dir.fd, name, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		acl, aerr := hasACL(fd)
		if aerr != nil || acl {
			_ = unix.Close(fd)
			if aerr != nil {
				return nil, aerr
			}
			return nil, fmt.Errorf("%w: lock ACL", ErrInsecure)
		}
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(fd)
		if created {
			_ = unix.Unlinkat(dir.fd, name, 0)
		}
		if err == unix.EWOULDBLOCK || err == unix.EAGAIN {
			return nil, ErrLockHeld
		}
		return nil, err
	}
	var now unix.Stat_t
	if err := unix.Fstat(fd, &now); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	if now.Uid != uid || now.Mode&0o7777 != 0o600 || now.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("%w: lock changed", ErrInsecure)
	}
	dirfd, err := dupCloexec(dir.fd)
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return &Lock{fd: fd, dir: dirfd, name: name, dev: devOf(&now), ino: now.Ino}, nil
}

// Release unlocks. When remove is set, the name is unlinked only if it still
// refers to the locked inode.
func (k *Lock) Release(remove bool) error {
	if k == nil {
		return nil
	}
	defer func() {
		_ = unix.Close(k.fd)
		_ = unix.Close(k.dir)
		k.fd = -1
		k.dir = -1
	}()
	same := false
	if remove {
		var st unix.Stat_t
		if err := unix.Fstatat(k.dir, k.name, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			same = devOf(&st) == k.dev && st.Ino == k.ino
		}
	}
	if err := unix.Flock(k.fd, unix.LOCK_UN); err != nil {
		return err
	}
	if remove && same {
		return unix.Unlinkat(k.dir, k.name, 0)
	}
	return nil
}
