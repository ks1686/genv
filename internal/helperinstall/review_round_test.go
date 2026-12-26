//go:build unix

package helperinstall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

//go:linkname securefsVerifyGOOS github.com/ks1686/genv/internal/securefs.verifyGOOS
var securefsVerifyGOOS string

//go:linkname securefsLstatAt github.com/ks1686/genv/internal/securefs.lstatAt
var securefsLstatAt func(dirfd int, name string, st *unix.Stat_t) error

//go:linkname securefsFstatFD github.com/ks1686/genv/internal/securefs.fstatFD
var securefsFstatFD func(fd int, st *unix.Stat_t) error

func TestM4UninstallUsesExitStatus(t *testing.T) {
	dir := t.TempDir()
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	for _, p := range []string{"usr/bin", "bin"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	unixChmodTree(t, dir)
	mode := filepath.Join(dir, "mode")
	stub := filepath.Join(dir, "usr/bin/systemctl")
	buildExitStub(t, stub, mode)
	for _, name := range []string{"bin/systemctl", "bin/launchctl"} {
		b, err := os.ReadFile(stub)
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(dir, name)
		if err := os.WriteFile(dst, b, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := unix.Chmod(dst, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()

	if err := os.WriteFile(mode, []byte("old-systemd\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sys := NewExecSupervisor("linux", dir, uid, gid, time.Second, "genv-updates-helper.service").(*execSupervisor)
	if err := sys.DeactivateAndForget(ctx); err != nil {
		t.Fatalf("missing unit: %v", err)
	}

	if err := os.WriteFile(mode, []byte("launchd-missing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	launch := NewExecSupervisor("darwin", dir, uid, gid, time.Second, "genv.updates-helper").(*execSupervisor)
	if err := launch.DeactivateAndForget(ctx); err != nil {
		t.Fatalf("unloaded job: %v", err)
	}
}

func TestR16DarwinLaunchctlVerbs(t *testing.T) {
	dir := t.TempDir()
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	for _, p := range []string{"bin", "Library/LaunchDaemons", "Library/PrivilegedHelperTools", "Library/Application Support", "usr/local", "var/log"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	unixChmodTree(t, dir)
	// Verb coverage, not the Darwin directory exceptions. Generic rules on a real Mac too.
	origOS := securefsVerifyGOOS
	t.Cleanup(func() { securefsVerifyGOOS = origOS })
	securefsVerifyGOOS = "linux"
	logPath := filepath.Join(dir, "calls")
	// print exits 0 so uninstall goes on to bootout. The body is not "running".
	src := `package main
import ("fmt"; "os"; "strings")
func main() {
	f, _ := os.OpenFile(` + "`" + logPath + "`" + `, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if f != nil {
		fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
		f.Close()
	}
	if len(os.Args) > 1 && os.Args[1] == "print" {
		fmt.Println("state = not running")
	}
}
`
	buildGoStub(t, filepath.Join(dir, "bin", "launchctl"), src)
	layout, err := LayoutFor("darwin")
	if err != nil {
		t.Fatal(err)
	}
	layout.Root = dir
	body := []byte(`{"schemaVersion":"1","caller":{"uid":501,"user":"karim"},"tracked":{"enabled":false},"restart":{"mode":"none"}}`)
	policy := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(policy, body, 0o644); err != nil {
		t.Fatal(err)
	}
	exe, err := os.CreateTemp(dir, "exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exe.Write([]byte("helper-binary")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exe.Close() })
	sum := sha256.Sum256(body)
	bsum := sha256.Sum256([]byte("helper-binary"))
	cfg := RunConfig{
		Layout:     layout,
		Host:       stockHost(),
		Supervisor: NewExecSupervisor("darwin", dir, uid, gid, 2*time.Second, layout.Label),
		EUID:       0, TrustedUID: uid, TrustedGID: gid, GOOS: "darwin",
		PolicyPath: policy,
		PolicyPin:  hex.EncodeToString(sum[:]),
		BinaryPin:  hex.EncodeToString(bsum[:]),
		OpenExe: func() (*os.File, error) {
			_, err := exe.Seek(0, 0)
			return exe, err
		},
	}
	if code, rep := RunInstall(context.Background(), cfg); code != 0 {
		t.Fatalf("install %d %+v", code, rep)
	}
	if _, scode := RunStatus(context.Background(), cfg); scode != 0 && scode != 4 {
		t.Fatalf("status %d", scode)
	}
	if code, rep := RunUninstall(context.Background(), cfg, false); code != 0 {
		t.Fatalf("uninstall %d %+v", code, rep)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	sawPrint, sawBootout, sawDisable := false, false, false
	for _, line := range strings.Split(string(logged), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "print":
			sawPrint = true
		case "bootout":
			sawBootout = true
		case "disable":
			sawDisable = true
		case "bootstrap", "load", "enable", "kickstart", "start":
			t.Fatalf("launchctl %s in %q", fields[0], line)
		default:
			t.Fatalf("unexpected launchctl verb %q", fields[0])
		}
	}
	if !sawPrint || !sawBootout || !sawDisable {
		t.Fatalf("missing print, bootout, or disable:\n%s", logged)
	}
}

func TestDarwinDeclineLeavesTree(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"Library/LaunchDaemons", "Library/PrivilegedHelperTools", "Library/Application Support", "usr/local"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	unixChmodTree(t, dir)
	origOS := securefsVerifyGOOS
	t.Cleanup(func() { securefsVerifyGOOS = origOS })
	securefsVerifyGOOS = "linux"
	layout, err := LayoutFor("darwin")
	if err != nil {
		t.Fatal(err)
	}
	layout.Root = dir
	body := []byte(`{"schemaVersion":"1","caller":{"uid":501,"user":"karim"},"tracked":{"enabled":false},"restart":{"mode":"none"}}`)
	policy := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(policy, body, 0o644); err != nil {
		t.Fatal(err)
	}
	exe, err := os.CreateTemp(dir, "exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exe.Write([]byte("helper-binary")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exe.Close() })
	before := tree(t, dir)
	uid := uint32(os.Getuid())
	cfg := RunConfig{
		Layout: layout, Host: stockHost(), Supervisor: stockMacSup{},
		EUID: 0, TrustedUID: uid, TrustedGID: uint32(os.Getgid()), GOOS: "darwin",
		Interactive: true, Stdin: strings.NewReader("n\n"),
		PolicyPath: policy,
		OpenExe: func() (*os.File, error) {
			_, err := exe.Seek(0, 0)
			return exe, err
		},
	}
	if code, _ := RunInstall(context.Background(), cfg); code != 0 {
		t.Fatalf("decline = %d", code)
	}
	if got := tree(t, dir); got != before {
		t.Fatalf("decline changed the tree\n got %s\nwant %s", got, before)
	}
	if _, err := os.Stat(layout.Path(layout.PolicyDir, "")); !os.IsNotExist(err) {
		t.Fatal("declined install left the genv directory")
	}
}

func TestR16ExecCallLog(t *testing.T) {
	dir := t.TempDir()
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	for _, p := range []string{"usr/bin", "bin", "run/systemd/system", "etc", "usr/local", "etc/systemd/system", "var/log"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	unixChmodTree(t, dir)
	logPath := filepath.Join(dir, "calls")
	stub := filepath.Join(dir, "usr/bin/systemctl")
	buildArgStub(t, stub, logPath)
	b, err := os.ReadFile(stub)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin/launchctl"), b, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(filepath.Join(dir, "bin/launchctl"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := newEnv(t)
	env.l.Root = dir
	env.cfg.Layout = env.l
	env.cfg.Supervisor = NewExecSupervisor("linux", dir, uid, gid, 2*time.Second, env.l.Label)
	env.installOK(t)
	if code, _ := RunUninstall(context.Background(), env.cfg, false); code != 0 {
		t.Fatalf("uninstall %d", code)
	}
	logged, _ := os.ReadFile(logPath)
	for _, line := range strings.Split(string(logged), "\n") {
		for _, field := range strings.Fields(line) {
			switch field {
			case "enable", "bootstrap", "load", "start":
				t.Fatalf("supervisor ran %q in %q", field, line)
			}
		}
	}
}

func buildExitStub(t *testing.T, dest, modePath string) {
	t.Helper()
	src := `package main
import ("fmt"; "os"; "strings")
func main() {
	b, _ := os.ReadFile(` + "`" + modePath + "`" + `)
	mode := strings.TrimSpace(string(b))
	cmd := ""
	if len(os.Args) > 1 { cmd = os.Args[1] }
	switch mode {
	case "old-systemd":
		if cmd == "cat" || cmd == "disable" {
			fmt.Println("Failed to disable unit: Unit file genv-updates-helper.service does not exist.")
			os.Exit(1)
		}
	case "launchd-missing":
		if cmd == "print" {
			os.Exit(1)
		}
		if cmd == "bootout" {
			fmt.Println("Boot-out failed: 113: Could not find specified service")
			os.Exit(113)
		}
	}
}
`
	buildGoStub(t, dest, src)
}

func buildArgStub(t *testing.T, dest, logPath string) {
	t.Helper()
	src := `package main
import ("fmt"; "os"; "strings")
func main() {
	f, _ := os.OpenFile(` + "`" + logPath + "`" + `, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if f != nil {
		fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
		f.Close()
	}
	if len(os.Args) > 1 && os.Args[1] == "cat" {
		os.Exit(1)
	}
}
`
	buildGoStub(t, dest, src)
}

func useStockMacSeam(t *testing.T) {
	t.Helper()
	origOS, origL, origF := securefsVerifyGOOS, securefsLstatAt, securefsFstatFD
	t.Cleanup(func() {
		securefsVerifyGOOS, securefsLstatAt, securefsFstatFD = origOS, origL, origF
	})
	securefsVerifyGOOS = "darwin"
	securefsLstatAt = func(dirfd int, name string, st *unix.Stat_t) error {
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
	securefsFstatFD = func(fd int, st *unix.Stat_t) error {
		if err := origF(fd, st); err != nil {
			return err
		}
		st.Uid = 0
		st.Gid = 0
		return nil
	}
}

func stockMacInstall(t *testing.T, root string) (Layout, RunConfig, string) {
	t.Helper()
	layout, err := LayoutFor("darwin")
	if err != nil {
		t.Fatal(err)
	}
	layout.Root = root
	body := []byte(`{"schemaVersion":"1","caller":{"uid":501,"user":"karim"},"tracked":{"enabled":false},"restart":{"mode":"none"}}`)
	policy := filepath.Join(root, "policy.json")
	if err := os.WriteFile(policy, body, 0o644); err != nil {
		t.Fatal(err)
	}
	exe, err := os.CreateTemp(root, "exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exe.Write([]byte("helper-binary")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exe.Close() })
	sum := sha256.Sum256(body)
	bsum := sha256.Sum256([]byte("helper-binary"))
	cfg := RunConfig{
		Layout:     layout,
		Host:       stockHost(),
		Supervisor: &stockMacSup{},
		EUID:       0,
		TrustedUID: 0,
		TrustedGID: 0,
		GOOS:       "darwin",
		PolicyPath: policy,
		PolicyPin:  hex.EncodeToString(sum[:]),
		BinaryPin:  hex.EncodeToString(bsum[:]),
		Stdout:     &bytes.Buffer{},
		Stderr:     &bytes.Buffer{},
		OpenExe: func() (*os.File, error) {
			_, err := exe.Seek(0, 0)
			return exe, err
		},
	}
	pristine := tree(t, root)
	if code, rep := RunInstall(context.Background(), cfg); code != 0 {
		t.Fatalf("install %d %+v", code, rep)
	}
	return layout, cfg, pristine
}

func TestDarwinUninstallAfterPolicyDirRemoved(t *testing.T) {
	root := stockMacTree(t, 0o755)
	useStockMacSeam(t)
	layout, cfg, pristine := stockMacInstall(t, root)
	genvDir := layout.Path(layout.PolicyDir, "")
	if err := os.RemoveAll(genvDir); err != nil {
		t.Fatal(err)
	}
	bin := layout.Path(layout.BinaryDir, layout.BinaryFile)
	plist := layout.Path(layout.UnitDir, layout.UnitFile)
	if _, err := os.Stat(bin); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(plist); err != nil {
		t.Fatal(err)
	}
	if code, rep := RunUninstall(context.Background(), cfg, false); code != 0 {
		t.Fatalf("uninstall %d %+v", code, rep)
	}
	if _, err := os.Stat(bin); !os.IsNotExist(err) {
		t.Fatal("binary still installed")
	}
	if _, err := os.Stat(plist); !os.IsNotExist(err) {
		t.Fatal("plist still installed")
	}
	if got := tree(t, root); got != pristine {
		t.Fatalf("partial uninstall left the tree different\n got %s\nwant %s", got, pristine)
	}
}

func TestStockMacOSInstallStatusUninstall(t *testing.T) {
	for _, toolsMode := range []uint32{0o755, 0o1755} {
		t.Run(modeName(toolsMode), func(t *testing.T) {
			root := stockMacTree(t, toolsMode)
			useStockMacSeam(t)
			layout, err := LayoutFor("darwin")
			if err != nil {
				t.Fatal(err)
			}
			layout.Root = root
			body := []byte(`{"schemaVersion":"1","caller":{"uid":501,"user":"karim"},"tracked":{"enabled":false},"restart":{"mode":"none"}}`)
			policy := filepath.Join(root, "policy.json")
			if err := os.WriteFile(policy, body, 0o644); err != nil {
				t.Fatal(err)
			}
			exe, err := os.CreateTemp(root, "exe")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := exe.Write([]byte("helper-binary")); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = exe.Close() })
			sum := sha256.Sum256(body)
			bsum := sha256.Sum256([]byte("helper-binary"))
			var errBuf, outBuf bytes.Buffer
			cfg := RunConfig{
				Layout:     layout,
				Host:       stockHost(),
				Supervisor: &stockMacSup{},
				EUID:       0,
				TrustedUID: 0,
				TrustedGID: 0,
				GOOS:       "darwin",
				PolicyPath: policy,
				PolicyPin:  hex.EncodeToString(sum[:]),
				BinaryPin:  hex.EncodeToString(bsum[:]),
				Stdout:     &outBuf,
				Stderr:     &errBuf,
				OpenExe: func() (*os.File, error) {
					_, err := exe.Seek(0, 0)
					return exe, err
				},
			}
			pristine := tree(t, root)
			if code, _ := RunUninstall(context.Background(), cfg, false); code != 0 || !strings.Contains(outBuf.String(), "nothing to remove") {
				t.Fatalf("pristine uninstall = %d\nout %q\nerr %q", code, outBuf.String(), errBuf.String())
			}
			if got := tree(t, root); got != pristine {
				t.Fatalf("pristine uninstall changed the tree\n got %s\nwant %s", got, pristine)
			}
			outBuf.Reset()
			code, rep := RunInstall(context.Background(), cfg)
			if code != 0 {
				t.Fatalf("install %d %+v\n%s", code, rep, errBuf.String())
			}
			if _, err := os.Stat(filepath.Join(root, "var", "run", "genv-updates-helper.lock")); !os.IsNotExist(err) {
				t.Fatal("lock was created under the group-writable run directory")
			}
			if _, err := os.Stat(layout.Path(filepath.Dir(layout.LockFile), filepath.Base(layout.LockFile))); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(layout.Path(layout.RuntimeDir, "")); !os.IsNotExist(err) {
				t.Fatal("install created the runtime dir")
			}
			st, scode := RunStatus(context.Background(), cfg)
			if scode != 0 || st.State != StateInactive {
				t.Fatalf("status %d %s %+v", scode, st.State, st.Components)
			}
			outBuf.Reset()
			if code, rep := RunUninstall(context.Background(), cfg, false); code != 0 {
				t.Fatalf("uninstall %d %+v\n%s", code, rep, errBuf.String())
			}
			if got := tree(t, root); got != pristine {
				t.Fatalf("install plus uninstall left the tree different\n got %s\nwant %s", got, pristine)
			}
			outBuf.Reset()
			if code, _ := RunUninstall(context.Background(), cfg, false); code != 0 || !strings.Contains(outBuf.String(), "nothing to remove") {
				t.Fatalf("second uninstall = %d\nout %q\nerr %q", code, outBuf.String(), errBuf.String())
			}
			if got := tree(t, root); got != pristine {
				t.Fatalf("second uninstall changed the tree\n got %s\nwant %s", got, pristine)
			}
			if _, err := os.Stat(filepath.Join(root, "Library", "PrivilegedHelperTools")); err != nil {
				t.Fatal("pre-existing PrivilegedHelperTools was removed")
			}
			if _, err := os.Stat(filepath.Join(root, "usr", "local", "libexec")); !os.IsNotExist(err) {
				t.Fatal("stock macOS tree grew /usr/local/libexec")
			}
		})
	}
}

type stockMacSup struct{}

func (stockMacSup) Kind() string                                     { return "launchd" }
func (stockMacSup) Available(context.Context) error                  { return nil }
func (stockMacSup) Inspect(context.Context) (SupervisorState, error) { return SupervisorState{}, nil }
func (stockMacSup) ReloadUnits(context.Context) error                { return nil }
func (stockMacSup) DeactivateAndForget(context.Context) error        { return nil }
func (stockMacSup) Enable(context.Context) error                     { return nil }
func (stockMacSup) Disable(context.Context) error                    { return nil }

func stockHost() helperpolicy.Host {
	return helperpolicy.Host{
		OS:           "darwin",
		MinCallerUID: 501,
		LookupUser: func(name string) (uint32, error) {
			if name == "karim" {
				return 501, nil
			}
			return 0, os.ErrNotExist
		},
		LookupUID: func(id uint32) (string, error) {
			if id == 501 {
				return "karim", nil
			}
			return "", os.ErrNotExist
		},
		LoadLocation: time.LoadLocation,
	}
}

func stockMacTree(t *testing.T, toolsMode uint32) string {
	t.Helper()
	root := t.TempDir()
	mkdirMode(t, root, 0o755)
	for _, dir := range []string{
		"private", "private/var", "private/etc", "private/var/log",
		"usr", "usr/local", "Library", "Library/LaunchDaemons", "var",
	} {
		mkdirMode(t, filepath.Join(root, dir), 0o755)
	}
	mkdirMode(t, filepath.Join(root, "private", "var", "run"), 0o775)
	mkdirMode(t, filepath.Join(root, "Library", "Application Support"), 0o755)
	mkdirMode(t, filepath.Join(root, "Library", "PrivilegedHelperTools"), toolsMode)
	if err := os.Symlink("private/etc", filepath.Join(root, "etc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../private/var/run", filepath.Join(root, "var", "run")); err != nil {
		t.Fatal(err)
	}
	return root
}

func mkdirMode(t *testing.T, path string, mode uint32) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func modeName(mode uint32) string {
	return strings.TrimPrefix(strings.ToLower(os.FileMode(mode).String()), "d")
}

func buildGoStub(t *testing.T, dest, src string) {
	t.Helper()
	dir := t.TempDir()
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

func TestInstallRefusesRunningHelper(t *testing.T) {
	env := newEnv(t)
	env.installOK(t)
	env.fake.Active = true
	env.reopen(t)
	bin := env.l.Path(env.l.BinaryDir, env.l.BinaryFile)
	if err := os.WriteFile(bin, []byte("the running helper"), 0o755); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	env.cfg.Stderr = &errOut
	code, _ := RunInstall(context.Background(), env.cfg)
	if code == 0 || !strings.Contains(errOut.String(), "disable") {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
	if got, err := os.ReadFile(bin); err != nil || string(got) != "the running helper" {
		t.Fatal("files of a running helper were replaced")
	}
}

// A helper started by hand, or while the prompt is open, is found by its lock.
func TestInstallRefusesHelperWithoutSupervisor(t *testing.T) {
	env := newEnv(t)
	rt := env.l.Abs(env.l.RuntimeDir)
	if err := os.MkdirAll(rt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rt, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := securefs.OpenDir(env.l.fsRoot(), env.l.rel(env.l.RuntimeDir), dirWant(env.cfg.TrustedUID, env.cfg.TrustedGID, true))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	lock, err := securefs.AcquireLock(dir, ServeLockName, env.cfg.TrustedUID)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := RunInstall(context.Background(), env.cfg); code == 0 {
		t.Fatal("installed over a running helper")
	}
	_ = lock.Release(false)
	env.reopen(t)
	env.installOK(t)
}
