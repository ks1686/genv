package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/service"
)

func hashTree(t *testing.T, root string) string {
	t.Helper()
	sum := sha256.New()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(sum, "%s %t %o\n", rel, info.IsDir(), info.Mode().Perm()); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum.Write(body)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func writePreflightFixture(t *testing.T) (specPath, lockPath, callLog string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"home", "xdg", "state", "data"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("USERPROFILE", filepath.Join(dir, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))

	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	callLog = filepath.Join(dir, "calls.log")
	if err := os.WriteFile(callLog, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	record := "#!/bin/sh\necho \"$0 $*\" >> '" + strings.ReplaceAll(callLog, "\\", "/") + "'\nexit 0\n"
	for _, name := range []string{"brew", "apt-get"} {
		path := filepath.Join(bin, name)
		body := record
		if runtime.GOOS == "windows" {
			path += ".cmd"
			body = "@echo off\r\necho %*>>\"" + callLog + "\"\r\n"
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)

	specPath = filepath.Join(dir, "genv.json")
	lockPath = filepath.Join(dir, "genv.lock.json")
	spec := `{
	  "schemaVersion": "6",
	  "packages": [
	    {"id": "git"},
	    {"id": "curl"},
	    {"id": "jq", "version": "1.7.1"},
	    {"id": "ripgrep"},
	    {"id": "bunpkg"}
	  ],
	  "updates": {"enabled": true, "interval": "24h", "autoApply": false, "notify": false, "skip": ["ripgrep"]}
	}`
	if err := os.WriteFile(specPath, []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLock(t, lockPath, []genvfile.LockedPackage{
		{ID: "git", Manager: "brew", PkgName: "git"},
		{ID: "curl", Manager: "apt", PkgName: "curl"},
		{ID: "jq", Manager: "brew", PkgName: "jq"},
		{ID: "ripgrep", Manager: "brew", PkgName: "ripgrep"},
		{ID: "bunpkg", Manager: "bun", PkgName: "bunpkg"},
	})
	return specPath, lockPath, callLog
}

func TestUpdatesPreflight_isReadOnlyAndReportsEveryVerdict(t *testing.T) {
	specPath, lockPath, callLog := writePreflightFixture(t)
	withUpdatesSupervisor(t, &fakeUpdatesSupervisor{supported: true, status: service.ScheduledJobStatus{Registered: false, Detail: "not registered"}})
	origElev := preflightProcessElevated
	preflightProcessElevated = func() bool { return false }
	t.Cleanup(func() { preflightProcessElevated = origElev })
	calls := 0
	origProbe := resolver.PrivilegeProbe
	resolver.PrivilegeProbe = func() bool {
		calls++
		return false
	}
	t.Cleanup(func() { resolver.PrivilegeProbe = origProbe })

	before := hashTree(t, filepath.Dir(specPath))
	var code int
	out := captureStdout(t, func() {
		code = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath})
	})
	if code != exitOK {
		t.Fatalf("preflight exit %d\n%s", code, out)
	}
	if calls != 0 {
		t.Fatalf("default preflight called the privilege probe %d times", calls)
	}
	if hashTree(t, filepath.Dir(specPath)) != before {
		t.Fatal("preflight changed a file under the temp dir")
	}
	logged, err := os.ReadFile(callLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(logged)) != "" {
		t.Fatalf("package manager calls:\n%s", logged)
	}
	for _, want := range []string{
		"updates preflight for tracked packages only",
		"update: not checked",
		"a registered check-only timer does not upgrade anything",
		"OS and firmware maintenance are out of scope for the timer",
		"scope: tracked",
		"mode=check-only",
		"skip=ripgrep",
		"eligible:",
		"git",
		"manager=brew",
		"deferred:",
		"bunpkg",
		"manager not installed",
		"excluded:",
		"jq",
		"ripgrep",
		"excluded by updates.skip",
		"version-constrained package requires an explicit compatible target",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("human output missing %q\n%s", want, out)
		}
	}
	if strings.Contains(out, "NOPASSWD") || strings.Contains(out, "grant sudo") || strings.Contains(strings.ToLower(out), "upgraded") {
		t.Fatalf("output implies an update or blanket sudo:\n%s", out)
	}
	summary := "summary: eligible=1 deferred=1 excluded=2 unknown=1"
	if runtime.GOOS == "windows" {
		summary = "summary: eligible=1 deferred=2 excluded=2 unknown=0"
	} else if !strings.Contains(out, "unknown:") || !strings.Contains(out, "needs sudo -n probe") {
		t.Fatalf("unix preflight missing unknown privilege row:\n%s", out)
	}
	if !strings.Contains(out, summary) {
		t.Fatalf("summary = want %s\n%s", summary, out)
	}

	var jsonCode int
	jsonOut := captureStdout(t, func() {
		jsonCode = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath, "--json"})
	})
	if jsonCode != exitOK {
		t.Fatalf("json exit %d\n%s", jsonCode, jsonOut)
	}
	var env struct {
		Version string                 `json:"version"`
		Command string                 `json:"command"`
		OK      bool                   `json:"ok"`
		Data    output.PreflightResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &env); err != nil {
		t.Fatalf("json: %v\n%s", err, jsonOut)
	}
	if env.Command != "updates preflight" || !env.OK || env.Version != output.SchemaVersion {
		t.Fatalf("envelope = %+v", env)
	}
	if env.Data.Update != "not checked" || env.Data.Scope != "tracked" || env.Data.Scheduler.Mode != "check-only" {
		t.Fatalf("header = %+v", env.Data)
	}
	if !env.Data.Scheduler.Enabled || env.Data.Scheduler.Registered || env.Data.Filters.HooksSkipped != true {
		t.Fatalf("scheduler/filters = %+v %+v", env.Data.Scheduler, env.Data.Filters)
	}
	if len(env.Data.Filters.Skip) != 1 || env.Data.Filters.Skip[0] != "ripgrep" {
		t.Fatalf("filters = %+v", env.Data.Filters)
	}
	if env.Data.Summary.Eligible != 1 || env.Data.Summary.Excluded != 2 {
		t.Fatalf("summary = %+v", env.Data.Summary)
	}
	if runtime.GOOS == "windows" {
		if env.Data.Summary.Deferred != 2 || env.Data.Summary.Unknown != 0 || env.Data.Privilege != "unavailable" {
			t.Fatalf("windows summary/privilege = %+v %s", env.Data.Summary, env.Data.Privilege)
		}
	} else if env.Data.Summary.Unknown != 1 || env.Data.Privilege != "unknown" {
		t.Fatalf("unix summary/privilege = %+v %s", env.Data.Summary, env.Data.Privilege)
	}
	for _, row := range env.Data.Rows {
		if row.Update != "not checked" || row.Scope != "tracked" {
			t.Fatalf("row = %+v", row)
		}
	}
	if calls != 0 {
		t.Fatalf("json preflight called the privilege probe %d times", calls)
	}
	if hashTree(t, filepath.Dir(specPath)) != before {
		t.Fatal("json preflight changed a file under the temp dir")
	}

	var probeCode int
	probeOut := captureStdout(t, func() {
		probeCode = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath, "--probe-sudo"})
	})
	if probeCode != exitOK {
		t.Fatalf("probe exit %d\n%s", probeCode, probeOut)
	}
	if calls != 1 {
		t.Fatalf("--probe-sudo probe calls = %d, want 1", calls)
	}
	if hashTree(t, filepath.Dir(specPath)) != before {
		t.Fatal("--probe-sudo changed a file under the temp dir")
	}
	logged, err = os.ReadFile(callLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(logged)) != "" {
		t.Fatalf("package manager calls after probe:\n%s", logged)
	}
}

