//go:build unix

package securefs

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

const maxSymlinkHops = 8

// betweenWalks, when set, runs after the resolving walk and before the
// re-check. Tests use it to swap a symlink target.
var betweenWalks func()

// verifyGOOS is the OS the path rules use. Tests set it to check the
// macOS Application Support exception without a Darwin host.
var verifyGOOS = runtime.GOOS

// lstatAt is Fstatat with AT_SYMLINK_NOFOLLOW. Tests replace it to present
// an owner the host cannot chown to.
var lstatAt = func(dirfd int, name string, st *unix.Stat_t) error {
	return unix.Fstatat(dirfd, name, st, unix.AT_SYMLINK_NOFOLLOW)
}

// fstatFD is Fstat of an already-open descriptor. Tests replace it together
// with lstatAt so a presented owner stays consistent after the file is opened.
var fstatFD = unix.Fstat

// VerifyChain walks an absolute path from "/".
func VerifyChain(path string, want Want) (Handle, error) {
	return VerifyChainFrom("/", path, want)
}

// VerifyChainFrom walks path starting at root. root is "/" in production.
// Tests pass a private directory they own and a path relative to it.
func VerifyChainFrom(root, path string, want Want) (Handle, error) {
	if root == "" {
		root = "/"
	}
	parts, err := partsUnder(root, path)
	if err != nil {
		return Handle{}, err
	}
	rootfd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return Handle{}, err
	}
	defer func() { _ = unix.Close(rootfd) }()

	h1, resolved, err := walk(rootfd, root, parts, want, true)
	if err != nil {
		return Handle{}, err
	}
	if betweenWalks != nil {
		betweenWalks()
	}
	h2, _, err := walk(rootfd, root, parts, want, true)
	if err != nil {
		_ = h1.Close()
		return Handle{}, err
	}
	if h1.dev != h2.dev || h1.ino != h2.ino {
		_ = h1.Close()
		_ = h2.Close()
		return Handle{}, fmt.Errorf("%w: inode changed before re-check", ErrInsecure)
	}
	_ = h2.Close()
	h3, _, err := walk(rootfd, root, resolved, want, false)
	if err != nil {
		_ = h1.Close()
		return Handle{}, err
	}
	if h1.dev != h3.dev || h1.ino != h3.ino {
		_ = h1.Close()
		_ = h3.Close()
		return Handle{}, fmt.Errorf("%w: resolved inode changed", ErrInsecure)
	}
	_ = h1.Close()
	return h3, nil
}

// ReadFileVerified reads a verified file up to max bytes.
func ReadFileVerified(path string, want Want, max int64) ([]byte, error) {
	return ReadFileVerifiedFrom("/", path, want, max)
}

// ReadFileVerifiedFrom is ReadFileVerified with an explicit root.
func ReadFileVerifiedFrom(root, path string, want Want, max int64) ([]byte, error) {
	h, err := VerifyChainFrom(root, path, want)
	if err != nil {
		return nil, err
	}
	defer func() { _ = h.Close() }()
	return h.ReadAll(max)
}

// ReadAll reads the handle from the start, refusing more than max bytes.
func (h Handle) ReadAll(max int64) ([]byte, error) {
	if _, err := unix.Seek(h.fd, 0, io.SeekStart); err != nil {
		return nil, err
	}
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 32*1024)
	for {
		n, err := unix.Read(h.fd, tmp)
		if n > 0 {
			if int64(len(buf))+int64(n) > max {
				return nil, fmt.Errorf("%w: larger than %d bytes", ErrNotRegular, max)
			}
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return buf, nil
		}
	}
}

// Close releases the file descriptor.
func (h *Handle) Close() error {
	if h == nil || h.fd < 0 {
		return nil
	}
	err := unix.Close(h.fd)
	h.fd = -1
	return err
}

