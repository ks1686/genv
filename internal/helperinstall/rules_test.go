//go:build unix

package helperinstall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "unsafe"

	"github.com/ks1686/genv/internal/helperpolicy"
	"github.com/ks1686/genv/internal/securefs"
	"golang.org/x/sys/unix"
)

//go:linkname setSecurefsFault github.com/ks1686/genv/internal/securefs.setFault
func setSecurefsFault(f *securefs.Fault) func()

// R2, R4, R6, R8, R9, R10, R11, R12, R16, R17. R1 mode checks that go through
// install are here too. securefs covers the path walker itself.

func TestR12UnitAndPlistGolden(t *testing.T) {
	unitGolden, err := os.ReadFile("testdata/genv-updates-helper.service")
	if err != nil {
		t.Fatal(err)
	}
	plistGolden, err := os.ReadFile("testdata/genv.updates-helper.plist")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(RenderSystemdService(), unitGolden) {
		t.Fatalf("unit bytes:\n%s", RenderSystemdService())
	}
	if !bytes.Equal(RenderLaunchdPlist(), plistGolden) {
		t.Fatalf("plist bytes:\n%s", RenderLaunchdPlist())
	}
	if err := xml.Unmarshal(plistGolden, new(plistDoc)); err != nil {
		t.Fatal(err)
	}
	if !plistDisabled(plistGolden) {
		t.Fatal("decoded plist Disabled is not true")
	}
}

func TestR2ConfirmAndSourceWarning(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	if ok, code := DecideConfirm(ConfirmInput{PolicyPin: sum, BinaryPin: sum, PolicySum: sum, BinarySum: sum}); !ok || code != 0 {
		t.Fatalf("pins ok=%v code=%d", ok, code)
	}
	if ok, code := DecideConfirm(ConfirmInput{PolicyPin: "00", BinaryPin: sum, PolicySum: sum, BinarySum: sum}); ok || code != 3 {
		t.Fatalf("mismatch ok=%v code=%d", ok, code)
	}
	if ok, code := DecideConfirm(ConfirmInput{PolicyPin: sum, PolicySum: sum, BinarySum: sum}); ok || code != 1 {
		t.Fatalf("one pin ok=%v code=%d", ok, code)
	}
	if ok, code := DecideConfirm(ConfirmInput{}); ok || code != 1 {
		t.Fatalf("no pin ok=%v code=%d", ok, code)
	}
	if ok, code := DecideConfirm(ConfirmInput{Interactive: true, Answer: "n"}); ok || code != 0 {
		t.Fatalf("no ok=%v code=%d", ok, code)
	}
	if ok, code := DecideConfirm(ConfirmInput{Interactive: true, EOF: true}); ok || code != 4 {
		t.Fatalf("eof ok=%v code=%d", ok, code)
	}
	if ok, code := DecideConfirm(ConfirmInput{Interactive: true, Answer: "y"}); !ok || code != 0 {
		t.Fatalf("yes ok=%v code=%d", ok, code)
	}

	uid := uint32(os.Getuid())
	if got := SourceBinaryWarning("linux", "/bin/genv", 1, 1, 0o666, uid); got != "" {
		t.Fatalf("linux warning %q", got)
	}
	if got := SourceBinaryWarning("darwin", "/bin/genv", uid, 0, 0o755, uid); got != "" {
		t.Fatalf("darwin owner warning %q", got)
	}
	if got := SourceBinaryWarning("darwin", "/bin/genv", 0, 0, 0o755, uid); got != "" {
		t.Fatalf("darwin root warning %q", got)
	}
	for _, mode := range []os.FileMode{0o775, 0o777} {
		if got := SourceBinaryWarning("darwin", "/bin/genv", uid, 20, mode, uid); got == "" {
			t.Fatalf("mode %o should warn", mode)
		}
	}
	if got := SourceBinaryWarning("darwin", "/bin/genv", uid+1, 0, 0o755, uid); !strings.Contains(got, "writable") {
		t.Fatalf("third owner warning %q", got)
	}
}