func TestUpdatesPreflight_missingLockIsEmptyReport(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	specPath := filepath.Join(dir, "genv.json")
	if err := os.WriteFile(specPath, []byte(`{"schemaVersion":"6","packages":[{"id":"git"}],"updates":{"enabled":true,"interval":"1h"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	withUpdatesSupervisor(t, &fakeUpdatesSupervisor{supported: false})
	var code int
	out := captureStdout(t, func() {
		code = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", filepath.Join(dir, "missing.lock.json")})
	})
	if code != exitOK || !strings.Contains(out, "no lock file: nothing tracked") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if strings.Contains(out, "eligible:") {
		t.Fatalf("missing lock listed packages:\n%s", out)
	}
}

func TestUpdatesPreflight_invalidSpecAndLock(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	missing := filepath.Join(dir, "nope.json")
	var code int
	errOut := captureStderr(t, func() {
		code = run([]string{"updates", "preflight", "--file", missing})
	})
	if code != exitIO || !strings.Contains(errOut, "not found") {
		t.Fatalf("missing spec exit %d\n%s", code, errOut)
	}

	badSpec := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badSpec, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	errOut = captureStderr(t, func() {
		code = run([]string{"updates", "preflight", "--file", badSpec})
	})
	if code != exitValidation {
		t.Fatalf("invalid spec exit %d\n%s", code, errOut)
	}

	specPath := filepath.Join(dir, "genv.json")
	if err := os.WriteFile(specPath, []byte(`{"schemaVersion":"6","packages":[{"id":"git"}],"updates":{"enabled":true,"interval":"1h"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "genv.lock.json")
	if err := os.WriteFile(lockPath, []byte("not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	errOut = captureStderr(t, func() {
		code = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath})
	})
	if code != exitIO || !strings.Contains(errOut, "reading lock") {
		t.Fatalf("bad lock exit %d\n%s", code, errOut)
	}
}

func TestUpdatesPreflight_defersPackageWatchedByInteractiveService(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	brew := filepath.Join(bin, "brew")
	body := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		brew += ".cmd"
		body = "@echo off\r\nexit /b 0\r\n"
	}
	if err := os.WriteFile(brew, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	specPath := filepath.Join(dir, "genv.json")
	spec := `{
	  "schemaVersion": "10",
	  "updates": {"enabled": true, "interval": "1h", "autoApply": true},
	  "targets": {"ubuntu": {
	    "packages": [{"id": "git"}],
	    "services": {"api": {
	      "start": ["true"],
	      "watch": ["git"],
	      "health_check": {"command": ["true"]}
	    }}
	  }}
	}`
	if err := os.WriteFile(specPath, []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "genv.lock.json")
	if err := genvfile.WriteLock(lockPath, &genvfile.LockFile{
		SchemaVersion: "10",
		Target:        "ubuntu",
		GOOS:          runtime.GOOS,
		Packages:      []genvfile.LockedPackage{{ID: "git", Manager: "brew", PkgName: "git"}},
	}); err != nil {
		t.Fatal(err)
	}
	withUpdatesSupervisor(t, &fakeUpdatesSupervisor{supported: true})
	origElev := preflightProcessElevated
	preflightProcessElevated = func() bool { return false }
	t.Cleanup(func() { preflightProcessElevated = origElev })

	var code int
	out := captureStdout(t, func() {
		code = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath, "--target", "ubuntu"})
	})
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "watched service needs an interactive restart or health check") {
		t.Fatalf("service deferral missing:\n%s", out)
	}
	if !strings.Contains(out, "mode=autoApply") || strings.Contains(out, "eligible:") {
		t.Fatalf("autoApply service watch should defer git:\n%s", out)
	}
}

