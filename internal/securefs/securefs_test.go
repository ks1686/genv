//go:build unix

package securefs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// R1, R7, R14, and R15. Install-level assertions live in helperinstall.

func TestR1ModesAndSymlinks(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	root := t.TempDir()
	mustMkdir(t, root, 0o755)
	wantFile := Want{UID: uid, GID: gid, Mode: 0o644, Kind: KindFile, ExactMode: true, ExactGID: true}
	wantDir := Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: true, ExactGID: true}

	// Accepted: a plain file behind root-owned (here, caller-owned) directories.
	good := filepath.Join(root, "good")
	mustWrite(t, good, []byte("hello"), 0o644)
	h, err := VerifyChainFrom(root, "good", wantFile)
	if err != nil {
		t.Fatalf("good file: %v", err)
	}
	buf, err := h.ReadAll(1024)
	if err != nil || string(buf) != "hello" {
		t.Fatalf("read %q %v", buf, err)
	}
	_ = h.Close()

	// Accepted symlink cases.
	target := filepath.Join(root, "target")
	mustWrite(t, target, []byte("via-link"), 0o644)
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChainFrom(root, "link", wantFile); err != nil {
		t.Fatalf("absolute root-owned symlink: %v", err)
	}
	rel := filepath.Join(root, "rel")
	if err := os.Symlink("target", rel); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChainFrom(root, "rel", wantFile); err != nil {
		t.Fatalf("relative symlink: %v", err)
	}
	// Two-hop chain: a -> b -> target.
	b := filepath.Join(root, "b")
	if err := os.Symlink("target", b); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(root, "a")
	if err := os.Symlink("b", a); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChainFrom(root, "a", wantFile); err != nil {
		t.Fatalf("two-hop symlink: %v", err)
	}
	// Silverblue-style directory symlink and an /etc -> private/etc shape.
	priv := filepath.Join(root, "private", "etc")
	mustMkdirAll(t, priv, 0o755)
	mustWrite(t, filepath.Join(priv, "policy"), []byte("p"), 0o644)
	if err := os.Symlink("private/etc", filepath.Join(root, "etc")); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChainFrom(root, "etc/policy", wantFile); err != nil {
		t.Fatalf("relative dir symlink: %v", err)
	}
	usr := filepath.Join(root, "usr")
	mustMkdir(t, usr, 0o755)
	localTarget := filepath.Join(root, "sysroot", "usr", "local")
	mustMkdirAll(t, localTarget, 0o755)
	mustWrite(t, filepath.Join(localTarget, "bin"), []byte("b"), 0o644)
	if err := os.Symlink("../sysroot/usr/local", filepath.Join(usr, "local")); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChainFrom(root, "usr/local/bin", wantFile); err != nil {
		t.Fatalf("silverblue-style symlink: %v", err)
	}

	// Rejected layouts.
	rejects := []struct {
		name string
		fn   func(dir string)
		rel  string
		want Want
	}{
		{"group writable file", func(dir string) {
			p := filepath.Join(dir, "gw")
			mustWrite(t, p, []byte("x"), 0o664)
		}, "gw", wantFile},
		{"world writable dir", func(dir string) {
			p := filepath.Join(dir, "ow")
			mustMkdir(t, p, 0o755)
			mustWrite(t, filepath.Join(p, "f"), []byte("x"), 0o644)
			mustChmod(t, p, 0o777)
		}, "ow/f", wantFile},
		{"group writable dir", func(dir string) {
			p := filepath.Join(dir, "gwdir")
			mustMkdir(t, p, 0o755)
			mustWrite(t, filepath.Join(p, "f"), []byte("x"), 0o644)
			mustChmod(t, p, 0o775)
		}, "gwdir/f", wantFile},
		{"sticky world writable parent", func(dir string) {
			p := filepath.Join(dir, "tmp")
			mustMkdir(t, p, 0o755)
			mustWrite(t, filepath.Join(p, "f"), []byte("x"), 0o644)
			mustChmod(t, p, 0o1777)
		}, "tmp/f", wantFile},
		{"setuid file", func(dir string) {
			p := filepath.Join(dir, "suid")
			mustWrite(t, p, []byte("x"), 0o755)
			mustChmod(t, p, 0o4755)
		}, "suid", Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindFile, ExactMode: true, ExactGID: true}},
		{"setgid dir", func(dir string) {
			p := filepath.Join(dir, "sgid")
			mustMkdir(t, p, 0o755)
			mustChmod(t, p, 0o2755)
		}, "sgid", wantDir},
		{"sticky dir", func(dir string) {
			p := filepath.Join(dir, "sticky")
			mustMkdir(t, p, 0o755)
			mustChmod(t, p, 0o1755)
		}, "sticky", wantDir},
		{"symlink to world writable target", func(dir string) {
			bad := filepath.Join(dir, "bad")
			mustMkdir(t, bad, 0o777)
			mustWrite(t, filepath.Join(bad, "f"), []byte("nope"), 0o644)
			if err := os.Symlink(filepath.Join(bad, "f"), filepath.Join(dir, "badlink")); err != nil {
				t.Fatal(err)
			}
		}, "badlink", wantFile},
		{"too many hops", func(dir string) {
			prev := "endfile"
			mustWrite(t, filepath.Join(dir, prev), []byte("z"), 0o644)
			for i := 0; i < 9; i++ {
				name := fmt.Sprintf("hop%d", i)
				if err := os.Symlink(prev, filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
				prev = name
			}
		}, "hop8", wantFile},
		{"loop", func(dir string) {
			if err := os.Symlink("loopb", filepath.Join(dir, "loopa")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("loopa", filepath.Join(dir, "loopb")); err != nil {
				t.Fatal(err)
			}
		}, "loopa", wantFile},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(root, "case-"+sanitize(tc.name))
			mustMkdir(t, dir, 0o755)
			tc.fn(dir)
			_, err := VerifyChainFrom(dir, tc.rel, tc.want)
			if err == nil {
				t.Fatal("expected insecure or refusal")
			}
			if !errors.Is(err, ErrInsecure) && !errors.Is(err, ErrNotRegular) {
				t.Fatalf("err = %v, want ErrInsecure", err)
			}
		})
	}
}

