//go:build unix

package securefs

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

var (
	faultPtr   atomic.Pointer[Fault]
	faultCalls atomic.Int32
)

// setFault installs f for the next atomic writes. The returned function clears it.
func setFault(f *Fault) func() {
	faultCalls.Store(0)
	faultPtr.Store(f)
	return func() { faultPtr.Store(nil) }
}

// OpenDir verifies path and returns an open directory handle.
func OpenDir(root, path string, want Want) (Dir, error) {
	if want.Kind == 0 {
		want.Kind = KindDir
	}
	h, err := VerifyChainFrom(root, path, want)
	if err != nil {
		return Dir{}, err
	}
	return Dir{fd: h.fd, parent: -1, name: path, uid: want.UID, gid: want.GID}, nil
}

// Close releases the directory and, when held, its parent descriptor.
func (d *Dir) Close() error {
	if d == nil {
		return nil
	}
	var err error
	if d.fd >= 0 {
		err = unix.Close(d.fd)
		d.fd = -1
	}
	if d.parent >= 0 {
		if cerr := unix.Close(d.parent); err == nil {
			err = cerr
		}
		d.parent = -1
	}
	return err
}

// EnsureDir verifies parent and creates the last component when it is absent.
// The new directory is fchowned and fchmod'd so the umask cannot change it.
func EnsureDir(root, path string, want Want) (Dir, bool, error) {
	parentPath, name := splitParent(path)
	pw := want
	pw.Kind = KindDir
	pw.ExactMode = false
	pw.ExactGID = false
	parent, err := OpenDir(root, parentPath, pw)
	if err != nil {
		return Dir{}, false, err
	}
	var st unix.Stat_t
	err = lstatAt(parent.fd, name, &st)
	if err == nil {
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			_ = parent.Close()
			return Dir{}, false, fmt.Errorf("%w: %s exists and is not a directory", ErrInsecure, name)
		}
		relax, rerr := stockDirRelax(verifyGOOS, name, pathComponents(parentPath), &st)
		if rerr != nil {
			_ = parent.Close()
			return Dir{}, false, rerr
		}
		if err := checkFinalStat(&st, want, relax); err != nil {
			_ = parent.Close()
			return Dir{}, false, err
		}
		fd, err := unix.Openat(parent.fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			_ = parent.Close()
			return Dir{}, false, err
		}
		if err := checkFinalFD(fd, nil, want, relax); err != nil {
			_ = unix.Close(fd)
			_ = parent.Close()
			return Dir{}, false, err
		}
		return Dir{fd: fd, parent: parent.fd, name: name, uid: want.UID, gid: want.GID}, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) && err != unix.ENOENT {
		_ = parent.Close()
		return Dir{}, false, err
	}
	mode := uint32(want.Mode.Perm())
	if mode == 0 {
		mode = 0o755
	}
	if err := unix.Mkdirat(parent.fd, name, mode); err != nil {
		_ = parent.Close()
		return Dir{}, false, err
	}
	fd, err := unix.Openat(parent.fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = parent.Close()
		return Dir{}, false, err
	}
	if err := fchownExact(fd, want.UID, want.GID); err != nil {
		_ = unix.Close(fd)
		_ = unix.Unlinkat(parent.fd, name, unix.AT_REMOVEDIR)
		_ = parent.Close()
		return Dir{}, false, err
	}
	if err := unix.Fchmod(fd, mode); err != nil {
		_ = unix.Close(fd)
		_ = unix.Unlinkat(parent.fd, name, unix.AT_REMOVEDIR)
		_ = parent.Close()
		return Dir{}, false, err
	}
	if err := checkFinalFD(fd, nil, want, dirRelax{}); err != nil {
		_ = unix.Close(fd)
		_ = unix.Unlinkat(parent.fd, name, unix.AT_REMOVEDIR)
		_ = parent.Close()
		return Dir{}, false, err
	}
	_ = unix.Fsync(fd)
	_ = unix.Fsync(parent.fd)
	parentFD := parent.fd
	parent.fd = -1
	return Dir{fd: fd, parent: parentFD, name: name, uid: want.UID, gid: want.GID}, true, nil
}

