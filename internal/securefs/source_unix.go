//go:build unix

package securefs

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// sourceTimeout bounds an untrusted policy read.
var sourceTimeout = 5 * time.Second

// sourceReadHook, when set, runs at the start of each read iteration.
// Tests use it to grow a file after the size check.
var sourceReadHook func()

// ReadSourceFile reads an untrusted policy source. Every component is opened
// with O_NOFOLLOW. A symlink owned by a non-root user is refused, so a
// directory symlink cannot point root at a different file. A root-owned
// symlink (macOS /tmp and /etc) may be followed, with the same hop limit as
// the install verifier. The final component must be a regular file. The cap
// counts bytes read, not the size reported by stat.
func ReadSourceFile(path string, max int64) ([]byte, error) {
	deadline := time.Now().Add(sourceTimeout)
	fd, err := openUntrusted(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, fmt.Errorf("%w", ErrNotRegular)
	}
	// A file that is already over the cap is refused without reading it.
	// A file that grows past the cap is refused by the byte counter below.
	if st.Size > max && max >= 0 {
		return nil, fmt.Errorf("%w: source exceeds %d bytes", ErrNotRegular, max)
	}
	var buf bytes.Buffer
	tmp := make([]byte, 32*1024)
	for {
		if sourceReadHook != nil {
			sourceReadHook()
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("source read timed out")
		}
		n, err := unix.Read(fd, tmp)
		if n > 0 {
			if int64(buf.Len())+int64(n) > max {
				return nil, fmt.Errorf("%w: source exceeds %d bytes", ErrNotRegular, max)
			}
			buf.Write(tmp[:n])
		}
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return buf.Bytes(), nil
		}
	}
}

// openUntrusted walks path from "/" without following a symlink a non-root
// user owns. The returned fd is the final component.
func openUntrusted(path string) (int, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return -1, err
	}
	parts := strings.Split(strings.TrimPrefix(abs, "/"), "/")
	dirfd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	hops := 0
	seen := map[[2]uint64]struct{}{}
	for i := 0; i < len(parts); i++ {
		name := parts[i]
		if name == "" || name == "." {
			continue
		}
		if name == ".." {
			next, err := unix.Openat(dirfd, "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				_ = unix.Close(dirfd)
				return -1, err
			}
			_ = unix.Close(dirfd)
			dirfd = next
			continue
		}
		var st unix.Stat_t
		if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			_ = unix.Close(dirfd)
			return -1, err
		}
		last := i == len(parts)-1
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			if last || st.Uid != 0 || symlinkRejected(runtime.GOOS, modeOf(&st)&0o7777) {
				_ = unix.Close(dirfd)
				return -1, fmt.Errorf("%w: symlink in policy path", ErrInsecure)
			}
			dev, ino := devIno(&st)
			key := [2]uint64{dev, ino}
			if _, ok := seen[key]; ok {
				_ = unix.Close(dirfd)
				return -1, fmt.Errorf("%w: symlink loop", ErrInsecure)
			}
			seen[key] = struct{}{}
			hops++
			if hops > maxSymlinkHops {
				_ = unix.Close(dirfd)
				return -1, fmt.Errorf("%w: too many symlink hops", ErrInsecure)
			}
			target, err := readlinkat(dirfd, name)
			if err != nil {
				_ = unix.Close(dirfd)
				return -1, err
			}
			reset, tparts, err := relativize("/", target)
			if err != nil {
				_ = unix.Close(dirfd)
				return -1, err
			}
			rest := append([]string{}, parts[i+1:]...)
			parts = append(tparts, rest...)
			i = -1
			if reset {
				_ = unix.Close(dirfd)
				dirfd, err = unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
				if err != nil {
					return -1, err
				}
			}
			continue
		}
		if last {
			fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			_ = unix.Close(dirfd)
			return fd, err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			_ = unix.Close(dirfd)
			return -1, fmt.Errorf("%w: %s is not a directory", ErrNotRegular, name)
		}
		next, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			_ = unix.Close(dirfd)
			return -1, err
		}
		_ = unix.Close(dirfd)
		dirfd = next
	}
	_ = unix.Close(dirfd)
	return -1, fmt.Errorf("%w", ErrNotRegular)
}

// OpenRunningExecutable opens the running binary once. On Linux this is
// /proc/self/exe. On macOS the path from os.Executable is resolved once and
// the final component is opened with O_NOFOLLOW. A symlink on the install
// path is not refused: the returned fd is the executable itself.
func OpenRunningExecutable() (*os.File, error) {
	if runtimeGOOS() == "linux" {
		f, err := os.Open("/proc/self/exe")
		if err != nil {
			return nil, err
		}
		if err := RequireRegular(f); err != nil {
			_ = f.Close()
			return nil, err
		}
		return f, nil
	}
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	return OpenNoFollow(resolved)
}

// OpenNoFollow opens path without following a final symlink and requires a
// regular file. Callers that already hold a resolved path use this.
func OpenNoFollow(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if err := RequireRegular(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// RequireRegular rejects fifos, devices, directories and sockets.
func RequireRegular(f *os.File) error {
	if f == nil {
		return fmt.Errorf("%w", ErrNotRegular)
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%w", ErrNotRegular)
	}
	return nil
}

func runtimeGOOS() string { return runtime.GOOS }