func TestR1EightHopsAccepted(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	dir := t.TempDir()
	mustMkdir(t, dir, 0o755)
	prev := "endfile"
	mustWrite(t, filepath.Join(dir, prev), []byte("z"), 0o644)
	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("hop%d", i)
		if err := os.Symlink(prev, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		prev = name
	}
	want := Want{UID: uid, GID: gid, Mode: 0o644, Kind: KindFile, ExactMode: true, ExactGID: true}
	if _, err := VerifyChainFrom(dir, "hop7", want); err != nil {
		t.Fatalf("8 hops should be accepted: %v", err)
	}
}

func TestR1SymlinkSwappedBeforeRecheck(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	dir := t.TempDir()
	mustMkdir(t, dir, 0o755)
	mustWrite(t, filepath.Join(dir, "one"), []byte("one"), 0o644)
	mustWrite(t, filepath.Join(dir, "two"), []byte("two"), 0o644)
	if err := os.Symlink("one", filepath.Join(dir, "swap")); err != nil {
		t.Fatal(err)
	}
	betweenWalks = func() {
		_ = os.Remove(filepath.Join(dir, "swap"))
		_ = os.Symlink("two", filepath.Join(dir, "swap"))
	}
	t.Cleanup(func() { betweenWalks = nil })
	want := Want{UID: uid, GID: gid, Mode: 0o644, Kind: KindFile, ExactMode: true, ExactGID: true}
	_, err := VerifyChainFrom(dir, "swap", want)
	if err == nil {
		t.Fatal("swapped symlink was accepted")
	}
}

func TestR1SymlinkModePolicy(t *testing.T) {
	if symlinkModeIgnored("linux") != true {
		t.Fatal("linux symlink modes must be ignored")
	}
	if symlinkModeIgnored("darwin") {
		t.Fatal("darwin symlink modes must be checked")
	}
	if !symlinkRejected("darwin", 0o777) {
		t.Fatal("darwin group/world writable symlink must be rejected")
	}
	if symlinkRejected("linux", 0o777) {
		t.Fatal("linux 0777 symlink mode must not be rejected on its own")
	}
}

func TestR1ACLRejected(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("posix ACL xattrs are a linux check")
	}
	dir := t.TempDir()
	mustMkdir(t, dir, 0o755)
	path := filepath.Join(dir, "acl")
	mustWrite(t, path, []byte("a"), 0o644)
	if err := attachUserACL(path, uint32(os.Getuid())); err != nil {
		t.Skipf("cannot attach an ACL: %v", err)
	}
	want := Want{UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), Mode: 0o644, Kind: KindFile, ExactMode: true, ExactGID: true}
	_, err := VerifyChainFrom(dir, "acl", want)
	if !errors.Is(err, ErrInsecure) {
		t.Fatalf("ACL file err = %v, want ErrInsecure", err)
	}
}

func TestDarwinApplicationSupportGroupWrite(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	root := t.TempDir()
	mustMkdir(t, root, 0o755)
	lib := filepath.Join(root, "Library")
	mustMkdir(t, lib, 0o755)
	app := filepath.Join(lib, "Application Support")
	mustMkdir(t, app, 0o775)
	genvDir := filepath.Join(app, "genv")
	mustMkdir(t, genvDir, 0o755)
	want := Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: true, ExactGID: true}
	if _, err := VerifyChainFrom(root, "Library/Application Support/genv", want); err == nil {
		t.Fatal("user-owned Application Support 0775 was accepted")
	}
	mustChmod(t, app, 0o777)
	if _, err := VerifyChainFrom(root, "Library/Application Support/genv", want); err == nil {
		t.Fatal("world-writable Application Support was accepted")
	}
	other := filepath.Join(root, "other")
	mustMkdir(t, other, 0o775)
	if _, err := VerifyChainFrom(root, "other", Want{UID: uid, GID: gid, Mode: 0o775, Kind: KindDir, ExactMode: true, ExactGID: true}); err == nil {
		t.Fatal("unrelated group-writable directory was accepted")
	}
}

