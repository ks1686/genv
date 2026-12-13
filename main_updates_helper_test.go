//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ks1686/genv/internal/helperinstall"
	"github.com/ks1686/genv/internal/helperpolicy"
)

func TestHelperCLIUnknownAndNotRoot(t *testing.T) {
	if code := updatesCmd([]string{"helper", "serve"}); code != exitUsage {
		t.Fatalf("serve without --policy = %d, want usage", code)
	}
	if code := updatesCmd([]string{"helper", "nosuch"}); code != exitUsage {
		t.Fatalf("unknown = %d, want usage", code)
	}
	errServe := captureStderr(t, func() {
		if code := updatesCmd([]string{"helper", "serve", "--policy", filepath.Join(t.TempDir(), "p.json")}); code != exitLogic {
			t.Fatalf("serve as non-root = %d", code)
		}
	})
	if !strings.Contains(errServe, "must run as root") {
		t.Fatalf("serve stderr %q", errServe)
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
	err = captureStderr(t, func() {
		if code := updatesCmd([]string{"helper", "enable", "extra"}); code != exitUsage {
			t.Fatalf("enable extra = %d", code)
		}
	})
	_ = err
	errEnable := captureStderr(t, func() {
		if code := updatesCmd([]string{"helper", "enable"}); code != exitLogic {
			t.Fatalf("enable as non-root = %d", code)
		}
	})
	if !strings.Contains(errEnable, "run as root") {
		t.Fatalf("enable stderr %q", errEnable)
	}
	errDisable := captureStderr(t, func() {
		if code := updatesCmd([]string{"helper", "disable"}); code != exitLogic {
			t.Fatalf("disable as non-root = %d", code)
		}
	})
	if !strings.Contains(errDisable, "run as root") {
		t.Fatalf("disable stderr %q", errDisable)
	}
	if code := updatesCmd([]string{"helper", "disable", "x"}); code != exitUsage {
		t.Fatalf("disable extra = %d", code)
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

func TestR13CLITokenCap(t *testing.T) {
	secret := strings.Repeat("S3cret", 20)
	if len(secret) <= 64 {
		t.Fatal("secret too short")
	}
	body := `{"schemaVersion":"1","` + secret + `":1}`
	src := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(src, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr := captureStderr(t, func() {
		updatesCmd([]string{"helper", "policy", "check", src})
	})
	assertTokenCapped(t, stderr, secret)
	stdout := captureStdout(t, func() {
		updatesCmd([]string{"helper", "policy", "check", src, "--json"})
	})
	assertTokenCapped(t, stdout, secret)

	root := t.TempDir()
	policyDir := filepath.Join(root, "etc", "genv")
	if err := os.MkdirAll(policyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, filepath.Join(root, "etc"), policyDir} {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	installed := filepath.Join(policyDir, "updates-policy.json")
	if err := os.WriteFile(installed, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	layout, err := helperinstall.LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	layout.Root = root
	orig := helperRunConfigFn
	t.Cleanup(func() { helperRunConfigFn = orig })
	helperRunConfigFn = func() helperinstall.RunConfig {
		return helperinstall.RunConfig{
			Layout:     layout,
			Host:       helperpolicy.HostFor("linux"),
			TrustedUID: uint32(os.Getuid()),
			TrustedGID: uint32(os.Getgid()),
			GOOS:       "linux",
			EUID:       os.Geteuid(),
		}
	}
	var humanOut string
	humanErr := captureStderr(t, func() {
		humanOut = captureStdout(t, func() {
			updatesCmd([]string{"helper", "status"})
		})
	})
	assertTokenCapped(t, humanOut+"\n"+humanErr, secret)
	var jsonOut string
	jsonErr := captureStderr(t, func() {
		jsonOut = captureStdout(t, func() {
			updatesCmd([]string{"helper", "status", "--json"})
		})
	})
	assertTokenCapped(t, jsonOut+"\n"+jsonErr, secret)
}

func assertTokenCapped(t *testing.T, out, secret string) {
	t.Helper()
	if strings.Contains(out, secret) {
		t.Fatalf("full secret leaked: %s", out)
	}
	if strings.Contains(out, secret[:65]) {
		t.Fatalf("token longer than 64 bytes: %s", out)
	}
}

func TestHelperStatusOmitsEmptyInstalled(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	layout, err := helperinstall.LayoutFor("linux")
	if err != nil {
		t.Fatal(err)
	}
	layout.Root = root
	orig := helperRunConfigFn
	t.Cleanup(func() { helperRunConfigFn = orig })
	helperRunConfigFn = func() helperinstall.RunConfig {
		return helperinstall.RunConfig{
			Layout:         layout,
			Host:           helperpolicy.HostFor("linux"),
			TrustedUID:     uint32(os.Getuid()),
			TrustedGID:     uint32(os.Getgid()),
			GOOS:           "linux",
			EUID:           os.Geteuid(),
			RunningVersion: "9.9.9",
		}
	}
	out := captureStdout(t, func() {
		updatesCmd([]string{"helper", "status"})
	})
	if strings.Contains(out, "installed: \n") || strings.Contains(out, "installed:\n") {
		t.Fatalf("empty installed line: %q", out)
	}
	if !strings.Contains(out, "installed: none\n") {
		t.Fatalf("status output: %q", out)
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
