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
			for _, log := range logFiles(layout) {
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
				for _, log := range logFiles(layout) {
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