func walk(rootfd int, rootPath string, parts []string, want Want, follow bool) (Handle, []string, error) {
	dirfd, err := dupCloexec(rootfd)
	if err != nil {
		return Handle{}, nil, err
	}
	if len(parts) > 0 {
		if err := checkIntermediateFD(dirfd, want, dirRelax{}); err != nil {
			_ = unix.Close(dirfd)
			return Handle{}, nil, err
		}
	}
	resolved := make([]string, 0, len(parts))
	hops := 0
	seen := map[[2]uint64]struct{}{}
	for i := 0; i <= len(parts); i++ {
		if i == len(parts) {
			st := &unix.Stat_t{}
			if err := fstatFD(dirfd, st); err != nil {
				_ = unix.Close(dirfd)
				return Handle{}, nil, err
			}
			if err := checkFinalFD(dirfd, st, want, dirRelax{}); err != nil {
				_ = unix.Close(dirfd)
				return Handle{}, nil, err
			}
			dev, ino := devIno(st)
			return Handle{fd: dirfd, dev: dev, ino: ino}, resolved, nil
		}
		name := parts[i]
		if name == "" || name == "." {
			continue
		}
		if name == ".." {
			pfd, err := unix.Openat(dirfd, "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				_ = unix.Close(dirfd)
				return Handle{}, nil, err
			}
			if err := checkIntermediateFD(pfd, want, dirRelax{}); err != nil {
				_ = unix.Close(pfd)
				_ = unix.Close(dirfd)
				return Handle{}, nil, err
			}
			_ = unix.Close(dirfd)
			dirfd = pfd
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
			}
			continue
		}
		var st unix.Stat_t
		if err := lstatAt(dirfd, name, &st); err != nil {
			_ = unix.Close(dirfd)
			return Handle{}, nil, err
		}
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			if !follow {
				_ = unix.Close(dirfd)
				return Handle{}, nil, fmt.Errorf("%w: symlink %s", ErrInsecure, name)
			}
			if !componentOwnerOK(st.Uid, want.UID) {
				_ = unix.Close(dirfd)
				return Handle{}, nil, fmt.Errorf("%w: symlink owner", ErrInsecure)
			}
			if symlinkRejected(runtime.GOOS, modeOf(&st)&0o7777) {
				_ = unix.Close(dirfd)
				return Handle{}, nil, fmt.Errorf("%w: symlink mode", ErrInsecure)
			}
			dev, ino := devIno(&st)
			key := [2]uint64{dev, ino}
			if _, ok := seen[key]; ok {
				_ = unix.Close(dirfd)
				return Handle{}, nil, fmt.Errorf("%w: symlink loop", ErrInsecure)
			}
			seen[key] = struct{}{}
			hops++
			if hops > maxSymlinkHops {
				_ = unix.Close(dirfd)
				return Handle{}, nil, fmt.Errorf("%w: too many symlink hops", ErrInsecure)
			}
			target, err := readlinkat(dirfd, name)
			if err != nil {
				_ = unix.Close(dirfd)
				return Handle{}, nil, err
			}
			reset, tparts, err := relativize(rootPath, target)
			if err != nil {
				_ = unix.Close(dirfd)
				return Handle{}, nil, err
			}
			rest := append([]string{}, parts[i+1:]...)
			parts = append(tparts, rest...)
			i = -1
			if reset {
				_ = unix.Close(dirfd)
				dirfd, err = dupCloexec(rootfd)
				if err != nil {
					return Handle{}, nil, err
				}
				if err := checkIntermediateFD(dirfd, want, dirRelax{}); err != nil {
					_ = unix.Close(dirfd)
					return Handle{}, nil, err
				}
				resolved = nil
			}
			continue
		}
		last := i == len(parts)-1
		if !last {
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				_ = unix.Close(dirfd)
				return Handle{}, nil, fmt.Errorf("%w: %s is not a directory", ErrInsecure, name)
			}
			relax, err := stockDirRelax(verifyGOOS, name, resolved, &st)
			if err != nil {
				_ = unix.Close(dirfd)
				return Handle{}, nil, err
			}
			if err := checkIntermediateStat(&st, want, relax); err != nil {
				_ = unix.Close(dirfd)
				return Handle{}, nil, err
			}
			next, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				_ = unix.Close(dirfd)
				return Handle{}, nil, err
			}
			if err := checkIntermediateFD(next, want, relax); err != nil {
				_ = unix.Close(next)
				_ = unix.Close(dirfd)
				return Handle{}, nil, err
			}
			_ = unix.Close(dirfd)
			dirfd = next
			resolved = append(resolved, name)
			continue
		}
		relax, err := stockDirRelax(verifyGOOS, name, resolved, &st)
		if err != nil {
			_ = unix.Close(dirfd)
			return Handle{}, nil, err
		}
		if err := checkFinalStat(&st, want, relax); err != nil {
			_ = unix.Close(dirfd)
			return Handle{}, nil, err
		}
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		if want.Kind == KindDir {
			flags |= unix.O_DIRECTORY
		}
		fd, err := unix.Openat(dirfd, name, flags, 0)
		if err != nil {
			_ = unix.Close(dirfd)
			return Handle{}, nil, err
		}
		_ = unix.Close(dirfd)
		var st2 unix.Stat_t
		if err := fstatFD(fd, &st2); err != nil {
			_ = unix.Close(fd)
			return Handle{}, nil, err
		}
		if err := checkFinalFD(fd, &st2, want, relax); err != nil {
			_ = unix.Close(fd)
			return Handle{}, nil, err
		}
		dev, ino := devIno(&st2)
		resolved = append(resolved, name)
		return Handle{fd: fd, dev: dev, ino: ino}, resolved, nil
	}
	_ = unix.Close(dirfd)
	return Handle{}, nil, fmt.Errorf("%w: empty walk", ErrInsecure)
}

