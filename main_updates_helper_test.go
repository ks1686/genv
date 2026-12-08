//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHelperCLIUnknownAndNotRoot(t *testing.T) {
	if code := updatesCmd([]string{"helper", "serve"}); code != exitUsage {
		t.Fatalf("serve = %d, want usage", code)
	}
	err := captureStderr(t, func() {
		if code := updatesCmd([]string{"helper", "install", "--policy", "x", "--yes"}); code != exitUsage {
			t.Fatalf("--yes = %d, want usage", code)
		}
	})
	if strings.Contains(err, "state: inactive") {
		t.Fatal(err)
	}
	err = captureStderr(t, func() {
		if code := updatesCmd([]string{"helper", "install", "--policy", filepath.Join(t.TempDir(), "missing.json")}); code != exitLogic {
			t.Fatalf("install as non-root = %d", code)
		}
	})
	if !strings.Contains(err, "run as root, for example with sudo") {
		t.Fatalf("stderr %q", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{"reboot":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	err = captureStderr(t, func() {
		if code := updatesCmd([]string{"helper", "policy", "check", bad}); code != exitValidation {
			t.Fatalf("policy check = %d", code)
		}
	})
	if strings.Contains(err, "true") && strings.Contains(err, "reboot is not supported") == false {
		t.Fatalf("stderr %q", err)
	}
	if strings.Contains(err, `{"reboot":true}`) {
		t.Fatalf("leaked policy body: %s", err)
	}
}

func TestHelperPolicyCheckJSONAfterFile(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{"reboot":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStdout(t, func() {
		code = updatesCmd([]string{"helper", "policy", "check", bad, "--json"})
	})
	if code != exitValidation {
		t.Fatalf("policy check FILE --json = %d\n%s", code, out)
	}
	if !strings.Contains(out, `"ok":false`) && !strings.Contains(out, `"ok": false`) {
		t.Fatalf("json %s", out)
	}
}

func TestHelperUsageAndStatusJSON(t *testing.T) {
	err := captureStderr(t, func() {
		if code := updatesCmd([]string{"helper"}); code != exitUsage {
			t.Fatalf("bare helper = %d", code)
		}
	})
	if !strings.Contains(err, "install does not enable") {
		t.Fatalf("usage %s", err)
	}
	if code := updatesCmd([]string{"helper", "help"}); code != exitOK {
		t.Fatalf("help = %d", code)
	}
	var code int
	out := captureStdout(t, func() {
		code = updatesCmd([]string{"helper", "status", "--json"})
	})
	if code != exitOK && code != exitLogic {
		t.Fatalf("status json = %d\n%s", code, out)
	}
	if !strings.Contains(out, "updates helper status") {
		t.Fatalf("json %s", out)
	}
}

func TestHelperStatusAbsent(t *testing.T) {
	// Status is read-only. On a machine where the layout is absent or the
	// paths are not root-owned for this user, the command still returns.
	code := updatesCmd([]string{"helper", "status"})
	if code != exitOK && code != exitLogic && code != exitValidation {
		t.Fatalf("status = %d", code)
	}
}
