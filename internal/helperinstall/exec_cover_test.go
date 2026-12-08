//go:build unix

package helperinstall

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestExecSupervisorBranches(t *testing.T) {
	dir := t.TempDir()
	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())
	for _, p := range []string{"usr/bin", "bin", "run/systemd/system"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	unixChmodTree(t, dir)
	mode := filepath.Join(dir, "mode")
	if err := os.WriteFile(mode, []byte("active\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(dir, "usr/bin/systemctl")
	buildModeStub(t, stub, mode)
	for _, name := range []string{"bin/systemctl", "bin/launchctl"} {
		dst := filepath.Join(dir, name)
		in, err := os.ReadFile(stub)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, in, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := unix.Chmod(dst, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	sup := NewExecSupervisor("linux", dir, uid, gid, time.Second, "genv-updates-helper.service").(*execSupervisor)
	if sup.Kind() != "systemd" {
		t.Fatal(sup.Kind())
	}
	if err := sup.Available(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := sup.Inspect(ctx)
	if err != nil || !st.Active || !st.Enabled || !st.Loaded {
		t.Fatalf("active inspect %+v %v", st, err)
	}
	if err := sup.DeactivateAndForget(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mode, []byte("down\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err = sup.Inspect(ctx)
	if err != nil || st.Active || st.Enabled {
		t.Fatalf("down inspect %+v %v", st, err)
	}
	if err := os.WriteFile(mode, []byte("bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sup.Inspect(ctx); err == nil {
		t.Fatal("bad inspect succeeded")
	}
	if err := os.Remove(filepath.Join(dir, "run/systemd/system")); err != nil {
		t.Fatal(err)
	}
	if err := sup.Available(ctx); err == nil {
		t.Fatal("available without systemd")
	}

	if err := os.WriteFile(mode, []byte("running\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	launch := NewExecSupervisor("darwin", dir, uid, gid, time.Second, "genv.updates-helper").(*execSupervisor)
	if launch.Kind() != "launchd" {
		t.Fatal(launch.Kind())
	}
	if err := launch.Available(ctx); err != nil {
		t.Fatal(err)
	}
	st, err = launch.Inspect(ctx)
	if err != nil || !st.Active {
		t.Fatalf("launch inspect %+v %v", st, err)
	}
	if err := launch.ReloadUnits(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mode, []byte("missing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := launch.DeactivateAndForget(ctx); err != nil {
		t.Fatal(err)
	}
	st, err = launch.Inspect(ctx)
	if err != nil || st.Active || st.Loaded {
		t.Fatalf("missing launch %+v %v", st, err)
	}

	blank := NewExecSupervisor("linux", "", uid, gid, 0, "x").(*execSupervisor)
	if blank.root != "/" || blank.timeout != supervisorTimeout {
		t.Fatalf("defaults %+v", blank)
	}
	_ = blank.Available(ctx)
}

func TestLayoutAndVersionHelpers(t *testing.T) {
	if _, err := LayoutFor("windows"); err == nil {
		t.Fatal("windows layout accepted")
	}
	l, err := LayoutFor("darwin")
	if err != nil {
		t.Fatal(err)
	}
	if l.Path("/Library/LaunchDaemons", "genv.updates-helper.plist") == "" {
		t.Fatal("empty path")
	}
	l.Root = "/"
	if l.fsRoot() != "/" || l.rel("/etc/genv") != "/etc/genv" {
		t.Fatalf("root slash %+v", l)
	}
	if ldflagVersion("-X main.version='1.2.3' -s") != "1.2.3" {
		t.Fatal(ldflagVersion("-X main.version='1.2.3' -s"))
	}
	if ldflagVersion("none") != "" {
		t.Fatal("ldflag")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	_ = embeddedVersion(b)
	if versionRelation("1", "1.2") != "upgrade" {
		t.Fatal(versionRelation("1", "1.2"))
	}
}

func buildModeStub(t *testing.T, dest, modePath string) {
	t.Helper()
	dir := t.TempDir()
	src := `package main
import ("fmt"; "os"; "strings")
func main() {
	b, _ := os.ReadFile(` + fmtQuote(modePath) + `)
	mode := strings.TrimSpace(string(b))
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch mode {
	case "active":
		switch cmd {
		case "is-enabled":
			fmt.Println("enabled")
		case "is-active":
			fmt.Println("active")
		case "print":
			fmt.Println("state = running")
		case "bootout":
			fmt.Println("not found")
			os.Exit(1)
		}
	case "down":
		switch cmd {
		case "is-enabled":
			fmt.Println("disabled")
			os.Exit(1)
		case "is-active":
			fmt.Println("inactive")
			os.Exit(3)
		}
	case "bad":
		fmt.Println("boom")
		os.Exit(2)
	case "running":
		fmt.Println("state = running")
	case "missing":
		fmt.Println("not found")
		os.Exit(1)
	default:
		os.Exit(2)
	}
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
		t.Fatalf("build mode stub: %v\n%s", err, out)
	}
	if err := unix.Chmod(dest, 0o755); err != nil {
		t.Fatal(err)
	}
}

func fmtQuote(s string) string {
	return "`" + s + "`"
}