func splitParent(path string) (string, string) {
	path = strings.TrimSuffix(path, "/")
	if path == "" || path == "." {
		return ".", path
	}
	dir, name := filepath.Split(path)
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		dir = "."
	}
	return dir, name
}

// WriteFileAtomic writes data via a temp file in this directory and renames it
// over name. A non-regular name is refused.
// AppendFile appends data to name inside d. The file is created 0600 when
// absent. Symlinks and foreign-owned files are refused.
func (d Dir) AppendFile(name string, data []byte, uid, gid uint32) error {
	if name == "" || strings.Contains(name, "/") || name == "." || name == ".." {
		return fmt.Errorf("%w: append name", ErrInsecure)
	}
	fd, err := unix.Openat(d.fd, name, unix.O_CREAT|unix.O_APPEND|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("%w: %s", ErrNotRegular, name)
	}
	if st.Uid != uid {
		return fmt.Errorf("%w: %s owner", ErrInsecure, name)
	}
	if st.Mode&0o7777 != 0o600 {
		if err := unix.Fchmod(fd, 0o600); err != nil {
			return err
		}
	}
	if st.Gid != gid {
		if err := fchownExact(fd, uid, gid); err != nil {
			return err
		}
	}
	acl, aerr := hasACL(fd)
	if aerr != nil {
		return aerr
	}
	if acl {
		return fmt.Errorf("%w: ACL", ErrInsecure)
	}
	n, err := unix.Write(fd, data)
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return unix.Fsync(fd)
}

func (d Dir) WriteFileAtomic(name string, data []byte, want Want) (Result, error) {
	return d.WriteStreamAtomic(name, bytes.NewReader(data), want, "")
}