func TestUpdatesPreflight_ignoresProfileThatReplacesUpdates(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	brew := filepath.Join(bin, "brew")
	body := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		brew += ".cmd"
		body = "@echo off\r\nexit /b 0\r\n"
	}
	if err := os.WriteFile(brew, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	specPath := filepath.Join(dir, "genv.json")
	spec := `{"schemaVersion":"6","packages":[{"id":"git"}],"updates":{"enabled":true,"interval":"1h","autoApply":false}}`
	if err := os.WriteFile(specPath, []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "profiles"), 0o755); err != nil {
		t.Fatal(err)
	}
	profile := `{"schemaVersion":"6","packages":[],"updates":{"enabled":true,"interval":"1h","autoApply":true,"skip":["git"]}}`
	if err := os.WriteFile(filepath.Join(dir, "profiles", "work.json"), []byte(profile), 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "genv.lock.json")
	if err := genvfile.WriteLock(lockPath, &genvfile.LockFile{
		SchemaVersion: "1",
		ActiveProfile: "work",
		Packages:      []genvfile.LockedPackage{{ID: "git", Manager: "brew", PkgName: "git"}},
	}); err != nil {
		t.Fatal(err)
	}
	withUpdatesSupervisor(t, &fakeUpdatesSupervisor{supported: false})
	var code int
	out := captureStdout(t, func() {
		code = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath})
	})
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "mode=check-only") || !strings.Contains(out, "skip=-") || !strings.Contains(out, "eligible:") {
		t.Fatalf("profile must not change the timer policy:\n%s", out)
	}
	if strings.Contains(out, "excluded by updates.skip") || strings.Contains(out, "mode=autoApply") {
		t.Fatalf("profile updates leaked into preflight:\n%s", out)
	}
}

func TestUpdatesPreflight_refusesForeignPortableLock(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	specPath := filepath.Join(dir, "genv.json")
	spec := `{"schemaVersion":"8","updates":{"enabled":true,"interval":"1h"},"targets":{"ubuntu":{"packages":[{"id":"git"}]}}}`
	if err := os.WriteFile(specPath, []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "genv.lock.json")
	if err := genvfile.WriteLock(lockPath, &genvfile.LockFile{
		SchemaVersion: "8",
		Packages:      []genvfile.LockedPackage{{ID: "git", Manager: "brew", PkgName: "git"}},
	}); err != nil {
		t.Fatal(err)
	}
	var code int
	errOut := captureStderr(t, func() {
		code = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath, "--target", "ubuntu"})
	})
	if code != exitLogic || !strings.Contains(errOut, "foreign lock refused") {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	before, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(before), `"id": "git"`) {
		t.Fatalf("foreign lock was rewritten:\n%s", before)
	}
}

