//go:build unix

package helperinstall

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Written out, so that a log missing from logFiles fails the tests.
var macLogs = []string{"/var/log/genv/updates-helper.jsonl", "/var/log/genv/updates-helper.stderr.log"}

// What a real Mac showed: the helper ran, so its socket directory and both logs
// exist when it is uninstalled.
func TestDarwinUninstallAfterRunning(t *testing.T) {
	for _, tc := range []struct {
		name   string
		purges []bool
	}{
		{"uninstall, then purge", []bool{false, true}},
		{"purge at once", []bool{true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := stockMacTree(t, 0o755)
			useStockMacSeam(t)
			orig := ownerUID
			ownerUID = func(os.FileInfo) uint32 { return 0 }
			t.Cleanup(func() { ownerUID = orig })
			layout, cfg, pristine := stockMacInstall(t, root)
			if err := os.MkdirAll(layout.Path(layout.RuntimeDir, ""), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(layout.Path(layout.RuntimeDir, ServeLockName), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(layout.Abs(layout.AuditLog)), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, log := range macLogs {
				if err := os.WriteFile(layout.Abs(log), []byte("x\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, purge := range tc.purges {
				var out bytes.Buffer
				cfg.Stdout = &out
				if code, rep := RunUninstall(context.Background(), cfg, purge); code != 0 {
					t.Fatalf("uninstall %d %+v", code, rep)
				}
				if strings.Contains(out.String(), "unrelated") {
					t.Errorf("a file of the helper was called unrelated:\n%s", out.String())
				}
				for _, log := range macLogs {
					if _, err := os.Stat(layout.Abs(log)); os.IsNotExist(err) != purge {
						t.Errorf("purge=%v: %s: %v", purge, log, err)
					}
				}
			}
			// The test made /var/log itself. This fails if it still holds something.
			if err := os.Remove(layout.Abs("/var/log")); err != nil {
				t.Error(err)
			}
			if got := tree(t, root); got != pristine {
				t.Errorf("left behind\n got %s\nwant %s", got, pristine)
			}
		})
	}
}

// A purge after an earlier uninstall: which logs go, and which are not ours.
func TestDarwinPurgeLeftovers(t *testing.T) {
	audit, stderr := macLogs[0], macLogs[1]
	write := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		owner uint32
		setup func(t *testing.T, l Layout)
		kept  []string
		gone  []string
	}{
		{name: "only the error log", gone: []string{stderr},
			setup: func(t *testing.T, l Layout) { write(t, l.Abs(stderr)) }},
		{name: "owned by someone else", owner: 501, kept: macLogs,
			setup: func(t *testing.T, l Layout) { write(t, l.Abs(audit)); write(t, l.Abs(stderr)) }},
		{name: "a log is a link", kept: []string{stderr, "/var/log/target"}, gone: []string{audit},
			setup: func(t *testing.T, l Layout) {
				write(t, l.Abs(audit))
				write(t, l.Abs("/var/log/target"))
				if err := os.Symlink("../target", l.Abs(stderr)); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "the directory is a link", kept: macLogs,
			setup: func(t *testing.T, l Layout) {
				for _, log := range macLogs {
					write(t, filepath.Join(l.Abs("/var/log/archive"), filepath.Base(log)))
				}
				if err := os.Symlink("archive", l.Abs("/var/log/genv")); err != nil {
					t.Fatal(err)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := stockMacTree(t, 0o755)
			useStockMacSeam(t)
			orig := ownerUID
			ownerUID = func(os.FileInfo) uint32 { return tc.owner }
			t.Cleanup(func() { ownerUID = orig })
			layout, cfg, _ := stockMacInstall(t, root)
			if code, rep := RunUninstall(context.Background(), cfg, false); code != 0 {
				t.Fatalf("uninstall %d %+v", code, rep)
			}
			tc.setup(t, layout)
			for range 2 { // a second purge changes nothing
				if code, rep := RunUninstall(context.Background(), cfg, true); code != 0 {
					t.Fatalf("purge %d %+v", code, rep)
				}
				for _, log := range tc.kept {
					if _, err := os.Stat(layout.Abs(log)); err != nil {
						t.Errorf("removed: %v", err)
					}
				}
				for _, log := range tc.gone {
					if _, err := os.Lstat(layout.Abs(log)); !os.IsNotExist(err) {
						t.Errorf("%s is still there: %v", log, err)
					}
				}
			}
		})
	}
}

// removeLog itself refuses a linked directory, should one appear after the check.
func TestRemoveLogRefusesLinkedDirectory(t *testing.T) {
	root := stockMacTree(t, 0o755)
	useStockMacSeam(t)
	l, err := LayoutFor("darwin")
	if err != nil {
		t.Fatal(err)
	}
	l.Root = root
	target := filepath.Join(l.Abs("/var/log/archive"), filepath.Base(l.AuditLog))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("archive", l.Abs("/var/log/genv")); err != nil {
		t.Fatal(err)
	}
	if err := removeLog(l, l.AuditLog, 0, 0); err == nil {
		t.Error("removed a log through a link")
	}
	if _, err := os.Stat(target); err != nil {
		t.Error(err)
	}
}

// A purge that fails at the logs can be repeated.
func TestDarwinPurgeRetry(t *testing.T) {
	root := stockMacTree(t, 0o755)
	useStockMacSeam(t)
	orig := ownerUID
	ownerUID = func(os.FileInfo) uint32 { return 0 }
	t.Cleanup(func() { ownerUID = orig })
	layout, cfg, pristine := stockMacInstall(t, root)
	dir := layout.Abs("/var/log/genv")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, log := range macLogs {
		if err := os.WriteFile(layout.Abs(log), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A directory that others can write to is refused.
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if code, _ := RunUninstall(context.Background(), cfg, true); code == 0 {
		t.Fatal("purged in a directory that anyone can write to")
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, rep := RunUninstall(context.Background(), cfg, true); code != 0 {
		t.Fatalf("second purge %d %+v", code, rep)
	}
	if err := os.Remove(layout.Abs("/var/log")); err != nil {
		t.Error(err)
	}
	if got := tree(t, root); got != pristine {
		t.Errorf("left behind\n got %s\nwant %s", got, pristine)
	}
}

func TestStderrLogMatchesPlist(t *testing.T) {
	l, err := LayoutFor("darwin")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(RenderLaunchdPlist()), "<string>"+l.StderrLog+"</string>") {
		t.Fatal("the plist writes to another file")
	}
}

func TestCompareBinary(t *testing.T) {
	const older, newer = "v0.0.0-20261226232451-e7475bafffff", "v0.0.0-20261227012445-8bf050f99724"
	readVersion = func(b []byte) string { return string(b) }
	t.Cleanup(func() { readVersion = embeddedVersion })
	for _, tc := range []struct{ installed, running, wantVersion, wantRelation string }{
		{newer, newer, "4.8.2", "same"},
		{older, newer, older, "upgrade"},
		{newer, older, newer, "downgrade"},
		{newer + "+dirty", newer, newer + "+dirty", "differs"},
		{"4.8.1", "4.8.2", "4.8.1", "upgrade"},
		{"(devel)", newer, "(devel)", "differs"},
	} {
		exe := filepath.Join(t.TempDir(), "exe")
		if err := os.WriteFile(exe, []byte(tc.running), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := RunConfig{RunningVersion: "4.8.2", OpenExe: func() (*os.File, error) { return os.Open(exe) }}
		v, rel, same := compareBinary([]byte(tc.installed), cfg)
		if v != tc.wantVersion || rel != tc.wantRelation || same != (tc.wantRelation == "same") {
			t.Errorf("installed %s, running %s: got %s %s %v", tc.installed, tc.running, v, rel, same)
		}
	}
}