// pathComponents returns the cleaned path elements. A leading slash, a trailing
// slash, and empty elements from strings.Split are dropped, so "/Library" and
// "Library" are the same chain. ".." is kept.
func pathComponents(p string) []string {
	p = filepath.ToSlash(filepath.Clean(p))
	if p == "/" || p == "." {
		return nil
	}
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	raw := strings.Split(p, "/")
	out := make([]string, 0, len(raw))
	for _, part := range raw {
		if part == "" || part == "." {
			continue
		}
		out = append(out, part)
	}
	return out
}

func partsUnder(root, p string) ([]string, error) {
	if p == "" || p == "." {
		return nil, nil
	}
	// An absolute path inside a private root is relative to that root.
	// An absolute path outside it is refused. Root "/" keeps the absolute components.
	if filepath.IsAbs(p) && root != "/" && root != "" {
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("%w: path escapes root", ErrInsecure)
		}
		return pathComponents(rel), nil
	}
	return pathComponents(p), nil
}

// StatNoFollow returns the owner and mode of the final component of rel.
// Intermediate directories are opened by the same walk as VerifyChain, so a
// root-owned symlink such as /usr/local is followed and a symlink owned by
// anyone else is refused. The final name is lstat'd and is not followed.
// uid is the owner that walk accepts. The lstat seam applies to that name.
func StatNoFollow(root, rel string, uid uint32) (uint32, os.FileMode, error) {
	if root == "" {
		root = "/"
	}
	parts, err := partsUnder(root, rel)
	if err != nil {
		return 0, 0, err
	}
	if len(parts) == 0 {
		return 0, 0, fmt.Errorf("%w: empty path", ErrInsecure)
	}
	parent := "."
	if len(parts) > 1 {
		parent = strings.Join(parts[:len(parts)-1], "/")
	}
	dir, err := OpenDir(root, parent, Want{UID: uid, Kind: KindDir, Mode: 0o755})
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = dir.Close() }()
	var st unix.Stat_t
	if err := lstatAt(dir.fd, parts[len(parts)-1], &st); err != nil {
		return 0, 0, err
	}
	return st.Uid, fileModeOf(&st), nil
}

func fileModeOf(st *unix.Stat_t) os.FileMode {
	m := os.FileMode(modeOf(st) & 0o777)
	switch modeOf(st) & unix.S_IFMT {
	case unix.S_IFDIR:
		m |= os.ModeDir
	case unix.S_IFLNK:
		m |= os.ModeSymlink
	case unix.S_IFSOCK:
		m |= os.ModeSocket
	case unix.S_IFIFO:
		m |= os.ModeNamedPipe
	}
	return m
}