func TestUpdatesPreflight_unknownSpecManagerIsUsageError(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	specPath := filepath.Join(dir, "genv.json")
	spec := `{
	  "schemaVersion":"8",
	  "adapters":{"claude-plugin":{"list":"claude plugin list --json","install":"claude plugin install {{id}}","remove":"claude plugin uninstall {{id}}"}},
	  "updates":{"enabled":true,"interval":"1h","onlyManagers":["claude-plugin"]},
	  "targets":{"ubuntu":{"packages":[{"id":"git"}]}}
	}`
	if err := os.WriteFile(specPath, []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "genv.lock.json")
	if err := genvfile.WriteLock(lockPath, &genvfile.LockFile{
		SchemaVersion: "8",
		Target:        "ubuntu",
		GOOS:          runtime.GOOS,
		Packages:      []genvfile.LockedPackage{{ID: "git", Manager: "brew", PkgName: "git"}},
	}); err != nil {
		t.Fatal(err)
	}
	var code int
	errOut := captureStderr(t, func() {
		code = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath, "--target", "ubuntu"})
	})
	if code != exitUsage || !strings.Contains(errOut, "updates.onlyManagers") || strings.Contains(errOut, "--only-manager") {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	var jsonCode int
	jsonOut := captureStdout(t, func() {
		jsonCode = run([]string{"updates", "preflight", "--json", "--file", specPath, "--lock-file", lockPath, "--target", "ubuntu"})
	})
	if jsonCode != exitUsage || !strings.Contains(jsonOut, `"ok":false`) || strings.Contains(jsonOut, "--only-manager") {
		t.Fatalf("json exit %d\n%s", jsonCode, jsonOut)
	}
}

func TestUpdatesPreflight_redactsCredentialIDsAndFilters(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	specPath := filepath.Join(dir, "genv.json")
	id := "git+https://user:s3cr3tPW@github.com/x/y.git"
	skip := "tok://abc:hunter2@h/p"
	only := "gone-token=abc123"
	spec := fmt.Sprintf(`{"schemaVersion":"6","packages":[{"id":%q,"prefer":"pipx"}],"updates":{"enabled":true,"interval":"1h","only":[%q],"skip":[%q]}}`, id, only, skip)
	if err := os.WriteFile(specPath, []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "genv.lock.json")
	if err := genvfile.WriteLock(lockPath, &genvfile.LockFile{
		SchemaVersion: "1",
		Packages:      []genvfile.LockedPackage{{ID: id, Manager: "pipx", PkgName: id}},
	}); err != nil {
		t.Fatal(err)
	}
	withUpdatesSupervisor(t, &fakeUpdatesSupervisor{supported: false})
	var code int
	var stdout, stderr string
	stdout = captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			code = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath})
		})
	})
	combined := stdout + stderr
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, combined)
	}
	for _, secret := range []string{"s3cr3tPW", "hunter2", "abc123"} {
		if strings.Contains(combined, secret) {
			t.Errorf("secret %q leaked:\n%s", secret, combined)
		}
	}
	if !strings.Contains(combined, "[REDACTED]") {
		t.Fatalf("expected redaction marker:\n%s", combined)
	}
	var jsonCode int
	jsonOut := captureStdout(t, func() {
		jsonCode = run([]string{"updates", "preflight", "--json", "--file", specPath, "--lock-file", lockPath})
	})
	if jsonCode != exitOK {
		t.Fatalf("json exit %d\n%s", jsonCode, jsonOut)
	}
	for _, secret := range []string{"s3cr3tPW", "hunter2", "abc123"} {
		if strings.Contains(jsonOut, secret) {
			t.Errorf("json leaked %q:\n%s", secret, jsonOut)
		}
	}
}