func TestR2ReviewedBytesAndInPlace(t *testing.T) {
	env := newEnv(t)
	body := env.policyBody()
	path := filepath.Join(env.root, "src.json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	pin := hex.EncodeToString(sum[:])
	binSum := sha256.Sum256(env.exeBytes)
	env.cfg.PolicyPath = path
	env.cfg.PolicyPin = pin
	env.cfg.BinaryPin = hex.EncodeToString(binSum[:])
	beforeCopy = func() {
		_ = os.WriteFile(path, []byte(`{"swapped":true}`), 0o644)
	}
	t.Cleanup(func() { beforeCopy = nil })
	code, rep := RunInstall(context.Background(), env.cfg)
	if code != 0 {
		t.Fatalf("swap path install code %d %+v", code, rep)
	}
	got, err := os.ReadFile(env.l.Path(env.l.PolicyDir, env.l.PolicyFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("installed policy changed: %s", got)
	}
	installed, err := os.ReadFile(env.l.Path(env.l.BinaryDir, env.l.BinaryFile))
	if err != nil {
		t.Fatal(err)
	}
	isum := sha256.Sum256(installed)
	if hex.EncodeToString(isum[:]) != hex.EncodeToString(binSum[:]) {
		t.Fatal("installed binary hash != printed hash")
	}

	env2 := newEnv(t)
	path2 := filepath.Join(env2.root, "src.json")
	if err := os.WriteFile(path2, env2.policyBody(), 0o644); err != nil {
		t.Fatal(err)
	}
	psum := sha256.Sum256(env2.policyBody())
	bsum := sha256.Sum256(env2.exeBytes)
	env2.cfg.PolicyPath = path2
	env2.cfg.PolicyPin = hex.EncodeToString(psum[:])
	env2.cfg.BinaryPin = hex.EncodeToString(bsum[:])
	beforeCopy = func() {
		if _, err := env2.exe.WriteAt(bytes.Repeat([]byte("Z"), len(env2.exeBytes)), 0); err != nil {
			t.Errorf("rewrite: %v", err)
		}
	}
	code, _ = RunInstall(context.Background(), env2.cfg)
	beforeCopy = nil
	if code != 3 {
		t.Fatalf("in-place rewrite code %d, want 3", code)
	}
	if _, err := os.Stat(env2.l.Path(env2.l.BinaryDir, env2.l.BinaryFile)); !os.IsNotExist(err) {
		t.Fatal("binary installed after hash mismatch")
	}
	if _, err := os.Stat(env2.l.Path(env2.l.PolicyDir, env2.l.PolicyFile)); !os.IsNotExist(err) {
		t.Fatal("policy installed after hash mismatch")
	}
}

func TestR2SpecialBinaryRefused(t *testing.T) {
	env := newEnv(t)
	fifo := filepath.Join(env.root, "fifo")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(fifo, os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	env.cfg.OpenExe = func() (*os.File, error) { return f, nil }
	env.cfg.PolicyPath = env.writePolicy()
	env.cfg.PolicyPin = env.policySum()
	env.cfg.BinaryPin = strings.Repeat("ab", 32)
	code, _ := RunInstall(context.Background(), env.cfg)
	if code == 0 {
		t.Fatal("fifo source installed")
	}
}

func TestR4RejectionWritesNothing(t *testing.T) {
	env := newEnv(t)
	bad := filepath.Join(env.root, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"reboot":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	before := tree(t, env.root)
	env.cfg.PolicyPath = bad
	env.cfg.Interactive = true
	env.cfg.Stdin = strings.NewReader("y\n")
	env.cfg.PolicyPin = ""
	env.cfg.BinaryPin = ""
	var errBuf bytes.Buffer
	env.cfg.Stderr = &errBuf
	if code, _ := RunInstall(context.Background(), env.cfg); code != 3 {
		t.Fatalf("install code %d", code)
	}
	if !strings.Contains(errBuf.String(), "reboot") {
		t.Fatalf("validation issue was not reported: %s", errBuf.String())
	}
	if _, err := os.Stat(env.l.Path(env.l.PolicyDir, env.l.PolicyFile)); !os.IsNotExist(err) {
		t.Fatal("invalid policy was installed")
	}
	if code, _ := RunPolicyCheck(context.Background(), env.cfg); code != 3 {
		t.Fatalf("check code %d", code)
	}
	// Place the bad policy where status reads it, with safe ownership.
	dest := env.l.Path(env.l.PolicyDir, env.l.PolicyFile)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	unixChmodTree(t, env.root)
	if err := os.WriteFile(dest, []byte(`{"reboot":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	st, code := RunStatus(context.Background(), env.cfg)
	if code != 3 {
		t.Fatalf("status code %d state %s issues %+v", code, st.State, st.PolicyIssues)
	}
	_ = before
}

func TestR4SystemDisabledOnAllPaths(t *testing.T) {
	env := newEnv(t)
	body := env.policyBody() // system key absent
	path := env.writePolicy()
	env.cfg.PolicyPath = path
	var buf bytes.Buffer
	env.cfg.Stdout = &buf
	if code, _ := RunPolicyCheck(context.Background(), env.cfg); code != 0 {
		t.Fatalf("check %d %s", code, buf.String())
	}
	if !strings.Contains(buf.String(), "system: disabled") || !strings.Contains(buf.String(), `"enabled":false`) && !strings.Contains(buf.String(), `"enabled": false`) {
		t.Fatalf("check output:\n%s", buf.String())
	}
	env.cfg.PolicyPin = sha(body)
	env.cfg.BinaryPin = sha(env.exeBytes)
	if code, _ := RunInstall(context.Background(), env.cfg); code != 0 {
		t.Fatal(code)
	}
	st, code := RunStatus(context.Background(), env.cfg)
	if code != 0 || st.Policy == nil || st.Policy.System.Enabled {
		t.Fatalf("status code %d policy %+v", code, st.Policy)
	}
}

func TestR6RuntimeDir(t *testing.T) {
	env := newEnv(t)
	env.installOK(t)
	if _, err := os.Stat(env.l.Path(env.l.RuntimeDir, "")); !os.IsNotExist(err) {
		t.Fatal("install created the runtime dir")
	}
	// Unrelated file survives.
	rt := env.l.Path(env.l.RuntimeDir, "")
	if err := os.MkdirAll(rt, 0o755); err != nil {
		t.Fatal(err)
	}
	unixChmodTree(t, env.root)
	other := filepath.Join(rt, "other")
	if err := os.WriteFile(other, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{ServeLockName, UpdateLockName} {
		if err := os.WriteFile(filepath.Join(rt, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	code, rep := RunUninstall(context.Background(), env.cfg, false)
	if code != 0 {
		t.Fatalf("uninstall %d %+v", code, rep)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("unrelated runtime file was removed")
	}
	if left, _ := os.ReadDir(rt); len(left) != 1 {
		t.Fatalf("lock files left behind: %v", left)
	}
	env2 := newEnv(t)
	env2.installOK(t)
	// A short runtime path stays under Darwin's 104-byte sun_path limit
	// when the test root is /var/folders/...
	env2.l.RuntimeDir = "/s"
	env2.l.SocketName = "k"
	env2.cfg.Layout = env2.l
	rt = env2.l.Path(env2.l.RuntimeDir, "")
	if err := os.MkdirAll(rt, 0o755); err != nil {
		t.Fatal(err)
	}
	unixChmodTree(t, env2.root)
	sock := filepath.Join(rt, env2.l.SocketName)
	if err := listenUnix(sock); err != nil {
		t.Fatal(err)
	}
	if code, _ := RunUninstall(context.Background(), env2.cfg, false); code != 0 {
		t.Fatalf("socket uninstall %d", code)
	}
	if _, err := os.Stat(rt); !os.IsNotExist(err) {
		t.Fatal("runtime dir with only our socket survived")
	}
}

func TestR8IdempotentAndDowngrade(t *testing.T) {
	env := newEnv(t)
	env.installOK(t)
	old := time.Now().Add(-3 * time.Hour)
	_ = filepath.Walk(env.root, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			_ = os.Chtimes(path, old, old)
		}
		return nil
	})
	env.fake.Calls = nil
	code, rep := env.installOKResult(t)
	if code != 0 {
		t.Fatal(code)
	}
	for _, s := range rep.Steps {
		if s.Action != ActionUnchanged {
			t.Fatalf("step %+v", s)
		}
	}
	for _, c := range env.fake.Calls {
		if strings.Contains(c, "daemon-reload") || c == "reload" {
			t.Fatalf("reload on unchanged install: %v", env.fake.Calls)
		}
	}
	_ = filepath.Walk(env.root, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && info.ModTime().After(old.Add(time.Minute)) {
			t.Errorf("mtime changed: %s", path)
		}
		return nil
	})

	readVersion = func(b []byte) string {
		if bytes.Contains(b, []byte("NEWER")) {
			return "2.0.0"
		}
		return "1.0.0"
	}
	t.Cleanup(func() { readVersion = embeddedVersion })
	env3 := newEnv(t)
	env3.exeBytes = []byte("NEWER-binary-contents")
	env3.reopen(t)
	env3.cfg.RunningVersion = "2.0.0"
	env3.installOK(t)
	env4src := []byte("older-binary")
	env3.exeBytes = env4src
	env3.reopen(t)
	env3.cfg.RunningVersion = "1.0.0"
	st, _ := RunStatus(context.Background(), env3.cfg)
	if st.BinaryMatchesRunning {
		t.Fatal("status says binary matches")
	}
	if st.VersionRelation != "downgrade" {
		t.Fatalf("relation %q", st.VersionRelation)
	}
	env3.cfg.BinaryPin = sha(env4src)
	var out bytes.Buffer
	env3.cfg.Stdout = &out
	code, rep = RunInstall(context.Background(), env3.cfg)
	if code != 0 {
		t.Fatalf("downgrade install %d %+v", code, rep)
	}
	blob := out.String() + rep.WarningsText() + rep.DetailText()
	if !strings.Contains(blob, "downgrade") {
		t.Fatalf("report missing downgrade: %+v\n%s", rep, out.String())
	}
	if !strings.Contains(out.String(), "warning: downgrade") {
		t.Fatalf("downgrade was not printed before the result:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "replace ") {
		t.Fatalf("replaced file was not listed:\n%s", out.String())
	}
	if versionRelation("devel", "1.0.0") != "differs" {
		t.Fatal("dev build should differ, not downgrade")
	}
}

func TestUninstallAbortsWhenSupervisorFails(t *testing.T) {
	env := newEnv(t)
	env.installOK(t)
	before := tree(t, env.root)
	env.fake.DeactivateErr = errors.New("systemctl timed out")
	if code, _ := RunUninstall(context.Background(), env.cfg, false); code == 0 {
		t.Fatal("uninstall succeeded after a supervisor error")
	}
	if tree(t, env.root) != before {
		t.Fatal("supervisor error deleted files")
	}
	env.fake.DeactivateErr = nil
	env.fake.InspectErr = errors.New("systemctl is-active failed")
	if code, _ := RunUninstall(context.Background(), env.cfg, false); code == 0 {
		t.Fatal("uninstall succeeded when inspect failed")
	}
	if tree(t, env.root) != before {
		t.Fatal("inspect error deleted files")
	}
}

func TestUninstallMissingBinaryDir(t *testing.T) {
	env := newEnv(t)
	if err := os.RemoveAll(filepath.Join(env.root, "usr")); err != nil {
		t.Fatal(err)
	}
	if code, _ := RunUninstall(context.Background(), env.cfg, false); code != 0 {
		t.Fatalf("missing binary dir uninstall = %d", code)
	}
}

func TestSweepTempsLeavesForeign(t *testing.T) {
	env := newEnv(t)
	env.installOK(t)
	foreign := filepath.Join(env.l.Path(env.l.UnitDir, ""), ".other.tmp-abc")
	if err := os.WriteFile(foreign, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _ := RunUninstall(context.Background(), env.cfg, false); code != 0 {
		t.Fatalf("uninstall = %d", code)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatal("foreign temp was removed")
	}
}

func TestR9Uninstall(t *testing.T) {
	env := newEnv(t)
	env.cfg.PolicyPath = env.writePolicy()
	pristine := tree(t, env.root)
	env.installOK(t)
	code, rep := RunUninstall(context.Background(), env.cfg, false)
	if code != 0 {
		t.Fatalf("uninstall %d %+v", code, rep)
	}
	if got := tree(t, env.root); got != pristine {
		t.Fatalf("tree differs\n got %s\nwant %s", got, pristine)
	}
	env.installOK(t)
	logPath := env.l.Path(filepath.Dir(env.l.AuditLog), filepath.Base(env.l.AuditLog))
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	unixChmodTree(t, env.root)
	payload := []byte("audit-line\n")
	if err := os.WriteFile(logPath, payload, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(logPath, 0o640); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	env.cfg.Stdout = &buf
	if code, _ := RunUninstall(context.Background(), env.cfg, false); code != 0 {
		t.Fatal(code)
	}
	got, err := os.ReadFile(logPath)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("audit log %q %v", got, err)
	}
	if !strings.Contains(buf.String(), "audit log kept:") || !strings.Contains(buf.String(), "updates-helper.jsonl") {
		t.Fatalf("message %s", buf.String())
	}
	side := filepath.Join(filepath.Dir(logPath), "other.log")
	if err := os.WriteFile(side, []byte("side"), 0o644); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if code, _ := RunUninstall(context.Background(), env.cfg, true); code != 0 {
		t.Fatal(code)
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatal("purge left the audit log")
	}
	if _, err := os.Stat(side); err != nil {
		t.Fatal("purge removed an unrelated file")
	}

	env5 := newEnv(t)
	env5.installOK(t)
	env5.fake.Active = true
	before := tree(t, env5.root)
	if code, _ := RunUninstall(context.Background(), env5.cfg, false); code == 0 {
		t.Fatal("active service uninstall succeeded")
	}
	if tree(t, env5.root) != before {
		t.Fatal("active uninstall deleted files")
	}

	env6 := newEnv(t)
	env6.installOK(t)
	unit := env6.l.Path(env6.l.UnitDir, env6.l.UnitFile)
	if err := os.WriteFile(unit, []byte("not our unit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(unit, 0o644); err != nil {
		t.Fatal(err)
	}
	pol := env6.l.Path(env6.l.PolicyDir, env6.l.PolicyFile)
	if err := os.WriteFile(pol, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	alike := filepath.Join(env6.l.Path(env6.l.BinaryDir, ""), "genv-updates-helper.old")
	if err := os.WriteFile(alike, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	env6.cfg.Stdout = &buf
	if code, rep := RunUninstall(context.Background(), env6.cfg, false); code != 0 {
		t.Fatalf("identity uninstall %d %+v", code, rep)
	}
	if _, err := os.Stat(unit); err != nil {
		t.Fatal("foreign unit removed")
	}
	if _, err := os.Stat(pol); err != nil {
		t.Fatal("invalid policy removed")
	}
	if _, err := os.Stat(alike); err != nil {
		t.Fatal("name-alike removed")
	}
	if !strings.Contains(buf.String(), "kept:") {
		t.Fatalf("kept list missing: %s", buf.String())
	}

	env7 := newEnv(t)
	libexec := filepath.Join(env7.root, "usr", "local", "libexec")
	if err := os.MkdirAll(libexec, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(libexec, 0o755); err != nil {
		t.Fatal(err)
	}
	env7.installOK(t)
	if code, _ := RunUninstall(context.Background(), env7.cfg, false); code != 0 {
		t.Fatal("pre-existing libexec uninstall failed")
	}
	if _, err := os.Stat(libexec); err != nil {
		t.Fatal("pre-existing /usr/local/libexec was removed")
	}
}

func usePresentedOwner(t *testing.T, uid, gid uint32, foreignSymlink string) {
	t.Helper()
	origL, origF := securefsLstatAt, securefsFstatFD
	t.Cleanup(func() { securefsLstatAt, securefsFstatFD = origL, origF })
	securefsLstatAt = func(dirfd int, name string, st *unix.Stat_t) error {
		if err := origL(dirfd, name, st); err != nil {
			return err
		}
		st.Uid = uid
		st.Gid = gid
		if foreignSymlink != "" && name == foreignSymlink {
			st.Uid = uid + 1
		}
		return nil
	}
	securefsFstatFD = func(fd int, st *unix.Stat_t) error {
		if err := origF(fd, st); err != nil {
			return err
		}
		st.Uid = uid
		st.Gid = gid
		return nil
	}
}

func silverblueLocal(t *testing.T, env *envFixture) {
	t.Helper()
	local := filepath.Join(env.root, "usr", "local")
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(env.root, "var", "usrlocal")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(filepath.Join(env.root, "var"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../var/usrlocal", local); err != nil {
		t.Fatal(err)
	}
}

func TestUninstallFollowsTrustedLocalSymlink(t *testing.T) {
	env := newEnv(t)
	silverblueLocal(t, env)
	usePresentedOwner(t, 0, 0, "")
	env.cfg.TrustedUID = 0
	env.cfg.TrustedGID = 0
	env.cfg.PolicyPath = env.writePolicy()
	pristine := tree(t, env.root)
	env.installOK(t)
	var out bytes.Buffer
	env.cfg.Stdout = &out
	env.cfg.Stderr = &bytes.Buffer{}
	if code, rep := RunUninstall(context.Background(), env.cfg, false); code != 0 {
		t.Fatalf("uninstall %d %+v", code, rep)
	}
	if got := tree(t, env.root); got != pristine {
		t.Fatalf("tree differs\n got %s\nwant %s", got, pristine)
	}
	out.Reset()
	if code, _ := RunUninstall(context.Background(), env.cfg, false); code != 0 || !strings.Contains(out.String(), "nothing to remove") {
		t.Fatalf("second uninstall = %d %q", code, out.String())
	}
}

func TestUninstallRefusesForeignLocalSymlink(t *testing.T) {
	env := newEnv(t)
	silverblueLocal(t, env)
	usePresentedOwner(t, 0, 0, "local")
	env.cfg.TrustedUID = 0
	env.cfg.TrustedGID = 0
	target := filepath.Join(env.root, "var", "usrlocal", "libexec")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(target, "genv-updates-helper")
	if err := os.WriteFile(bin, []byte("helper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	var errBuf bytes.Buffer
	env.cfg.Stderr = &errBuf
	if code, _ := RunUninstall(context.Background(), env.cfg, false); code == 0 || !strings.Contains(errBuf.String(), "symlink owner") {
		t.Fatalf("foreign symlink uninstall = %d %q", code, errBuf.String())
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatal("foreign symlink uninstall removed the binary")
	}
}

func TestLinuxMissingLockDirLeavesArtifacts(t *testing.T) {
	env := newEnv(t)
	env.cfg.PolicyPath = env.writePolicy()
	env.installOK(t)
	if err := os.RemoveAll(filepath.Join(env.root, "run")); err != nil {
		t.Fatal(err)
	}
	before := tree(t, env.root)
	var out bytes.Buffer
	env.cfg.Stdout = &out
	if code, _ := RunUninstall(context.Background(), env.cfg, false); code != 0 || !strings.Contains(out.String(), "nothing to remove") {
		t.Fatalf("missing /run uninstall = %d %q", code, out.String())
	}
	if got := tree(t, env.root); got != before {
		t.Fatalf("missing /run uninstall changed the tree\n got %s\nwant %s", got, before)
	}
	if _, err := os.Stat(env.l.Path(env.l.BinaryDir, env.l.BinaryFile)); err != nil {
		t.Fatal("linux binary was removed while /run was absent")
	}
}

func TestUninstallKeepsForeignManifestDir(t *testing.T) {
	env := newEnv(t)
	planted := filepath.Join(env.root, "opt", "planted")
	if err := os.MkdirAll(planted, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(env.root, "opt"), planted, filepath.Join(env.root, "etc", "genv")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := unix.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	manifest := filepath.Join(env.root, "etc", "genv", "created-dirs")
	if err := os.WriteFile(manifest, []byte("/opt/planted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _ := RunUninstall(context.Background(), env.cfg, false); code != 0 {
		t.Fatal("uninstall of a foreign manifest failed")
	}
	if _, err := os.Stat(planted); err != nil {
		t.Fatal("uninstall removed a directory named only by a foreign manifest")
	}
}

func TestR10NoSudo(t *testing.T) {
	root := filepath.Join("..", "..")
	_ = root
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_test.go") || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		b, err := os.ReadFile(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(bytes.ToLower(b), []byte("sudo")) {
			t.Fatalf("%s mentions sudo", e.Name())
		}
	}
}

func TestR11SupervisorHygiene(t *testing.T) {
	dir := t.TempDir()
	unixChmodTree(t, dir)
	binDir := filepath.Join(dir, "usr", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "run", "systemd", "system"), 0o755); err != nil {
		t.Fatal(err)
	}
	unixChmodTree(t, dir)
	log := filepath.Join(dir, "calls")
	envLog := filepath.Join(dir, "env")
	target := filepath.Join(binDir, "systemctl")
	buildStub(t, target, log, envLog, false)
	shimDir := filepath.Join(dir, "shim")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	shimLog := filepath.Join(dir, "shimlog")
	shim := "#!/bin/sh\necho shim >> '" + shimLog + "'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(shimDir, "systemctl"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+":"+os.Getenv("PATH"))
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	t.Setenv("DYLD_INSERT_LIBRARIES", "/tmp/evil.dylib")
	t.Setenv("HOME", "/tmp/home")
	t.Setenv("LANG", "en_US.UTF-8")
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	sup := NewExecSupervisor("linux", dir, uid, gid, 2*time.Second, "genv-updates-helper.service")
	if err := sup.ReloadUnits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(shimLog); err == nil {
		t.Fatal("hostile PATH shim ran")
	}
	calls, _ := os.ReadFile(log)
	if !bytes.Contains(calls, []byte("daemon-reload")) {
		t.Fatalf("calls %s", calls)
	}
	envb, _ := os.ReadFile(envLog)
	lines := nonEmpty(string(envb))
	if len(lines) != 1 || lines[0] != "PATH=/usr/sbin:/usr/bin:/sbin:/bin" {
		t.Fatalf("child env:\n%s", envb)
	}

	// Group-writable candidate is refused.
	if err := unix.Chmod(target, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := sup.ReloadUnits(context.Background()); err == nil {
		t.Fatal("group-writable systemctl ran")
	}
	if err := unix.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	buildStub(t, target, log, envLog, true)
	slow := NewExecSupervisor("linux", dir, uid, gid, 200*time.Millisecond, "genv-updates-helper.service")
	err := slow.ReloadUnits(context.Background())
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("hung shim err %v", err)
	}
}

func TestR15LockRefusalAndRace(t *testing.T) {
	env := newEnv(t)
	lock := env.l.Path(filepath.Dir(env.l.LockFile), filepath.Base(env.l.LockFile))
	if err := os.Symlink("nope", lock); err != nil {
		t.Fatal(err)
	}
	env.cfg.PolicyPath = env.writePolicy()
	env.cfg.PolicyPin = env.policySum()
	env.cfg.BinaryPin = sha(env.exeBytes)
	if code, _ := RunInstall(context.Background(), env.cfg); code == 0 {
		t.Fatal("symlink lock installed")
	}
	_ = os.Remove(lock)
	if err := unix.Mkfifo(lock, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _ := RunInstall(context.Background(), env.cfg); code == 0 {
		t.Fatal("fifo lock installed")
	}
	_ = os.Remove(lock)

	env2 := newEnv(t)
	env2.cfg.PolicyPath = env2.writePolicy()
	env2.cfg.PolicyPin = env2.policySum()
	env2.cfg.BinaryPin = sha(env2.exeBytes)
	hold := make(chan struct{})
	started := make(chan struct{})
	afterLock = func() {
		close(started)
		<-hold
	}
	errCh := make(chan int, 1)
	cfg2 := env2.cfg
	go func() {
		code, _ := RunInstall(context.Background(), cfg2)
		errCh <- code
	}()
	<-started
	code, _ := RunInstall(context.Background(), env2.cfg)
	if code != 4 {
		t.Fatalf("second install %d, want 4", code)
	}
	close(hold)
	afterLock = nil
	if got := <-errCh; got != 0 {
		t.Fatalf("first install %d", got)
	}
}

func TestR16Inert(t *testing.T) {
	env := newEnv(t)
	env.installOK(t)
	for _, c := range env.fake.Calls {
		for _, bad := range []string{"enable", "bootstrap", "load", "start"} {
			if c == bad || strings.HasPrefix(c, bad+" ") {
				t.Fatalf("call %q", c)
			}
		}
	}
	_ = filepath.Walk(env.root, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode()&os.ModeSymlink != 0 && strings.Contains(path, ".wants") {
			t.Errorf("wants symlink %s", path)
		}
		return nil
	})
	plist := RenderLaunchdPlist()
	if !bytes.Contains(plist, []byte("<key>Disabled</key>\n\t<true/>")) && !bytes.Contains(plist, []byte("<key>Disabled</key><true/>")) {
		if !plistDisabled(plist) {
			t.Fatal("Disabled is not true")
		}
	}
}

func TestR17RecheckFailsInstall(t *testing.T) {
	env := newEnv(t)
	env.cfg.PolicyPath = env.writePolicy()
	env.cfg.PolicyPin = env.policySum()
	env.cfg.BinaryPin = sha(env.exeBytes)
	restore := setSecurefsFault(&securefs.Fault{AfterRename: func(dirfd int, name string) {
		_ = unix.Fchmodat(dirfd, name, 0o666, 0)
	}, OnCall: 1})
	defer restore()
	var buf bytes.Buffer
	env.cfg.Stdout = &buf
	env.cfg.Stderr = &buf
	code, _ := RunInstall(context.Background(), env.cfg)
	if code == 0 {
		t.Fatal("recheck failure returned 0")
	}
	if strings.Contains(buf.String(), "state: inactive") {
		t.Fatalf("claimed inactive:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "binary") && !strings.Contains(strings.ToLower(buf.String()), "re-verify") {
		t.Fatalf("component not named:\n%s", buf.String())
	}
	if _, err := os.Stat(env.l.Path(env.l.BinaryDir, env.l.BinaryFile)); !os.IsNotExist(err) {
		t.Fatal("recheck failure left the created binary")
	}
}

func TestR2InteractivePrompt(t *testing.T) {
	env := newEnv(t)
	env.cfg.PolicyPath = env.writePolicy()
	env.cfg.Interactive = true
	env.cfg.Stdin = strings.NewReader("y\n")
	env.cfg.PolicyPin = ""
	env.cfg.BinaryPin = ""
	code, _ := RunInstall(context.Background(), env.cfg)
	if code != 0 {
		t.Fatalf("tty yes = %d", code)
	}
	if _, err := os.Stat(env.l.Path(env.l.BinaryDir, env.l.BinaryFile)); err != nil {
		t.Fatal(err)
	}

	env2 := newEnv(t)
	env2.cfg.PolicyPath = env2.writePolicy()
	env2.cfg.Interactive = true
	env2.cfg.Stdin = strings.NewReader("n\n")
	code, _ = RunInstall(context.Background(), env2.cfg)
	if code != 0 {
		t.Fatalf("tty no = %d", code)
	}
	if _, err := os.Stat(env2.l.Path(env2.l.BinaryDir, env2.l.BinaryFile)); !os.IsNotExist(err) {
		t.Fatal("decline wrote the binary")
	}

	env3 := newEnv(t)
	env3.cfg.PolicyPath = env3.writePolicy()
	env3.cfg.Interactive = true
	env3.cfg.Stdin = strings.NewReader("")
	code, _ = RunInstall(context.Background(), env3.cfg)
	if code != 4 {
		t.Fatalf("tty eof = %d, want 4", code)
	}
}

func TestInstallRollbackRemovesCreatedBinary(t *testing.T) {
	env := newEnv(t)
	env.cfg.PolicyPath = env.writePolicy()
	env.cfg.PolicyPin = env.policySum()
	env.cfg.BinaryPin = sha(env.exeBytes)
	restore := setSecurefsFault(&securefs.Fault{FailAt: "write", OnCall: 2})
	defer restore()
	code, _ := RunInstall(context.Background(), env.cfg)
	if code == 0 {
		t.Fatal("policy write fault returned 0")
	}
	if _, err := os.Stat(env.l.Path(env.l.BinaryDir, env.l.BinaryFile)); !os.IsNotExist(err) {
		t.Fatal("created binary survived a later failure")
	}
	if _, err := os.Stat(env.l.Path(env.l.PolicyDir, env.l.PolicyFile)); !os.IsNotExist(err) {
		t.Fatal("policy file survived the failed write")
	}
}

func TestR1InstallModes(t *testing.T) {
	for _, umask := range []int{0o002, 0o022, 0o077} {
		t.Run(fmt.Sprintf("%04o", umask), func(t *testing.T) {
			old := unix.Umask(umask)
			defer unix.Umask(old)
			env := newEnv(t)
			env.installOK(t)
			checks := []struct {
				path string
				mode os.FileMode
			}{
				{env.l.Path(env.l.PolicyDir, ""), 0o755},
				{env.l.Path(env.l.PolicyDir, env.l.PolicyFile), 0o644},
				{env.l.Path(env.l.BinaryDir, env.l.BinaryFile), 0o755},
				{env.l.Path(env.l.UnitDir, env.l.UnitFile), 0o644},
				{env.l.Path(filepath.Dir(env.l.LockFile), filepath.Base(env.l.LockFile)), 0o600},
			}
			for _, c := range checks {
				st, err := os.Lstat(c.path)
				if err != nil {
					t.Fatal(err)
				}
				got := st.Mode() & 0o7777
				if got != c.mode {
					t.Fatalf("%s mode %o, want %o", c.path, got, c.mode)
				}
			}
		})
	}
	env := newEnv(t)
	bin := env.l.Path(env.l.BinaryDir, env.l.BinaryFile)
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("suid"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(bin, 0o4755); err != nil {
		t.Fatal(err)
	}
	st, code := RunStatus(context.Background(), env.cfg)
	if code == 0 || st.State != StateInsecure {
		t.Fatalf("status code %d state %s", code, st.State)
	}
	env.cfg.PolicyPath = env.writePolicy()
	env.cfg.PolicyPin = env.policySum()
	env.cfg.BinaryPin = sha(env.exeBytes)
	if code, _ := RunInstall(context.Background(), env.cfg); code == 0 {
		t.Fatal("install replaced a setuid binary")
	}
}

type plistDoc struct {
	Dict plistDict `xml:"dict"`
}

type plistDict struct {
	Keys   []string `xml:"key"`
	Values []string `xml:",any"`
	Trues  []struct {
		XMLName xml.Name
	} `xml:",any"`
}

func plistDisabled(raw []byte) bool {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	prev := ""
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "true" && prev == "Disabled" {
				return true
			}
		case xml.CharData:
			s := strings.TrimSpace(string(t))
			if s != "" {
				prev = s
			}
		}
	}
}

func nonEmpty(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func listenUnix(path string) error {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	return unix.Bind(fd, &unix.SockaddrUnix{Name: path})
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func tree(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || path == root {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		fmt.Fprintf(&b, "%s %s\n", rel, info.Mode().String())
		return nil
	})
	return b.String()
}

func unixChmodTree(t *testing.T, root string) {
	t.Helper()
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			_ = unix.Chmod(path, 0o755)
		}
		return nil
	})
}

type fakeSup struct {
	Calls         []string
	Active        bool
	DeactivateErr error
	InspectErr    error
}

func (f *fakeSup) Kind() string                    { return "systemd" }
func (f *fakeSup) Available(context.Context) error { return nil }
func (f *fakeSup) Inspect(context.Context) (SupervisorState, error) {
	f.Calls = append(f.Calls, "inspect")
	if f.InspectErr != nil {
		return SupervisorState{}, f.InspectErr
	}
	return SupervisorState{Active: f.Active}, nil
}
func (f *fakeSup) ReloadUnits(context.Context) error {
	f.Calls = append(f.Calls, "daemon-reload")
	return nil
}
func (f *fakeSup) DeactivateAndForget(context.Context) error {
	f.Calls = append(f.Calls, "disable --now", "reset-failed")
	return f.DeactivateErr
}
func (f *fakeSup) Enable(context.Context) error {
	f.Calls = append(f.Calls, "enable --now")
	f.Active = true
	return nil
}
func (f *fakeSup) Disable(context.Context) error {
	f.Calls = append(f.Calls, "disable --now")
	f.Active = false
	return nil
}

type envFixture struct {
	root     string
	l        Layout
	cfg      RunConfig
	fake     *fakeSup
	exe      *os.File
	exeBytes []byte
	uid, gid uint32
}

func newEnv(t *testing.T) *envFixture {
	t.Helper()
	root := t.TempDir()
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	l, err := LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	l.Root = root
	for _, p := range []string{"/etc", "/usr", "/usr/local", "/etc/systemd/system", "/run", "/var/log"} {
		if err := os.MkdirAll(filepath.Join(root, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	unixChmodTree(t, root)
	body := []byte("helper-binary-v1")
	f, err := os.CreateTemp(root, "exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(body); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	fake := &fakeSup{}
	e := &envFixture{root: root, l: l, fake: fake, exe: f, exeBytes: body, uid: uid, gid: gid}
	e.cfg = RunConfig{
		Layout:         l,
		Host:           testHost(uid),
		Supervisor:     fake,
		EUID:           0,
		InvokingUID:    uid,
		TrustedUID:     uid,
		TrustedGID:     gid,
		GOOS:           "linux",
		RunningVersion: "1.2.3",
		Stdin:          strings.NewReader(""),
		Stdout:         &bytes.Buffer{},
		Stderr:         &bytes.Buffer{},
		OpenExe: func() (*os.File, error) {
			if _, err := f.Seek(0, 0); err != nil {
				return nil, err
			}
			return f, nil
		},
	}
	t.Cleanup(func() { _ = f.Close() })
	return e
}

func (e *envFixture) reopen(t *testing.T) {
	t.Helper()
	_ = e.exe.Close()
	f, err := os.Create(e.exe.Name())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(e.exeBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	e.exe = f
	e.cfg.OpenExe = func() (*os.File, error) {
		if _, err := f.Seek(0, 0); err != nil {
			return nil, err
		}
		return f, nil
	}
}

func (e *envFixture) policyBody() []byte {
	return []byte(fmt.Sprintf(`{
	  "schemaVersion": "1",
	  "caller": {"uid": %d, "user": "tester"},
	  "tracked": {"enabled": true, "managers": ["pacman"], "packages": ["nginx"]},
	  "restart": {"mode": "none"}
	}`, e.uid))
}

func (e *envFixture) writePolicy() string {
	path := filepath.Join(e.root, "policy.json")
	_ = os.WriteFile(path, e.policyBody(), 0o644)
	return path
}

func (e *envFixture) policySum() string { return sha(e.policyBody()) }

func (e *envFixture) installOK(t *testing.T) {
	t.Helper()
	code, rep := e.installOKResult(t)
	if code != 0 {
		t.Fatalf("install %d %+v", code, rep)
	}
}

func (e *envFixture) installOKResult(t *testing.T) (int, Report) {
	t.Helper()
	if e.cfg.PolicyPath == "" {
		e.cfg.PolicyPath = e.writePolicy()
	}
	e.cfg.PolicyPin = e.policySum()
	e.cfg.BinaryPin = sha(e.exeBytes)
	return RunInstall(context.Background(), e.cfg)
}

func testHost(uid uint32) helperpolicy.Host {
	return helperpolicy.Host{
		OS:           "linux",
		MinCallerUID: uid,
		LookupUser: func(name string) (uint32, error) {
			if name == "tester" {
				return uid, nil
			}
			return 0, errors.New("not found")
		},
		LookupUID: func(id uint32) (string, error) {
			if id == uid {
				return "tester", nil
			}
			return "", errors.New("not found")
		},
		LoadLocation: time.LoadLocation,
	}
}

func buildStub(t *testing.T, dest, logPath, envPath string, hang bool) {
	t.Helper()
	dir := t.TempDir()
	src := `package main
import ("fmt"; "os"; "strings"; "time")
func main() {
	if ` + fmt.Sprintf("%t", hang) + ` {
		time.Sleep(30 * time.Second)
	}
	f, err := os.OpenFile(` + fmt.Sprintf("%q", logPath) + `, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
		f.Close()
	}
	ef, err := os.Create(` + fmt.Sprintf("%q", envPath) + `)
	if err == nil {
		for _, e := range os.Environ() {
			fmt.Fprintln(ef, e)
		}
		ef.Close()
	}
	_ = err
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", dest, "main.go")
	cmd.Dir = dir
	env := make([]string, 0, len(os.Environ())+1)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "LD_") || strings.HasPrefix(e, "DYLD_") {
			continue
		}
		env = append(env, e)
	}
	cmd.Env = append(env, "GO111MODULE=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build stub: %v\n%s", err, out)
	}
	if err := unix.Chmod(dest, 0o755); err != nil {
		t.Fatal(err)
	}
}
