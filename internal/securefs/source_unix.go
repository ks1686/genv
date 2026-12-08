//go:build unix

package securefs

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"golang.org/x/sys/unix"
)

// SourceTimeout bounds an untrusted policy read.
var SourceTimeout = 5 * time.Second

// sourceReadHook, when set, runs at the start of each read iteration.
// Tests use it to grow a file after the size check.
var sourceReadHook func()

// ReadSourceFile reads an untrusted policy source. The final component is
// opened with O_NOFOLLOW and must be a regular file. The cap counts bytes
// read, not the size reported by stat.
func ReadSourceFile(path string, max int64) ([]byte, error) {
	deadline := time.Now().Add(SourceTimeout)
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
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