func TestUpdatesPreflight_refusesWhenWorkerConfigInvalid(t *testing.T) {
	cases := []struct {
		name string
		spec string
		want string
	}{
		{name: "missing block", spec: `{"schemaVersion":"6","packages":[{"id":"git"}]}`, want: "updates block is missing"},
		{name: "disabled", spec: `{"schemaVersion":"6","packages":[{"id":"git"}],"updates":{"enabled":false,"interval":"bogus","autoApply":true}}`, want: "updates.enabled is false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
			specPath := filepath.Join(dir, "genv.json")
			if err := os.WriteFile(specPath, []byte(tc.spec), 0o644); err != nil {
				t.Fatal(err)
			}
			lockPath := filepath.Join(dir, "genv.lock.json")
			writeLock(t, lockPath, []genvfile.LockedPackage{{ID: "git", Manager: "brew", PkgName: "git"}})
			withUpdatesSupervisor(t, &fakeUpdatesSupervisor{supported: false})
			var code int
			var stdout, stderr string
			stdout = captureStdout(t, func() {
				stderr = captureStderr(t, func() {
					code = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath})
				})
			})
			if code != exitValidation {
				t.Fatalf("exit %d, want validation\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Fatalf("stderr missing %q:\n%s", tc.want, stderr)
			}
			if strings.Contains(stdout, "worker would attempt") {
				t.Fatalf("classified packages the worker would refuse:\n%s", stdout)
			}
		})
	}
}

func TestUpdatesPreflight_portableSpecsDoNotExecManagers(t *testing.T) {
	for _, version := range []string{"8", "9", "10"} {
		t.Run("schema "+version, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", filepath.Join(dir, "home"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
			bin := filepath.Join(dir, "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			logPath := filepath.Join(dir, "calls.log")
			if err := os.WriteFile(logPath, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			logSh := strings.ReplaceAll(logPath, "\\", "/")
			for _, name := range []string{"python3", "kubectl", "brew", "apt-get"} {
				path := filepath.Join(bin, name)
				body := "#!/bin/sh\necho \"$0 $*\" >> '" + logSh + "'\nexit 0\n"
				if runtime.GOOS == "windows" {
					path += ".cmd"
					body = "@echo off\r\necho %0 %*>>\"" + logPath + "\"\r\n"
				}
				if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)
			specPath := filepath.Join(dir, "genv.json")
			spec := fmt.Sprintf(`{"schemaVersion":%q,"updates":{"enabled":true,"interval":"1h"},"targets":{"ubuntu":{"packages":[{"id":"tool","prefer":"pip-user"}]}}}`, version)
			if err := os.WriteFile(specPath, []byte(spec), 0o644); err != nil {
				t.Fatal(err)
			}
			lockPath := filepath.Join(dir, "genv.lock.json")
			if err := genvfile.WriteLock(lockPath, &genvfile.LockFile{
				SchemaVersion: version,
				Target:        "ubuntu",
				GOOS:          runtime.GOOS,
				Packages:      []genvfile.LockedPackage{{ID: "tool", Manager: "pip-user", PkgName: "tool"}},
			}); err != nil {
				t.Fatal(err)
			}
			withUpdatesSupervisor(t, &fakeUpdatesSupervisor{supported: false})
			var code int
			out := captureStdout(t, func() {
				code = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath, "--target", "ubuntu"})
			})
			if code != exitOK {
				t.Fatalf("exit %d\n%s", code, out)
			}
			logged, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(logged)) != "" {
				t.Fatalf("schema %s preflight executed a manager or probe:\n%s", version, logged)
			}
			if !strings.Contains(out, "tool") || !strings.Contains(out, "unknown:") {
				t.Fatalf("pip-user with an unprobed toolchain should be unknown:\n%s", out)
			}
		})
	}
}

func TestUpdatesPreflight_printsConfigDriftWarningOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	specPath := filepath.Join(dir, "genv.json")
	spec := `{"schemaVersion":"6","packages":[{"id":"git"}],"updates":{"enabled":true,"interval":"1h","skip":["no-such-pkg"]}}`
	if err := os.WriteFile(specPath, []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "genv.lock.json")
	writeLock(t, lockPath, []genvfile.LockedPackage{{ID: "git", Manager: "brew", PkgName: "git"}})
	withUpdatesSupervisor(t, &fakeUpdatesSupervisor{supported: false})
	var code int
	var stdout, stderr string
	stdout = captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			code = run([]string{"updates", "preflight", "--file", specPath, "--lock-file", lockPath})
		})
	})
	if code != exitOK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	needle := "matched no tracked packages"
	if strings.Count(stdout+stderr, needle) != 1 {
		t.Fatalf("warning count = %d, want 1\nstdout:\n%s\nstderr:\n%s", strings.Count(stdout+stderr, needle), stdout, stderr)
	}
}

func TestUpdatesPreflight_rejectsPackageFilterFlags(t *testing.T) {
	var code int
	errOut := captureStderr(t, func() {
		code = run([]string{"updates", "preflight", "--only", "git"})
	})
	if code != exitUsage || !strings.Contains(errOut, "flag provided but not defined") {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
}
