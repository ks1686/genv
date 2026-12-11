//go:build unix

package securefs

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestWriteAPICoverage(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	root := t.TempDir()
	mustMkdir(t, root, 0o755)
	dirWant := Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: true, ExactGID: true}
	d, created, err := EnsureDir(root, "sub", dirWant)
	if err != nil || !created {
		t.Fatalf("create dir %v created %v", err, created)
	}
	t.Cleanup(func() { _ = d.Close() })
	fileWant := Want{UID: uid, GID: gid, Mode: 0o644, Kind: KindFile, ExactMode: true, ExactGID: true}
	if _, err := d.WriteFileAtomic("a", []byte("hi"), fileWant); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFileVerifiedFrom(root, "sub/a", fileWant, 100)
	if err != nil || string(got) != "hi" {
		t.Fatalf("read %q %v", got, err)
	}
	exe, err := OpenRunningExecutable()
	if err != nil {
		t.Fatal(err)
	}
	_ = exe.Close()
	nofollow, err := OpenNoFollow(filepath.Join(root, "sub", "a"))
	if err != nil {
		t.Fatal(err)
	}
	_ = nofollow.Close()
	if _, err := ReadFileVerified("/no/such-genv-path", fileWant, 10); err == nil {
		t.Fatal("host path was accepted")
	}
	again, created, err := EnsureDir(root, "sub", dirWant)
	if err != nil || created {
		t.Fatalf("existing dir %v created %v", err, created)
	}
	_ = again.Close()
	names, err := d.Names()
	if err != nil || len(names) == 0 {
		t.Fatalf("names %v %v", names, err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", ".a.tmp-zz"), []byte("t"), 0o644); err != nil {
		t.Fatal(err)
	}
	names, err = d.Names()
	if err != nil {
		t.Fatal(err)
	}
	n, err := d.SweepTemps("a")
	if err != nil || n != 1 {
		t.Fatalf("sweep %d %v names %v", n, err, names)
	}
	if err := os.Symlink("a", filepath.Join(root, "sub", "link")); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("link"); err == nil {
		t.Fatal("symlink remove succeeded")
	}
	if err := d.Remove("a"); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("missing"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "sub", "link")); err != nil {
		t.Fatal(err)
	}
	parent, err := OpenDir(root, ".", Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = parent.Close() }()
	if err := parent.RemoveEmptyChild("sub"); err != nil {
		t.Fatal(err)
	}
	if err := parent.RemoveIfEmpty(); err == nil {
		t.Fatal("removed a directory that still has a parent outside the fixture")
	}
}

func TestAppendFile(t *testing.T) {
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	root := t.TempDir()
	mustMkdir(t, root, 0o755)
	d, _, err := EnsureDir(root, "log", Want{UID: uid, GID: gid, Mode: 0o755, Kind: KindDir, ExactMode: true, ExactGID: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.AppendFile("../x", []byte("a\n"), uid, gid); err == nil {
		t.Fatal("slash name accepted")
	}
	if err := d.AppendFile("audit.jsonl", []byte("one\n"), uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := d.AppendFile("audit.jsonl", []byte("two\n"), uid, gid); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "log", "audit.jsonl"))
	if err != nil || string(got) != "one\ntwo\n" {
		t.Fatalf("got %q %v", got, err)
	}
	st, err := os.Stat(filepath.Join(root, "log", "audit.jsonl"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", st, err)
	}
	// Existing 0644 file is tightened to 0600 on append.
	loose := filepath.Join(root, "log", "loose.jsonl")
	if err := os.WriteFile(loose, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.AppendFile("loose.jsonl", []byte("y\n"), uid, gid); err != nil {
		t.Fatal(err)
	}
	st, err = os.Stat(loose)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("tightened mode %v %v", st, err)
	}
	if err := d.AppendFile("loose.jsonl", []byte("z\n"), uid, gid+1); err == nil {
		t.Fatal("wrong gid accepted")
	}
}

func TestLogDirRelaxModes(t *testing.T) {
	st := unix.Stat_t{Uid: 0, Gid: 0, Mode: unix.S_IFDIR | 0o755}
	relax, ok, err := logDirRelax("darwin", "log", []string{"var"}, &st)
	if err != nil || !ok || relax.group {
		t.Fatalf("755 %+v ok %v err %v", relax, ok, err)
	}
	relax, ok, err = logDirRelax("darwin", "log", []string{"private", "var"}, &st)
	if err != nil || !ok {
		t.Fatalf("private/var/log %+v ok %v err %v", relax, ok, err)
	}
	_, ok, err = logDirRelax("linux", "log", []string{"opt", "var"}, &st)
	if ok || err != nil {
		t.Fatalf("opt/var/log must not relax ok %v err %v", ok, err)
	}
	st.Mode = unix.S_IFDIR | 0o700
	_, ok, err = logDirRelax("linux", "log", []string{"var"}, &st)
	if err == nil || !ok {
		t.Fatalf("bad mode ok %v err %v", ok, err)
	}
	_, ok, err = logDirRelax("windows", "log", []string{"var"}, &st)
	if ok || err != nil {
		t.Fatalf("windows %+v %v", ok, err)
	}
}
