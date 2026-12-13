//go:build windows

package securefs

import (
	"io"
	"os"
	"time"
)

// sourceTimeout is unused on Windows. The helper is not supported here.
var sourceTimeout = 5 * time.Second

// betweenWalks is unused on Windows.
var betweenWalks func()

func StatNoFollow(root, rel string, uid uint32) (uint32, os.FileMode, error) {
	return 0, 0, ErrUnsupported
}

func VerifyChain(path string, want Want) (Handle, error) {
	return Handle{}, ErrUnsupported
}

func VerifyChainFrom(root, path string, want Want) (Handle, error) {
	return Handle{}, ErrUnsupported
}

func ReadFileVerified(path string, want Want, max int64) ([]byte, error) {
	return nil, ErrUnsupported
}

func ReadFileVerifiedFrom(root, path string, want Want, max int64) ([]byte, error) {
	return nil, ErrUnsupported
}

func (h Handle) ReadAll(max int64) ([]byte, error) { return nil, ErrUnsupported }

func (h *Handle) Close() error { return nil }

func OpenDir(root, path string, want Want) (Dir, error) { return Dir{}, ErrUnsupported }

func (d *Dir) Close() error { return nil }

func (d Dir) AppendFile(name string, data []byte, uid, gid uint32) error {
	return ErrUnsupported
}

func EnsureDir(root, path string, want Want) (Dir, bool, error) {
	return Dir{}, false, ErrUnsupported
}

func (d Dir) WriteFileAtomic(name string, data []byte, want Want) (Result, error) {
	return Result{}, ErrUnsupported
}

func (d Dir) WriteStreamAtomic(name string, r io.Reader, want Want, expectSHA256 string) (Result, error) {
	return Result{}, ErrUnsupported
}

func (d Dir) Remove(name string) error { return ErrUnsupported }

func (d Dir) RemoveEmptyChild(name string) error { return ErrUnsupported }

func (d Dir) RemoveIfEmpty() error { return ErrUnsupported }

func (d Dir) Names() ([]string, error) { return nil, ErrUnsupported }

func (d Dir) SweepTemps(base string) (int, error) { return 0, ErrUnsupported }

func setFault(f *Fault) func() { return func() {} }

func AcquireLock(dir Dir, name string, uid uint32) (*Lock, error) {
	return nil, ErrUnsupported
}

func (k *Lock) Release(remove bool) error { return ErrUnsupported }

func ReadSourceFile(path string, max int64) ([]byte, error) { return nil, ErrUnsupported }

func OpenRunningExecutable() (*os.File, error) { return nil, ErrUnsupported }

func OpenNoFollow(path string) (*os.File, error) { return nil, ErrUnsupported }

func RequireRegular(f *os.File) error { return ErrUnsupported }
