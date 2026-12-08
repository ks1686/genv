//go:build unix

package securefs

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// beforeLockOpen, when set, runs after the name is seen and before it is
// opened. Tests use it to swap in a FIFO or a symlink.
var beforeLockOpen func()

// beforeFlock, when set, runs after the fd is open and before the lock is taken.
// Tests use it to unlink the name.
var beforeFlock func()

// AcquireLock opens name in dir. A symlink, fifo, device or foreign-owned
// file is refused. The lock never waits.
func AcquireLock(dir Dir, name string, uid uint32) (*Lock, error) {
	var st unix.Stat_t
	err := lstatAt(dir.fd, name, &st)
	var fd int
	if err == unix.ENOENT {
		fd, err = unix.Openat(dir.fd, name, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_RDWR|unix.O_CLOEXEC, 0o600)
		if err != nil {
			return nil, err
		}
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
		if beforeLockOpen != nil {
			beforeLockOpen()
		}
		// O_NONBLOCK so a FIFO swapped in after the check cannot block.
		// O_RDONLY blocks on a FIFO unless O_NONBLOCK is set. O_RDWR does not
		// block on Linux, which would hide a missing O_NONBLOCK.
		fd, err = unix.Openat(dir.fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		if err := fstatFD(fd, &st); err != nil {
			_ = unix.Close(fd)
			return nil, err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			_ = unix.Close(fd)
			return nil, fmt.Errorf("%w: lock %s", ErrNotRegular, name)
		}
		if st.Uid != uid || st.Mode&0o7777 != 0o600 {
			_ = unix.Close(fd)
			return nil, fmt.Errorf("%w: lock %s", ErrInsecure, name)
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
	if beforeFlock != nil {
		beforeFlock()
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(fd)
		// Leave the name in place. Unlinking here can remove a lock another
		// caller already holds if the directory entry was replaced.
		if err == unix.EWOULDBLOCK || err == unix.EAGAIN {
			return nil, ErrLockHeld
		}
		return nil, err
	}
	var now unix.Stat_t
	if err := unix.Fstat(fd, &now); err != nil {
		_ = unix.Flock(fd, unix.LOCK_UN)
		_ = unix.Close(fd)
		return nil, err
	}
	var named unix.Stat_t
	if err := unix.Fstatat(dir.fd, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil || named.Nlink == 0 || devOf(&named) != devOf(&now) || named.Ino != now.Ino {
		_ = unix.Flock(fd, unix.LOCK_UN)
		_ = unix.Close(fd)
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: lock name changed", ErrInsecure)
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
	if remove {
		var st unix.Stat_t
		if err := unix.Fstatat(k.dir, k.name, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			if devOf(&st) == k.dev && st.Ino == k.ino {
				// Unlink while the flock is still held so the name cannot be
				// reopened as this inode before the lock is dropped.
				if err := unix.Unlinkat(k.dir, k.name, 0); err != nil && err != unix.ENOENT {
					_ = unix.Flock(k.fd, unix.LOCK_UN)
					return err
				}
			}
		}
	}
	return unix.Flock(k.fd, unix.LOCK_UN)
}