// WriteStreamAtomic copies r to name. When expectSHA256 is set, the hash of
// the bytes copied is compared to it before rename. A mismatch leaves name
// untouched.
func (d Dir) WriteStreamAtomic(name string, r io.Reader, want Want, expectSHA256 string) (Result, error) {
	ncall := int(faultCalls.Add(1))
	f := faultPtr.Load()
	fail := func(step string) error {
		if f == nil || f.FailAt != step {
			return nil
		}
		if f.OnCall != 0 && f.OnCall != ncall {
			return nil
		}
		return fmt.Errorf("fault at %s", step)
	}

	var st unix.Stat_t
	err := unix.Fstatat(d.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	exists := err == nil
	if err != nil && err != unix.ENOENT {
		return Result{}, err
	}
	if exists && st.Mode&unix.S_IFMT != unix.S_IFREG {
		return Result{}, fmt.Errorf("%w: %s", ErrNotRegular, name)
	}

	if err := fail("open"); err != nil {
		return Result{}, err
	}
	tmp, err := tempName(name)
	if err != nil {
		return Result{}, err
	}
	fd, err := unix.Openat(d.fd, tmp, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_WRONLY|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return Result{}, err
	}
	cleanup := true
	defer func() {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		if cleanup {
			_ = unix.Unlinkat(d.fd, tmp, 0)
		}
	}()
	if err := fail("chown"); err != nil {
		return Result{}, err
	}
	if err := fchownExact(fd, want.UID, want.GID); err != nil {
		return Result{}, err
	}
	if err := fail("chmod"); err != nil {
		return Result{}, err
	}
	mode := uint32(want.Mode.Perm())
	if mode == 0 {
		mode = 0o644
	}
	if err := unix.Fchmod(fd, mode); err != nil {
		return Result{}, err
	}
	if err := fail("write"); err != nil {
		return Result{}, err
	}
	sum := sha256.New()
	if _, err := io.Copy(io.MultiWriter(sumWriter{fd}, sum), r); err != nil {
		return Result{}, err
	}
	if err := fail("fsync"); err != nil {
		return Result{}, err
	}
	if err := unix.Fsync(fd); err != nil {
		return Result{}, err
	}
	got := hex.EncodeToString(sum.Sum(nil))
	if expectSHA256 != "" && got != expectSHA256 {
		return Result{}, ErrHashMismatch
	}
	var written unix.Stat_t
	if err := unix.Fstat(fd, &written); err != nil {
		return Result{}, err
	}
	dev, ino := devIno(&written)
	if err := unix.Close(fd); err != nil {
		return Result{}, err
	}
	fd = -1

	if exists {
		same, err := sameFile(d.fd, name, got, want)
		if err != nil {
			return Result{}, err
		}
		if same {
			cleanup = true
			_ = unix.Unlinkat(d.fd, tmp, 0)
			cleanup = false
			return Result{Unchanged: true, SHA256: got, Dev: dev, Ino: ino}, nil
		}
	}
	if err := fail("rename"); err != nil {
		return Result{}, err
	}
	if err := unix.Renameat(d.fd, tmp, d.fd, name); err != nil {
		return Result{}, err
	}
	cleanup = false
	if f != nil && f.AfterRename != nil && (f.OnCall == 0 || f.OnCall == ncall) {
		f.AfterRename(d.fd, name)
	}
	if err := fail("dirsync"); err != nil {
		return Result{}, err
	}
	if err := unix.Fsync(d.fd); err != nil {
		return Result{}, err
	}
	if err := recheck(d.fd, name, want, got, dev, ino, f, ncall); err != nil {
		// A create that fails recheck must not stay on disk. A replace already
		// consumed the previous inode; leave that case for the caller, which
		// only rolls back files this run created.
		if !exists {
			_ = unix.Unlinkat(d.fd, name, 0)
		}
		return Result{}, err
	}
	res := Result{SHA256: got, Dev: dev, Ino: ino}
	if exists {
		res.Replaced = true
	} else {
		res.Created = true
	}
	return res, nil
}

func recheck(dirfd int, name string, want Want, sum string, dev, ino uint64, f *Fault, ncall int) error {
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := fstatFD(fd, &st); err != nil {
		return err
	}
	gotSum, err := hashFD(fd)
	if err != nil {
		return err
	}
	acl, err := hasACL(fd)
	if err != nil {
		return err
	}
	c := Check{
		UID:  st.Uid,
		GID:  st.Gid,
		Mode: os.FileMode(st.Mode & 0o7777),
		Dev:  devInoDev(&st),
		Ino:  devInoIno(&st),
		Sum:  gotSum,
		ACL:  acl,
	}
	if f != nil && f.AlterCheck != nil && (f.OnCall == 0 || f.OnCall == ncall) {
		c = f.AlterCheck(c)
	}
	if c.UID != want.UID || (want.ExactGID && c.GID != want.GID) {
		return fmt.Errorf("%w: re-verify owner of %s", ErrInsecure, name)
	}
	if c.Mode&0o7000 != 0 || c.Mode&0o022 != 0 || (want.ExactMode && c.Mode.Perm() != want.Mode.Perm()) {
		return fmt.Errorf("%w: re-verify mode of %s", ErrInsecure, name)
	}
	if c.ACL {
		return fmt.Errorf("%w: re-verify ACL of %s", ErrInsecure, name)
	}
	if c.Sum != sum || c.Dev != dev || c.Ino != ino {
		return fmt.Errorf("%w: re-verify content of %s", ErrInsecure, name)
	}
	return nil
}

func devInoDev(st *unix.Stat_t) uint64 { return devOf(st) }
func devInoIno(st *unix.Stat_t) uint64 { return st.Ino }

func sameFile(dirfd int, name, sum string, want Want) (bool, error) {
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, err
	}
	if st.Uid != want.UID || (want.ExactGID && st.Gid != want.GID) {
		return false, nil
	}
	if want.ExactMode && os.FileMode(st.Mode&0o7777).Perm() != want.Mode.Perm() {
		return false, nil
	}
	got, err := hashFD(fd)
	if err != nil {
		return false, err
	}
	return got == sum, nil
}