// relativize interprets a symlink target against the walk root.
// An absolute target restarts at the root. A target that leaves the root is refused.
func relativize(rootPath, target string) (reset bool, parts []string, err error) {
	if !strings.HasPrefix(target, "/") {
		if target == "" {
			return false, nil, fmt.Errorf("%w: empty symlink", ErrInsecure)
		}
		return false, pathComponents(target), nil
	}
	if rootPath == "" {
		rootPath = "/"
	}
	rel, err := filepath.Rel(rootPath, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, nil, fmt.Errorf("%w: symlink escapes root", ErrInsecure)
	}
	if rel == "." {
		return true, nil, nil
	}
	return true, pathComponents(rel), nil
}

func readlinkat(dirfd int, name string) (string, error) {
	buf := make([]byte, 256)
	for {
		n, err := unix.Readlinkat(dirfd, name, buf)
		if err != nil {
			return "", err
		}
		if n < len(buf) {
			return string(buf[:n]), nil
		}
		buf = make([]byte, len(buf)*2)
	}
}

func checkIntermediateFD(fd int, want Want, relax dirRelax) error {
	var st unix.Stat_t
	if err := fstatFD(fd, &st); err != nil {
		return err
	}
	if err := checkIntermediateStat(&st, want, relax); err != nil {
		return err
	}
	ok, err := hasACL(fd)
	if err != nil {
		return err
	}
	if ok {
		return fmt.Errorf("%w: ACL", ErrInsecure)
	}
	return nil
}

func checkIntermediateStat(st *unix.Stat_t, want Want, relax dirRelax) error {
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%w: not a directory", ErrInsecure)
	}
	if !componentOwnerOK(st.Uid, want.UID) {
		return fmt.Errorf("%w: directory owner", ErrInsecure)
	}
	if err := modeBits(modeOf(st), false, 0, relax); err != nil {
		return err
	}
	return nil
}

// dirRelax records a stock-directory exception. Zero means the generic rules.
type dirRelax struct {
	group  bool
	sticky bool
}

// stockDirRelax accepts the documented stock OS directories and nothing else.
func stockDirRelax(goos, name string, parents []string, st *unix.Stat_t) (dirRelax, error) {
	if r, ok, err := darwinDirRelax(goos, name, parents, st); ok || err != nil {
		return r, err
	}
	r, _, err := logDirRelax(goos, name, parents, st)
	return r, err
}

// darwinDirRelax accepts two stock macOS directories and nothing else.
// Application Support is root:admin (gid 80), mode 0755 or 0775.
// PrivilegedHelperTools is root:wheel (gid 0), mode 0755 or 1755.
// Any other owner, group, mode, path, or OS is not an exception.
func darwinDirRelax(goos, name string, parents []string, st *unix.Stat_t) (dirRelax, bool, error) {
	if len(parents) != 1 || parents[0] != "Library" {
		return dirRelax{}, false, nil
	}
	if name != "Application Support" && name != "PrivilegedHelperTools" {
		return dirRelax{}, false, nil
	}
	if goos != "darwin" {
		return dirRelax{}, false, nil
	}
	if st.Uid != 0 {
		return dirRelax{}, true, fmt.Errorf("%w: %s owner", ErrInsecure, name)
	}
	mode := modeOf(st) & 0o7777
	switch name {
	case "Application Support":
		if st.Gid != 80 {
			return dirRelax{}, true, fmt.Errorf("%w: %s group", ErrInsecure, name)
		}
		switch mode {
		case 0o755:
			return dirRelax{}, true, nil
		case 0o775:
			return dirRelax{group: true}, true, nil
		default:
			return dirRelax{}, true, fmt.Errorf("%w: %s mode", ErrInsecure, name)
		}
	default:
		if st.Gid != 0 {
			return dirRelax{}, true, fmt.Errorf("%w: %s group", ErrInsecure, name)
		}
		switch mode {
		case 0o755:
			return dirRelax{}, true, nil
		case 0o1755:
			return dirRelax{sticky: true}, true, nil
		default:
			return dirRelax{}, true, fmt.Errorf("%w: %s mode", ErrInsecure, name)
		}
	}
}