func TestR1ForeignSymlinkOwner(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	orig := lstatAt
	t.Cleanup(func() { lstatAt = orig })
	foreign := map[string]bool{}
	lstatAt = func(dirfd int, name string, st *unix.Stat_t) error {
		if err := orig(dirfd, name, st); err != nil {
			return err
		}
		if foreign[name] && st.Mode&unix.S_IFMT == unix.S_IFLNK {
			st.Uid = uid + 1
		}
		return nil
	}
	want := Want{UID: uid, GID: gid, Mode: 0o644, Kind: KindFile, ExactMode: true, ExactGID: true}

	t.Run("middle", func(t *testing.T) {
		foreign = map[string]bool{"mid": true}
		root := foreignLinkRoot(t)
		dest := filepath.Join(root, "dest")
		mustMkdir(t, dest, 0o755)
		mustWrite(t, filepath.Join(dest, "file"), []byte("x"), 0o644)
		if err := os.Symlink("dest", filepath.Join(root, "mid")); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyChainFrom(root, "mid/file", want); err == nil {
			t.Fatal("foreign-owned middle symlink was accepted")
		}
	})
	t.Run("final", func(t *testing.T) {
		foreign = map[string]bool{"link": true}
		root := foreignLinkRoot(t)
		mustWrite(t, filepath.Join(root, "file"), []byte("x"), 0o644)
		if err := os.Symlink("file", filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyChainFrom(root, "link", want); err == nil {
			t.Fatal("foreign-owned final symlink was accepted")
		}
	})
	t.Run("inside resolved target", func(t *testing.T) {
		foreign = map[string]bool{"inner": true}
		root := foreignLinkRoot(t)
		nest := filepath.Join(root, "nest")
		mustMkdir(t, nest, 0o755)
		mustWrite(t, filepath.Join(nest, "file"), []byte("x"), 0o644)
		if err := os.Symlink("file", filepath.Join(nest, "inner")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("nest", filepath.Join(root, "top")); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyChainFrom(root, "top/inner", want); err == nil {
			t.Fatal("foreign-owned symlink inside a resolved target was accepted")
		}
	})
	t.Run("same owner accepted", func(t *testing.T) {
		foreign = map[string]bool{}
		root := foreignLinkRoot(t)
		mustWrite(t, filepath.Join(root, "file"), []byte("x"), 0o644)
		if err := os.Symlink("file", filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyChainFrom(root, "link", want); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAbsoluteDarwinPathComponents(t *testing.T) {
	tools := "/Library/PrivilegedHelperTools"
	support := "/Library/Application Support/genv"
	if got, want := pathComponents(tools), []string{"Library", "PrivilegedHelperTools"}; !reflectDeepEqual(got, want) {
		t.Fatalf("tools components %v", got)
	}
	if got, want := pathComponents(support), []string{"Library", "Application Support", "genv"}; !reflectDeepEqual(got, want) {
		t.Fatalf("support components %v", got)
	}
	// A Layout.Root fixture passes the production path with the leading slash removed.
	for _, abs := range []string{tools, support} {
		rooted := strings.TrimPrefix(abs, "/")
		if !reflectDeepEqual(pathComponents(abs), pathComponents(rooted)) {
			t.Fatalf("root form of %s differs: %v vs %v", abs, pathComponents(abs), pathComponents(rooted))
		}
	}
	parent, name := splitParent(tools)
	if name != "PrivilegedHelperTools" || !reflectDeepEqual(pathComponents(parent), []string{"Library"}) {
		t.Fatalf("EnsureDir parents of %s: parent %q name %q components %v", tools, parent, name, pathComponents(parent))
	}
	parent, name = splitParent(support)
	if name != "genv" || !reflectDeepEqual(pathComponents(parent), []string{"Library", "Application Support"}) {
		t.Fatalf("EnsureDir parents of %s: parent %q name %q components %v", support, parent, name, pathComponents(parent))
	}
	stTools := unix.Stat_t{Uid: 0, Gid: 0, Mode: unix.S_IFDIR | 0o1755}
	relax, ok, err := darwinDirRelax("darwin", "PrivilegedHelperTools", pathComponents("/Library"), &stTools)
	if err != nil || !ok || !relax.sticky {
		t.Fatalf("1755 tools relax %+v ok %v err %v", relax, ok, err)
	}
	stSupport := unix.Stat_t{Uid: 0, Gid: 80, Mode: unix.S_IFDIR | 0o775}
	relax, ok, err = darwinDirRelax("darwin", "Application Support", pathComponents("/Library"), &stSupport)
	if err != nil || !ok || !relax.group {
		t.Fatalf("0775 support relax %+v ok %v err %v", relax, ok, err)
	}
	// An unnormalized absolute parent is ["", "Library"] and is not the exception.
	bad, badOK, badErr := darwinDirRelax("darwin", "PrivilegedHelperTools", []string{"", "Library"}, &stTools)
	if badOK || (badErr == nil && bad.sticky) {
		t.Fatal("empty parent element was treated as Library")
	}
	stLog := unix.Stat_t{Uid: 0, Gid: 4, Mode: unix.S_IFDIR | 0o775}
	relax, ok, err = logDirRelax("linux", "log", []string{"var"}, &stLog)
	if err != nil || !ok || !relax.group {
		t.Fatalf("0775 /var/log relax %+v ok %v err %v", relax, ok, err)
	}
}

func TestEnsureDirAbsoluteDarwinPaths(t *testing.T) {
	origOS, origL, origF := verifyGOOS, lstatAt, fstatFD
	t.Cleanup(func() { verifyGOOS, lstatAt, fstatFD = origOS, origL, origF })
	verifyGOOS = "darwin"
	lstatAt = func(dirfd int, name string, st *unix.Stat_t) error {
		if err := origL(dirfd, name, st); err != nil {
			return err
		}
		st.Uid = 0
		st.Gid = 0
		if name == "Application Support" {
			st.Gid = 80
		}
		return nil
	}
	fstatFD = func(fd int, st *unix.Stat_t) error {
		if err := origF(fd, st); err != nil {
			return err
		}
		st.Uid = 0
		st.Gid = 0
		return nil
	}
	root := t.TempDir()
	mustMkdir(t, root, 0o755)
	mustMkdir(t, filepath.Join(root, "Library"), 0o755)
	mustMkdir(t, filepath.Join(root, "Library", "PrivilegedHelperTools"), 0o1755)
	mustMkdir(t, filepath.Join(root, "Library", "Application Support"), 0o775)
	if !reflectDeepEqual(pathComponents("/Library/PrivilegedHelperTools"), []string{"Library", "PrivilegedHelperTools"}) {
		t.Fatal("pathComponents dropped the Library element")
	}
	if !reflectDeepEqual(pathComponents("/Library/Application Support/genv"), []string{"Library", "Application Support", "genv"}) {
		t.Fatal("pathComponents dropped an Application Support element")
	}
	want := Want{UID: 0, GID: 0, Mode: 0o755, Kind: KindDir, ExactMode: true, ExactGID: true}
	if _, _, err := EnsureDir(root, "Library/PrivilegedHelperTools", want); err != nil {
		t.Fatalf("PrivilegedHelperTools: %v", err)
	}
	if _, created, err := EnsureDir(root, "Library/Application Support/genv", want); err != nil || !created {
		t.Fatalf("genv dir created %v err %v", created, err)
	}
	// Parent "./Library" is not absolute, so partsUnder does not remap it.
	// pathComponents drops the dot. strings.Split does not, and 1755 is refused.
	if _, _, err := EnsureDir(root, "./Library/PrivilegedHelperTools", want); err != nil {
		t.Fatalf("EnsureDir ./Library/PrivilegedHelperTools: %v", err)
	}
}

func TestPartsUnderRefusesEscape(t *testing.T) {
	root := t.TempDir()
	_, err := partsUnder(root, "/etc/passwd")
	if err == nil || !strings.Contains(err.Error(), "path escapes root") {
		t.Fatalf("partsUnder(%q, /etc/passwd) = %v", root, err)
	}
	inside := filepath.Join(root, "Library")
	got, err := partsUnder(root, inside)
	if err != nil || !reflectDeepEqual(got, []string{"Library"}) {
		t.Fatalf("partsUnder inside root = %v %v", got, err)
	}
}

func reflectDeepEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestR1DirectoryOwner(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	orig := lstatAt
	t.Cleanup(func() { lstatAt = orig })
	lstatAt = func(dirfd int, name string, st *unix.Stat_t) error {
		if err := orig(dirfd, name, st); err != nil {
			return err
		}
		if name == "mid" && st.Mode&unix.S_IFMT == unix.S_IFDIR {
			st.Uid = uid + 1
		}
		return nil
	}
	root := t.TempDir()
	mustMkdir(t, root, 0o755)
	mid := filepath.Join(root, "mid")
	mustMkdir(t, mid, 0o755)
	mustWrite(t, filepath.Join(mid, "file"), []byte("x"), 0o644)
	want := Want{UID: uid, GID: gid, Mode: 0o644, Kind: KindFile, ExactMode: true, ExactGID: true}
	if _, err := VerifyChainFrom(root, "mid/file", want); err == nil {
		t.Fatal("directory owned by another user was accepted")
	}
}

func foreignLinkRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mustMkdir(t, root, 0o755)
	return root
}

func TestApplicationSupportException(t *testing.T) {
	origOS, origL, origF := verifyGOOS, lstatAt, fstatFD
	t.Cleanup(func() {
		verifyGOOS, lstatAt, fstatFD = origOS, origL, origF
	})
	appGID := uint32(80)
	toolsGID := uint32(0)
	ownerUID := uint32(0)
	lstatAt = func(dirfd int, name string, st *unix.Stat_t) error {
		if err := origL(dirfd, name, st); err != nil {
			return err
		}
		st.Uid = 0
		st.Gid = 0
		if name == "Application Support" {
			st.Uid = ownerUID
			st.Gid = appGID
		}
		if name == "PrivilegedHelperTools" {
			st.Gid = toolsGID
		}
		return nil
	}
	fstatFD = func(fd int, st *unix.Stat_t) error {
		if err := origF(fd, st); err != nil {
			return err
		}
		st.Uid = 0
		st.Gid = 0
		return nil
	}
	want := Want{UID: 0, GID: 0, Mode: 0o755, Kind: KindDir, ExactMode: true, ExactGID: true}

	t.Run("linux same mode rejected", func(t *testing.T) {
		verifyGOOS = "linux"
		appGID = 80
		root := appSupportTree(t, "Library", "Application Support", 0o755)
		if _, err := VerifyChainFrom(root, "Library/Application Support/genv", want); err == nil {
			t.Fatal("linux accepted group-writable Application Support")
		}
	})
	t.Run("different group rejected", func(t *testing.T) {
		verifyGOOS = "darwin"
		appGID = 81
		root := appSupportTree(t, "Library", "Application Support", 0o755)
		if _, err := VerifyChainFrom(root, "Library/Application Support/genv", want); err == nil {
			t.Fatal("Application Support with a non-admin group was accepted")
		}
	})
	t.Run("different path rejected", func(t *testing.T) {
		verifyGOOS = "darwin"
		appGID = 80
		root := appSupportTree(t, "Library", "Other", 0o755)
		if _, err := VerifyChainFrom(root, "Library/Other/genv", want); err == nil {
			t.Fatal("a different 0775 path was accepted")
		}
	})
	t.Run("group writable genv rejected", func(t *testing.T) {
		verifyGOOS = "darwin"
		appGID = 80
		root := appSupportTree(t, "Library", "Application Support", 0o775)
		if _, err := VerifyChainFrom(root, "Library/Application Support/genv", want); err == nil {
			t.Fatal("group-writable genv directory was accepted")
		}
	})
	t.Run("exact macos accepted", func(t *testing.T) {
		verifyGOOS = "darwin"
		appGID = 80
		ownerUID = 0
		root := appSupportTree(t, "Library", "Application Support", 0o755)
		if _, err := VerifyChainFrom(root, "Library/Application Support/genv", want); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("application support 0755 accepted", func(t *testing.T) {
		verifyGOOS = "darwin"
		appGID = 80
		ownerUID = 0
		root := appSupportTree(t, "Library", "Application Support", 0o755)
		mustChmod(t, filepath.Join(root, "Library", "Application Support"), 0o755)
		if _, err := VerifyChainFrom(root, "Library/Application Support/genv", want); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("wrong owner rejected", func(t *testing.T) {
		verifyGOOS = "darwin"
		appGID = 80
		ownerUID = 5
		root := appSupportTree(t, "Library", "Application Support", 0o755)
		if _, err := VerifyChainFrom(root, "Library/Application Support/genv", want); err == nil {
			t.Fatal("non-root Application Support was accepted")
		}
	})
	t.Run("privileged helper tools 1755 accepted", func(t *testing.T) {
		verifyGOOS = "darwin"
		ownerUID = 0
		toolsGID = 0
		root := helperToolsTree(t, 0o1755)
		if _, err := VerifyChainFrom(root, "Library/PrivilegedHelperTools", want); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("privileged helper tools 0755 accepted", func(t *testing.T) {
		verifyGOOS = "darwin"
		ownerUID = 0
		toolsGID = 0
		root := helperToolsTree(t, 0o755)
		if _, err := VerifyChainFrom(root, "Library/PrivilegedHelperTools", want); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("privileged helper tools wrong group rejected", func(t *testing.T) {
		verifyGOOS = "darwin"
		ownerUID = 0
		toolsGID = 80
		root := helperToolsTree(t, 0o1755)
		if _, err := VerifyChainFrom(root, "Library/PrivilegedHelperTools", want); err == nil {
			t.Fatal("PrivilegedHelperTools with a non-wheel group was accepted")
		}
	})
	t.Run("linux sticky tools rejected", func(t *testing.T) {
		verifyGOOS = "linux"
		ownerUID = 0
		toolsGID = 0
		root := helperToolsTree(t, 0o1755)
		if _, err := VerifyChainFrom(root, "Library/PrivilegedHelperTools", want); err == nil {
			t.Fatal("linux accepted sticky PrivilegedHelperTools")
		}
	})
}

func helperToolsTree(t *testing.T, mode os.FileMode) string {
	t.Helper()
	root := t.TempDir()
	mustMkdir(t, root, 0o755)
	lib := filepath.Join(root, "Library")
	mustMkdir(t, lib, 0o755)
	mustMkdir(t, filepath.Join(lib, "PrivilegedHelperTools"), mode)
	return root
}

func appSupportTree(t *testing.T, parent, app string, genvMode os.FileMode) string {
	t.Helper()
	root := t.TempDir()
	mustMkdir(t, root, 0o755)
	dir := filepath.Join(root, parent)
	mustMkdir(t, dir, 0o755)
	appDir := filepath.Join(dir, app)
	mustMkdir(t, appDir, 0o775)
	mustMkdir(t, filepath.Join(appDir, "genv"), genvMode)
	return root
}

func TestR1OwnerMismatch(t *testing.T) {
	if os.Getenv("GENV_HELPER_AS") == "1" {
		createForeignEntry(t)
		return
	}
	// The predicate VerifyChain uses must reject a different uid. A real
	// second uid is covered when newuidmap can build a user namespace.
	if !componentOwnerOK(uint32(os.Getuid()), uint32(os.Getuid())) {
		t.Fatal("same uid should pass")
	}
	if componentOwnerOK(uint32(os.Getuid()), uint32(os.Getuid())+1) {
		t.Fatal("different uid should fail")
	}
	if os.Getenv("GENV_HELPER_NS") == "1" {
		testForeignOwnerLayout(t)
		return
	}
	if _, err := exec.LookPath("newuidmap"); err != nil {
		t.Log("newuidmap not available; foreign-owner layout skipped")
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestR1OwnerMismatch$", "-test.v")
	cmd.Env = append(os.Environ(), "GENV_HELPER_NS=1")
	// The wrapper maps uids then re-execs. See runInUserNamespace.
	out, err := runInUserNamespace(t, cmd)
	if strings.Contains(string(out), "--- SKIP") {
		t.Logf("foreign-owner layout skipped:\n%s", out)
	}
	if err != nil {
		t.Fatalf("namespace owner test: %v\n%s", err, out)
	}
}

func TestR7AtomicWrite(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	dir := t.TempDir()
	mustMkdir(t, dir, 0o755)
	d, err := OpenDir(dir, ".", Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	want := Want{UID: uid, GID: gid, Mode: 0o644, Kind: KindFile, ExactMode: true, ExactGID: true}

	for _, step := range []string{"open", "chown", "chmod", "write", "fsync", "rename", "dirsync"} {
		t.Run(step, func(t *testing.T) {
			target := "t-" + step
			mustWrite(t, filepath.Join(dir, target), []byte("old"), 0o644)
			before, _ := os.ReadFile(filepath.Join(dir, target))
			restore := setFault(&Fault{FailAt: step, OnCall: 1})
			_, err := d.WriteFileAtomic(target, []byte("new-bytes"), want)
			restore()
			if err == nil {
				t.Fatal("expected fault")
			}
			after, _ := os.ReadFile(filepath.Join(dir, target))
			intact := bytes.Equal(before, after)
			fresh := bytes.Equal(after, []byte("new-bytes"))
			// A fault before rename leaves the old bytes. A fault after a
			// successful rename leaves the complete new bytes. Never a mix.
			if step == "dirsync" {
				if !intact && !fresh {
					t.Fatalf("partial target at dirsync: %q", after)
				}
			} else if !intact {
				t.Fatalf("target changed at %s: %q", step, after)
			}
			left, _ := filepath.Glob(filepath.Join(dir, ".*tmp*"))
			if len(left) != 0 {
				t.Fatalf("temp left behind: %v", left)
			}
		})
	}

	// Non-regular targets are refused and untouched.
	for _, kind := range []string{"dir", "fifo", "symlink", "socket"} {
		t.Run(kind, func(t *testing.T) {
			name := "nr-" + kind
			path := filepath.Join(dir, name)
			switch kind {
			case "dir":
				mustMkdir(t, path, 0o755)
			case "fifo":
				if err := unix.Mkfifo(path, 0o644); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				mustWrite(t, filepath.Join(dir, "sym-target-"+kind), []byte("keep"), 0o644)
				if err := os.Symlink("sym-target-"+kind, path); err != nil {
					t.Fatal(err)
				}
			case "socket":
				if err := listenUnix(path); err != nil {
					t.Fatal(err)
				}
			}
			_, err := d.WriteFileAtomic(name, []byte("nope"), want)
			if err == nil {
				t.Fatal("expected refusal")
			}
			st, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "dir" && !st.IsDir() {
				t.Fatal("directory was replaced")
			}
			if kind == "symlink" && st.Mode()&os.ModeSymlink == 0 {
				t.Fatal("symlink was replaced")
			}
			if kind == "fifo" && st.Mode()&os.ModeNamedPipe == 0 {
				t.Fatal("fifo was replaced")
			}
			if kind == "socket" && st.Mode()&os.ModeSocket == 0 {
				t.Fatal("socket was replaced")
			}
		})
	}
}

func TestR14HostileSource(t *testing.T) {
	dir := t.TempDir()
	// Symlink.
	secret := filepath.Join(dir, "secret")
	mustWrite(t, secret, []byte("root-only"), 0o600)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSourceFile(link, MaxSourceBytes); err == nil {
		t.Fatal("symlink source was read")
	}
	// A directory symlink owned by this user must not redirect the read.
	secretDir := filepath.Join(dir, "secret-dir")
	mustMkdir(t, secretDir, 0o755)
	mustWrite(t, filepath.Join(secretDir, "shadow"), []byte("SECRET-BYTES"), 0o644)
	jump := filepath.Join(dir, "jump")
	if err := os.Symlink(secretDir, jump); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSourceFile(filepath.Join(jump, "shadow"), MaxSourceBytes)
	if err == nil || bytes.Contains(got, []byte("SECRET-BYTES")) {
		t.Fatalf("intermediate symlink was followed: %q %v", got, err)
	}
	// Directory.
	if _, err := ReadSourceFile(dir, MaxSourceBytes); err == nil {
		t.Fatal("directory source was read")
	}
	// FIFO must not block.
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := ReadSourceFile(fifo, MaxSourceBytes); err == nil {
		t.Fatal("fifo source was read")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("fifo read exceeded 5s")
	}
	// Device.
	start = time.Now()
	if _, err := ReadSourceFile("/dev/zero", MaxSourceBytes); err == nil {
		t.Fatal("/dev/zero was read")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("/dev/zero exceeded 5s")
	}
	// 10 MiB file.
	big := filepath.Join(dir, "big")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(10 << 20); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := ReadSourceFile(big, MaxSourceBytes); err == nil {
		t.Fatal("10 MiB file was accepted")
	}
	// Grows during the read.
	grow := filepath.Join(dir, "grow")
	gf, err := os.Create(grow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gf.Write(bytes.Repeat([]byte("a"), 1024)); err != nil {
		t.Fatal(err)
	}
	_ = gf.Close()
	sourceReadHook = func() {
		f, oerr := os.OpenFile(grow, os.O_WRONLY|os.O_APPEND, 0)
		if oerr != nil {
			return
		}
		_, _ = f.Write(bytes.Repeat([]byte("b"), int(MaxSourceBytes)))
		_ = f.Close()
	}
	t.Cleanup(func() { sourceReadHook = nil })
	if _, err := ReadSourceFile(grow, MaxSourceBytes); err == nil {
		t.Fatal("growing file was accepted")
	}
}

func TestR15Lock(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	dir := t.TempDir()
	mustMkdir(t, dir, 0o755)
	d, err := OpenDir(dir, ".", Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	// Planted non-regular and foreign-looking locks are refused.
	if err := os.Symlink("elsewhere", filepath.Join(dir, "sym.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(d, "sym.lock", uid); err == nil {
		t.Fatal("symlink lock was acquired")
	}
	if err := unix.Mkfifo(filepath.Join(dir, "fifo.lock"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(d, "fifo.lock", uid); err == nil {
		t.Fatal("fifo lock was acquired")
	}
	k, err := AcquireLock(d, "install.lock", uid)
	if err != nil {
		t.Fatal(err)
	}
	_, err = AcquireLock(d, "install.lock", uid)
	if !errors.Is(err, ErrLockHeld) {
		t.Fatalf("second lock = %v, want ErrLockHeld", err)
	}
	// Swap the directory entry while the lock is held.
	if err := os.Rename(filepath.Join(dir, "install.lock"), filepath.Join(dir, "install.lock.bak")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "install.lock"), []byte("other"), 0o600)
	if err := k.Release(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "install.lock")); err != nil {
		t.Fatal("swapped lock inode was removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "install.lock.bak")); err != nil {
		t.Fatal("original lock inode should still exist under the new name")
	}
}

func TestR15LockFIFOSwap(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	dir := t.TempDir()
	mustMkdir(t, dir, 0o755)
	d, err := OpenDir(dir, ".", Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	swapped := filepath.Join(dir, "swap.lock")
	mustWrite(t, swapped, []byte("lock"), 0o600)
	beforeLockOpen = func() {
		_ = os.Remove(swapped)
		_ = unix.Mkfifo(swapped, 0o644)
	}
	t.Cleanup(func() { beforeLockOpen = nil })
	done := make(chan error, 1)
	go func() {
		_, err := AcquireLock(d, "swap.lock", uid)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("swapped FIFO lock was acquired")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AcquireLock blocked on a swapped FIFO")
	}
}

func TestR15LockNameMatchesInode(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	dir := t.TempDir()
	mustMkdir(t, dir, 0o755)
	d, err := OpenDir(dir, ".", Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	path := filepath.Join(dir, "held.lock")
	mustWrite(t, path, []byte("lock"), 0o600)
	beforeFlock = func() { _ = os.Remove(path) }
	t.Cleanup(func() { beforeFlock = nil })
	if _, err := AcquireLock(d, "held.lock", uid); err == nil {
		t.Fatal("caller held a lock whose name was removed")
	}
	beforeFlock = nil
	k, err := AcquireLock(d, "held.lock", uid)
	if err != nil {
		t.Fatalf("fresh lock: %v", err)
	}
	_ = k.Release(true)
}

func TestR15LockReplacedInode(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	dir := t.TempDir()
	mustMkdir(t, dir, 0o755)
	d, err := OpenDir(dir, ".", Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	path := filepath.Join(dir, "held.lock")
	mustWrite(t, path, []byte("first"), 0o600)
	beforeFlock = func() {
		_ = os.Remove(path)
		mustWrite(t, path, []byte("second"), 0o600)
	}
	t.Cleanup(func() { beforeFlock = nil })
	if _, err := AcquireLock(d, "held.lock", uid); err == nil {
		t.Fatal("caller locked a replaced inode")
	}
}

func TestR15LockSymlinkSwap(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	dir := t.TempDir()
	mustMkdir(t, dir, 0o755)
	d, err := OpenDir(dir, ".", Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	path := filepath.Join(dir, "swap.lock")
	target := filepath.Join(dir, "target.lock")
	mustWrite(t, path, []byte("lock"), 0o600)
	mustWrite(t, target, []byte("other"), 0o600)
	beforeLockOpen = func() {
		_ = os.Remove(path)
		_ = os.Symlink("target.lock", path)
	}
	t.Cleanup(func() { beforeLockOpen = nil })
	if _, err := AcquireLock(d, "swap.lock", uid); err == nil {
		t.Fatal("lock open followed a swapped symlink")
	}
}

func TestOpenRegularRefusesSpecial(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "f")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := RequireRegular(f); err == nil {
		t.Fatal("fifo fd accepted")
	}
	df, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = df.Close() }()
	if err := RequireRegular(df); err == nil {
		t.Fatal("directory fd accepted")
	}
	dev, err := os.Open("/dev/null")
	if err != nil {
		t.Skip(err)
	}
	defer func() { _ = dev.Close() }()
	if err := RequireRegular(dev); err == nil {
		t.Fatal("device fd accepted")
	}
	exe, err := OpenRunningExecutable()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = exe.Close() }()
	if err := RequireRegular(exe); err != nil {
		t.Fatal(err)
	}
}

func TestWriteHashBeforeRename(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	dir := t.TempDir()
	mustMkdir(t, dir, 0o755)
	d, err := OpenDir(dir, ".", Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: false})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	want := Want{UID: uid, GID: gid, Mode: 0o644, Kind: KindFile, ExactMode: true, ExactGID: true}
	sum := sha256.Sum256([]byte("abcdef"))
	good := hex.EncodeToString(sum[:])
	res, err := d.WriteStreamAtomic("blob", bytes.NewReader([]byte("abcdef")), want, good)
	if err != nil {
		t.Fatal(err)
	}
	if res.SHA256 != good || res.Created != true {
		t.Fatalf("result %+v", res)
	}
	bad := sha256.Sum256([]byte("zzzzzz"))
	if _, err := d.WriteStreamAtomic("blob2", bytes.NewReader([]byte("abcdef")), want, hex.EncodeToString(bad[:])); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("mismatch err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "blob2")); !os.IsNotExist(err) {
		t.Fatal("hash mismatch renamed the file")
	}
}

func TestR17Recheck(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	dir := t.TempDir()
	mustMkdir(t, dir, 0o755)
	d, err := OpenDir(dir, ".", Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: false})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	want := Want{UID: uid, GID: gid, Mode: 0o644, Kind: KindFile, ExactMode: true, ExactGID: true}
	restore := setFault(&Fault{AfterRename: func(dirfd int, name string) {
		_ = unix.Fchmodat(dirfd, name, 0o666, 0)
	}})
	_, err = d.WriteFileAtomic("mod", []byte("abc"), want)
	restore()
	if err == nil {
		t.Fatal("mode change after rename was accepted")
	}
	restore = setFault(&Fault{AlterCheck: func(c Check) Check {
		c.UID = c.UID + 1
		return c
	}})
	_, err = d.WriteFileAtomic("own", []byte("abc"), want)
	restore()
	if err == nil {
		t.Fatal("owner change after rename was accepted")
	}
	restore = setFault(&Fault{AfterRename: func(dirfd int, name string) {
		_ = unix.Unlinkat(dirfd, name, 0)
		fd, oerr := unix.Openat(dirfd, name, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
		if oerr == nil {
			_, _ = unix.Write(fd, []byte("swapped"))
			_ = unix.Close(fd)
		}
	}})
	_, err = d.WriteFileAtomic("ino", []byte("abc"), want)
	restore()
	if err == nil {
		t.Fatal("inode swap after rename was accepted")
	}
}

func mustMkdir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(path, mode); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	mustChmod(t, path, mode)
}

func mustMkdirAll(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	stop := path
	for {
		parent := filepath.Dir(stop)
		if parent == stop {
			break
		}
		if st, err := os.Stat(parent); err == nil && st.IsDir() {
			stop = parent
			break
		}
		stop = parent
	}
	if err := os.MkdirAll(path, mode); err != nil {
		t.Fatal(err)
	}
	for p := path; p != stop && p != filepath.Dir(p); p = filepath.Dir(p) {
		mustChmod(t, p, mode)
	}
}

func mustWrite(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	mustChmod(t, path, mode)
}

func mustChmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	// unix.Chmod takes the raw permission word. os.Chmod drops setuid,
	// setgid and sticky unless they are the os.Mode* bits.
	if err := unix.Chmod(path, uint32(mode)); err != nil {
		t.Fatal(err)
	}
}

func sanitize(s string) string {
	out := []rune{}
	for _, r := range s {
		if r == ' ' {
			out = append(out, '-')
			continue
		}
		out = append(out, r)
	}
	return string(out)
}

func listenUnix(path string) error {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	return unix.Bind(fd, &unix.SockaddrUnix{Name: path})
}