func hashFD(fd int) (string, error) {
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		return "", err
	}
	h := sha256.New()
	buf := make([]byte, 32*1024)
	for {
		n, err := unix.Read(fd, buf)
		if n > 0 {
			if _, werr := h.Write(buf[:n]); werr != nil {
				return "", werr
			}
		}
		if err != nil {
			return "", err
		}
		if n == 0 {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
	}
}

type sumWriter struct{ fd int }

func (w sumWriter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n, err := unix.Write(w.fd, p)
		if n > 0 {
			total += n
			p = p[n:]
		}
		if err == unix.EINTR {
			continue
		}
		if n == 0 && err == nil {
			return total, io.ErrShortWrite
		}
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func fchownExact(fd int, uid, gid uint32) error {
	var st unix.Stat_t
	if err := fstatFD(fd, &st); err != nil {
		return err
	}
	if st.Uid == uid && st.Gid == gid {
		return nil
	}
	return unix.Fchown(fd, int(uid), int(gid))
}

func tempName(name string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf(".%s.tmp-%s", name, hex.EncodeToString(b[:])), nil
}

// Remove unlinks a regular file or socket. Symlinks, directories and fifos stay.
func (d Dir) Remove(name string) error {
	var st unix.Stat_t
	if err := lstatAt(d.fd, name, &st); err != nil {
		if err == unix.ENOENT {
			return nil
		}
		return err
	}
	typ := st.Mode & unix.S_IFMT
	if typ != unix.S_IFREG && typ != unix.S_IFSOCK {
		return fmt.Errorf("%w: %s", ErrNotRegular, name)
	}
	if st.Uid != d.uid {
		return fmt.Errorf("%w: %s owner", ErrInsecure, name)
	}
	return unix.Unlinkat(d.fd, name, 0)
}

// RemoveEmptyChild removes name when it is an empty directory.
func (d Dir) RemoveEmptyChild(name string) error {
	fd, err := unix.Openat(d.fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	names, err := listNames(fd)
	_ = unix.Close(fd)
	if err != nil {
		return err
	}
	if len(names) > 0 {
		return fmt.Errorf("directory not empty")
	}
	return unix.Unlinkat(d.fd, name, unix.AT_REMOVEDIR)
}

// RemoveIfEmpty removes this directory when it has no entries.
func (d Dir) RemoveIfEmpty() error {
	if d.parent < 0 || d.name == "" || d.name == "." {
		return fmt.Errorf("directory has no parent")
	}
	names, err := listNames(d.fd)
	if err != nil {
		return err
	}
	if len(names) > 0 {
		return fmt.Errorf("directory not empty")
	}
	return unix.Unlinkat(d.parent, d.name, unix.AT_REMOVEDIR)
}

// Names lists directory entries. It does not follow symlinks.
func (d Dir) Names() ([]string, error) { return listNames(d.fd) }

// SweepTemps removes leftover temps for one helper file: ".<base>.tmp-*",
// regular and owned by the trusted uid. Other dotfiles are left alone.
func (d Dir) SweepTemps(base string) (int, error) {
	prefix := "." + base + ".tmp-"
	names, err := listNames(d.fd)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, name := range names {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		var st unix.Stat_t
		if err := unix.Fstatat(d.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			continue
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != d.uid {
			continue
		}
		if err := unix.Unlinkat(d.fd, name, 0); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func listNames(fd int) ([]string, error) {
	// Dup so the caller's directory fd stays open. os.File.ReadDir uses
	// fdopendir, which works on Linux and macOS. /dev/fd does not.
	dup, err := unix.Dup(fd)
	if err != nil {
		return nil, err
	}
	// Dup shares the directory offset. Rewind so a second listing still
	// sees every entry.
	_, _ = unix.Seek(dup, 0, io.SeekStart)
	f := os.NewFile(uintptr(dup), "dir")
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out, nil
}