// logDirRelax accepts stock /var/log (and Darwin /private/var/log). Ubuntu
// often uses 0775 root:syslog; without this exception EnsureDir cannot create
// /var/log/genv for the helper audit log.
func logDirRelax(goos, name string, parents []string, st *unix.Stat_t) (dirRelax, bool, error) {
	if name != "log" || !logDirParentsOK(parents) {
		return dirRelax{}, false, nil
	}
	if goos != "linux" && goos != "darwin" {
		return dirRelax{}, false, nil
	}
	// Stock /var/log is root-owned. A non-root tree (tests) is not this exception;
	// fall through to the ordinary ownership checks against Want.UID.
	if st.Uid != 0 {
		return dirRelax{}, false, nil
	}
	switch modeOf(st) & 0o7777 {
	case 0o755:
		return dirRelax{}, true, nil
	case 0o775:
		return dirRelax{group: true}, true, nil
	default:
		return dirRelax{}, true, fmt.Errorf("%w: %s mode", ErrInsecure, name)
	}
}

// logDirParentsOK accepts only stock /var/log and Darwin /private/var/log.
func logDirParentsOK(parents []string) bool {
	switch len(parents) {
	case 1:
		return parents[0] == "var"
	case 2:
		return parents[0] == "private" && parents[1] == "var"
	default:
		return false
	}
}

func checkFinalStat(st *unix.Stat_t, want Want, relax dirRelax) error {
	switch want.Kind {
	case KindDir:
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return fmt.Errorf("%w: not a directory", ErrNotRegular)
		}
	case KindSocket:
		if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
			return fmt.Errorf("%w: not a socket", ErrNotRegular)
		}
	default:
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return fmt.Errorf("%w", ErrNotRegular)
		}
	}
	if !componentOwnerOK(st.Uid, want.UID) {
		return fmt.Errorf("%w: owner", ErrInsecure)
	}
	if want.ExactGID && st.Gid != want.GID {
		return fmt.Errorf("%w: group", ErrInsecure)
	}
	return modeBits(modeOf(st), want.ExactMode, want.Mode, relax)
}

func checkFinalFD(fd int, st *unix.Stat_t, want Want, relax dirRelax) error {
	if st == nil {
		st = &unix.Stat_t{}
		if err := fstatFD(fd, st); err != nil {
			return err
		}
	}
	if err := checkFinalStat(st, want, relax); err != nil {
		return err
	}
	ok, err := hasACL(fd)
	if err != nil {
		return err
	}
	if ok {
		return fmt.Errorf("%w: ACL", ErrInsecure)
	}
	return nil
}

func modeBits(mode uint32, exact bool, want os.FileMode, relax dirRelax) error {
	perm := mode & 0o7777
	if perm&0o002 != 0 || (perm&0o020 != 0 && !relax.group) {
		return fmt.Errorf("%w: group or world writable", ErrInsecure)
	}
	special := perm & 0o7000
	if relax.sticky {
		special &^= 0o1000
	}
	if special != 0 {
		return fmt.Errorf("%w: special mode bit", ErrInsecure)
	}
	if exact {
		got := perm
		if relax.sticky {
			got &^= 0o1000
		}
		if os.FileMode(got) != want.Perm() {
			return fmt.Errorf("%w: mode %o", ErrInsecure, perm)
		}
	}
	return nil
}

func componentOwnerOK(have, want uint32) bool { return have == want }

func symlinkModeIgnored(goos string) bool { return goos == "linux" }

func symlinkRejected(goos string, mode uint32) bool {
	if symlinkModeIgnored(goos) {
		return false
	}
	return mode&0o022 != 0 || mode&0o7000 != 0
}

func devIno(st *unix.Stat_t) (uint64, uint64) {
	return devOf(st), st.Ino
}

func dupCloexec(fd int) (int, error) {
	n, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	return n, err
}
