package helperinstall

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ks1686/genv/internal/helperpolicy"
	"github.com/ks1686/genv/internal/securefs"
)

// beforeCopy runs after the printed hashes are fixed and before files are written.
// Tests use it to change the source underneath the open descriptor.
var beforeCopy func()

// afterLock runs after the install or uninstall lock is held.
// Tests use it to overlap a second caller.
var afterLock func()

// RunInstall installs inert helper files. It does not enable or start the service.
func RunInstall(ctx context.Context, cfg RunConfig) (int, Report) {
	if cfg.EUID != 0 {
		say(cfg.err(), "genv updates helper install: not root\n")
		return 4, Report{}
	}
	if cfg.GOOS != "linux" && cfg.GOOS != "darwin" {
		say(cfg.err(), "genv updates helper install: not supported on this platform\n")
		return 4, Report{}
	}
	if cfg.Supervisor != nil {
		if err := cfg.Supervisor.Available(ctx); err != nil {
			say(cfg.err(), "genv updates helper install: %v\n", err)
			return 4, Report{}
		}
	}
	lock, createdLockDir, code, err := holdLock(cfg, true)
	if err != nil {
		say(cfg.err(), "genv updates helper install: %v\n", err)
		return code, Report{}
	}
	committed := false
	defer func() {
		_ = lock.Release(!committed)
		// The Darwin lock directory is created before confirmation. A decline
		// or any other non-commit must not leave that empty directory behind.
		if !committed && createdLockDir {
			_ = removeEmptyDir(cfg.Layout, filepath.Dir(cfg.Layout.LockFile), cfg.TrustedUID, cfg.TrustedGID)
		}
	}()
	if afterLock != nil {
		afterLock()
	}
	if serveLock, code := refuseRunning(ctx, cfg); code != 0 {
		return code, Report{State: StateActive}
	} else if serveLock != nil {
		_ = serveLock.Release(true) // checked again after the prompt
	}

	data, err := securefs.ReadSourceFile(cfg.PolicyPath, helperpolicy.MaxPolicyBytes)
	if err != nil {
		say(cfg.err(), "genv updates helper install: policy: %v\n", err)
		return 3, Report{}
	}
	pol, issues := helperpolicy.Load(data, cfg.Host)
	if len(issues) > 0 {
		writeIssues(cfg.err(), issues)
		return 3, Report{}
	}
	exe, err := cfg.OpenExe()
	if err != nil {
		say(cfg.err(), "genv updates helper install: binary: %v\n", err)
		return 4, Report{}
	}
	if err := securefs.RequireRegular(exe); err != nil {
		say(cfg.err(), "genv updates helper install: binary: %v\n", err)
		return 4, Report{}
	}
	binSum, err := hashFile(exe)
	if err != nil {
		say(cfg.err(), "genv updates helper install: binary: %v\n", err)
		return 2, Report{}
	}
	st, err := exe.Stat()
	if err != nil {
		say(cfg.err(), "genv updates helper install: binary: %v\n", err)
		return 2, Report{}
	}
	if w := SourceBinaryWarning(cfg.GOOS, exe.Name(), ownerUID(st), ownerGID(st), st.Mode(), cfg.InvokingUID); w != "" {
		sayln(cfg.err(), w)
	}
	if cfg.WarnInvoking && cfg.InvokingUID != pol.Policy().Caller.UID {
		say(cfg.err(), "warning: invoking uid %d is not policy caller uid %d\n", cfg.InvokingUID, pol.Policy().Caller.UID)
	}
	say(cfg.out(), "%s", pol.Summary().Human())
	say(cfg.out(), "binary sha256: %s\n", binSum)
	if rel := installedBinaryRelation(cfg); rel == "downgrade" || rel == "differs" {
		say(cfg.out(), "warning: %s\n", rel)
	}

	// Answer is test-only. Production leaves it empty so the prompt runs.
	answer, eof := cfg.Answer, cfg.EOF
	pinsReady := cfg.PolicyPin != "" && cfg.BinaryPin != ""
	if cfg.Interactive && !pinsReady && answer == "" && !eof {
		say(cfg.out(), "Install the privileged update helper? [y/N] ")
		answer, eof = readConfirm(cfg.Stdin)
	}
	ok, ccode := DecideConfirm(ConfirmInput{
		Interactive: cfg.Interactive,
		Answer:      answer,
		EOF:         eof,
		PolicyPin:   cfg.PolicyPin,
		BinaryPin:   cfg.BinaryPin,
		PolicySum:   pol.SHA256(),
		BinarySum:   binSum,
	})
	if !ok {
		if ccode == 3 {
			say(cfg.err(), "genv updates helper install: pin does not match\n")
		}
		return ccode, Report{}
	}
	if beforeCopy != nil {
		beforeCopy()
	}
	if _, err := exe.Seek(0, io.SeekStart); err != nil {
		say(cfg.err(), "genv updates helper install: binary: %v\n", err)
		return 2, Report{}
	}
	// It may have been started while the prompt was open. The serve lock keeps
	// it from starting until the files are in place.
	if rt, made, err := ensure(cfg.Layout, cfg.Layout.RuntimeDir, cfg.TrustedUID, cfg.TrustedGID); err != nil {
		say(cfg.err(), "genv updates helper install: runtime: %v\n", err)
		return 4, Report{}
	} else {
		_ = rt.Close()
		if made {
			defer func() { _ = removeEmptyDir(cfg.Layout, cfg.Layout.RuntimeDir, cfg.TrustedUID, cfg.TrustedGID) }()
		}
	}
	serveLock, code := refuseRunning(ctx, cfg)
	if code != 0 {
		return code, Report{State: StateActive}
	}
	rep, err := applyInstall(ctx, cfg, pol, exe, binSum, createdLockDir)
	if serveLock != nil {
		_ = serveLock.Release(true)
	}
	if err != nil {
		say(cfg.err(), "genv updates helper install: %v\n", err)
		if errors.Is(err, securefs.ErrHashMismatch) {
			return 3, rep
		}
		if errors.Is(err, securefs.ErrInsecure) {
			return 4, rep
		}
		return 4, rep
	}
	committed = true
	for _, s := range rep.Steps {
		if s.Action == ActionCreate || s.Action == ActionReplace {
			say(cfg.out(), "%s %s\n", s.Action, s.Path)
		}
	}
	say(cfg.out(), "state: inactive\n")
	say(cfg.out(), "run `genv updates helper enable` as root to activate the helper\n")
	rep.State = StateInactive
	return 0, rep
}

// ServeLockName is the file a running helper holds locked in the runtime directory.
const ServeLockName = "serve.lock"

// UpdateLockName is the file it holds locked during an update.
const UpdateLockName = "update.lock"

// refuseRunning reports an error when the helper runs. Replacing its files would
// leave the old program serving while status describes the new one. Otherwise it
// returns the serve lock, or nil when there is no runtime directory yet.
func refuseRunning(ctx context.Context, cfg RunConfig) (*securefs.Lock, int) {
	running := func() (*securefs.Lock, int) {
		say(cfg.err(), "genv updates helper install: the helper is running; run `genv updates helper disable` first\n")
		return nil, 4
	}
	if cfg.Supervisor != nil {
		st, err := cfg.Supervisor.Inspect(ctx)
		if err != nil {
			say(cfg.err(), "genv updates helper install: %v\n", err)
			return nil, 4
		}
		if st.Active {
			return running()
		}
	}
	l := cfg.Layout
	dir, err := securefs.OpenDir(l.fsRoot(), l.rel(l.RuntimeDir), dirWant(cfg.TrustedUID, cfg.TrustedGID, true))
	if os.IsNotExist(err) {
		return nil, 0
	}
	if err != nil {
		say(cfg.err(), "genv updates helper install: runtime: %v\n", err)
		return nil, 4
	}
	lock, err := securefs.AcquireLock(dir, ServeLockName, cfg.TrustedUID)
	_ = dir.Close()
	if errors.Is(err, securefs.ErrLockHeld) {
		return running()
	}
	if err != nil {
		say(cfg.err(), "genv updates helper install: serve lock: %v\n", err)
		return nil, 4
	}
	return lock, 0
}

// RunEnable activates the installed helper after a status check.
func RunEnable(ctx context.Context, cfg RunConfig) (int, Report) {
	if cfg.EUID != 0 {
		say(cfg.err(), "genv updates helper enable: not root\n")
		return 4, Report{}
	}
	// Not while an install is replacing the files.
	lock, _, lockCode, err := holdLock(cfg, false)
	if err != nil && !errors.Is(err, errLockDirAbsent) {
		say(cfg.err(), "genv updates helper enable: %v\n", err)
		return lockCode, Report{}
	}
	if lock != nil {
		defer func() { _ = lock.Release(false) }()
	}
	st, code := RunStatus(ctx, cfg)
	if code != 0 {
		say(cfg.err(), "genv updates helper enable: refuse while status is %s\n", st.State)
		return code, Report{State: st.State}
	}
	switch st.State {
	case StateInactive, StateActive:
		// ok
	default:
		say(cfg.err(), "genv updates helper enable: refuse while status is %s\n", st.State)
		return 4, Report{State: st.State}
	}
	// An older installed binary with a newer unit (ExecStart=... serve) will
	// crash-loop under Restart=on-failure / KeepAlive. Require a matching binary.
	if !st.BinaryMatchesRunning {
		say(cfg.err(), "genv updates helper enable: refuse while installed helper does not match running genv; reinstall first\n")
		return 4, Report{State: st.State}
	}
	if err := ensureHelperLogDir(cfg); err != nil {
		say(cfg.err(), "genv updates helper enable: log dir: %v\n", err)
		return 4, Report{State: st.State}
	}
	if cfg.Supervisor == nil {
		say(cfg.err(), "genv updates helper enable: no supervisor\n")
		return 4, Report{}
	}
	if err := cfg.Supervisor.Available(ctx); err != nil {
		say(cfg.err(), "genv updates helper enable: %v\n", err)
		return 4, Report{}
	}
	if err := cfg.Supervisor.Enable(ctx); err != nil {
		say(cfg.err(), "genv updates helper enable: %v\n", err)
		return 4, Report{}
	}
	say(cfg.out(), "state: active\n")
	return 0, Report{State: StateActive}
}

// ensureHelperLogDir creates /var/log/genv (under Layout.Root in tests) before
// launchd opens StandardErrorPath. appendAudit alone is too late for stderr.
func ensureHelperLogDir(cfg RunConfig) error {
	parent := filepath.Dir(cfg.Layout.AuditLog)
	d, _, err := ensure(cfg.Layout, parent, cfg.TrustedUID, cfg.TrustedGID)
	if err != nil {
		return err
	}
	return d.Close()
}

// RunDisable deactivates the installed helper.
func RunDisable(ctx context.Context, cfg RunConfig) (int, Report) {
	if cfg.EUID != 0 {
		say(cfg.err(), "genv updates helper disable: not root\n")
		return 4, Report{}
	}
	if cfg.Supervisor == nil {
		say(cfg.err(), "genv updates helper disable: no supervisor\n")
		return 4, Report{}
	}
	say(cfg.out(), "stopping the helper; a running package update finishes first\n")
	if err := cfg.Supervisor.Disable(ctx); err != nil {
		say(cfg.err(), "genv updates helper disable: %v\n", err)
		return 4, Report{}
	}
	say(cfg.out(), "state: inactive\n")
	return 0, Report{State: StateInactive}
}

// RunUninstall removes helper files. The logs are kept unless purge is set.
func RunUninstall(ctx context.Context, cfg RunConfig, purge bool) (int, Report) {
	if cfg.EUID != 0 {
		say(cfg.err(), "genv updates helper uninstall: not root\n")
		return 4, Report{}
	}
	lock, createdLockDir, code, err := holdLock(cfg, false)
	if errors.Is(err, errLockDirAbsent) && lockDirMissingButInstalled(cfg, purge) {
		// The Darwin lock directory is the policy directory. Files can
		// remain after it is deleted. Recreate it under the same checks
		// as install, then remove it once the lock is gone.
		lock, createdLockDir, code, err = holdLock(cfg, true)
	}
	if err != nil {
		if errors.Is(err, errLockDirAbsent) {
			sayln(cfg.out(), "nothing to remove")
			return 0, Report{}
		}
		say(cfg.err(), "genv updates helper uninstall: %v\n", err)
		return code, Report{}
	}
	removeLock := true
	released := false
	defer func() {
		if !released {
			_ = lock.Release(removeLock)
			if createdLockDir {
				_ = removeEmptyDir(cfg.Layout, filepath.Dir(cfg.Layout.LockFile), cfg.TrustedUID, cfg.TrustedGID)
			}
		}
	}()
	if afterLock != nil {
		afterLock()
	}
	if cfg.Supervisor != nil {
		if err := cfg.Supervisor.DeactivateAndForget(ctx); err != nil {
			removeLock = createdLockDir // nobody else can hold a lock made just now
			say(cfg.err(), "genv updates helper uninstall: %v\n", err)
			return 4, Report{}
		}
		st, err := cfg.Supervisor.Inspect(ctx)
		if err != nil || st.Active {
			removeLock = createdLockDir // nobody else can hold a lock made just now
			if err != nil {
				say(cfg.err(), "genv updates helper uninstall: %v\n", err)
			} else {
				say(cfg.err(), "genv updates helper uninstall: service is still active\n")
			}
			return 4, Report{}
		}
	}
	rep, created, err := removeAll(ctx, cfg, purge)
	if err != nil {
		say(cfg.err(), "genv updates helper uninstall: %v\n", err)
		return 4, rep
	}
	// Unlink the lock before removing empty directories. On macOS the lock
	// file lives in the genv directory, so that directory is not empty until
	// the lock is gone. Linux keeps the lock under /run, which is not removed.
	if removeLock {
		_ = lock.Release(true)
		released = true
	}
	for _, dir := range created {
		_ = removeEmptyDir(cfg.Layout, dir, cfg.TrustedUID, cfg.TrustedGID)
	}
	if createdLockDir {
		_ = removeEmptyDir(cfg.Layout, filepath.Dir(cfg.Layout.LockFile), cfg.TrustedUID, cfg.TrustedGID)
	}
	for _, k := range rep.Kept {
		say(cfg.out(), "kept: %s\n", k)
	}
	sayln(cfg.out(), rep.NotesText())
	if len(rep.Steps) == 0 && len(rep.Kept) == 0 && !purge {
		sayln(cfg.out(), "nothing to remove")
	}
	return 0, rep
}

// RunStatus reads the helper files and does not take the lock.
func RunStatus(ctx context.Context, cfg RunConfig) (Status, int) {
	st := inspect(ctx, cfg)
	return st, st.ExitCode()
}

// RunPolicyCheck validates a policy file and prints the summary.
func RunPolicyCheck(ctx context.Context, cfg RunConfig) (int, Report) {
	_ = ctx
	data, err := securefs.ReadSourceFile(cfg.PolicyPath, helperpolicy.MaxPolicyBytes)
	if err != nil {
		say(cfg.err(), "genv updates helper policy check: %v\n", err)
		return 3, Report{}
	}
	pol, issues := helperpolicy.Load(data, cfg.Host)
	if len(issues) > 0 {
		writeIssues(cfg.err(), issues)
		return 3, Report{}
	}
	sum := pol.Summary()
	say(cfg.out(), "%s", sum.Human())
	raw, err := json.Marshal(sum)
	if err != nil {
		say(cfg.err(), "genv updates helper policy check: %v\n", err)
		return 2, Report{}
	}
	say(cfg.out(), "%s\n", raw)
	return 0, Report{}
}

var errLockDirAbsent = errors.New("lock directory is absent")

// lockDirMissingButInstalled is true when the lock directory is also the
// policy directory and a helper file is still on disk. Linux keeps the lock
// in /run, so a missing lock directory there is left as nothing to remove.
// An earlier uninstall removes that directory but keeps the logs, so a purge
// counts them too.
func lockDirMissingButInstalled(cfg RunConfig, purge bool) bool {
	if filepath.Dir(cfg.Layout.LockFile) != cfg.Layout.PolicyDir {
		return false
	}
	if purge {
		for _, log := range logFiles(cfg.Layout) {
			if _, err := os.Lstat(cfg.Layout.abs(log)); !os.IsNotExist(err) {
				return true
			}
		}
	}
	return helperArtifactsPresent(cfg.Layout)
}

func helperArtifactsPresent(l Layout) bool {
	for _, pair := range [][2]string{
		{l.BinaryDir, l.BinaryFile},
		{l.UnitDir, l.UnitFile},
		{l.PolicyDir, l.PolicyFile},
		{l.PolicyDir, l.CreatedFile},
	} {
		if _, err := os.Lstat(l.Path(pair[0], pair[1])); err == nil {
			return true
		}
	}
	return false
}

func holdLock(cfg RunConfig, createParent bool) (*securefs.Lock, bool, int, error) {
	parent := filepath.Dir(cfg.Layout.LockFile)
	created := false
	dir, err := openShared(cfg.Layout, parent, cfg.TrustedUID, cfg.TrustedGID)
	if err != nil {
		if !createParent && os.IsNotExist(err) {
			return nil, false, 0, errLockDirAbsent
		}
		if !createParent || !os.IsNotExist(err) {
			return nil, false, 4, err
		}
		var cerr error
		dir, created, cerr = ensure(cfg.Layout, parent, cfg.TrustedUID, cfg.TrustedGID)
		if cerr != nil {
			return nil, false, 4, cerr
		}
	}
	lock, err := securefs.AcquireLock(dir, filepath.Base(cfg.Layout.LockFile), cfg.TrustedUID)
	_ = dir.Close()
	if err != nil {
		if created {
			_ = removeEmptyDir(cfg.Layout, parent, cfg.TrustedUID, cfg.TrustedGID)
		}
		return nil, false, 4, err
	}
	return lock, created, 0, nil
}

type placedFile struct {
	dir, name string
}

func applyInstall(ctx context.Context, cfg RunConfig, pol helperpolicy.Validated, exe *os.File, printed string, createdLockDir bool) (Report, error) {
	var rep Report
	l := cfg.Layout
	uid, gid := cfg.TrustedUID, cfg.TrustedGID
	var dirs []string
	var files []placedFile

	binDir, made, err := ensure(l, l.BinaryDir, uid, gid)
	if err != nil {
		return rep, fmt.Errorf("binary: %w", err)
	}
	if made {
		dirs = append(dirs, l.BinaryDir)
	}
	defer func() { _ = binDir.Close() }()

	polDir, made, err := ensure(l, l.PolicyDir, uid, gid)
	if err != nil {
		return rep, fmt.Errorf("policy-dir: %w", err)
	}
	if made {
		dirs = append(dirs, l.PolicyDir)
	}
	defer func() { _ = polDir.Close() }()

	rollback := func(fail error) (Report, error) {
		for i := len(files) - 1; i >= 0; i-- {
			d, oerr := openShared(l, files[i].dir, uid, gid)
			if oerr == nil {
				_ = d.Remove(files[i].name)
				_ = d.Close()
			}
		}
		for i := len(dirs) - 1; i >= 0; i-- {
			_ = removeEmpty(l, dirs[i], uid, gid)
		}
		return rep, fail
	}

	if err := refuseInsecure(l, filepath.Join(l.BinaryDir, l.BinaryFile), fileWant(uid, gid, 0o755)); err != nil {
		return rollback(fmt.Errorf("binary: %w", err))
	}
	existingBin, _ := securefs.ReadFileVerifiedFrom(l.fsRoot(), l.rel(filepath.Join(l.BinaryDir, l.BinaryFile)), fileWant(uid, gid, 0o755), 256<<20)
	if len(existingBin) > 0 {
		_, rel, _ := compareBinary(existingBin, cfg)
		if rel == "downgrade" || rel == "differs" {
			rep.Warnings = append(rep.Warnings, rel)
		}
	}
	res, err := binDir.WriteStreamAtomic(l.BinaryFile, exe, fileWant(uid, gid, 0o755), printed)
	if err != nil {
		return rollback(fmt.Errorf("binary: %w", err))
	}
	rep.Steps = append(rep.Steps, stepOf("binary", l.Path(l.BinaryDir, l.BinaryFile), res))
	rep.BinarySHA256 = res.SHA256
	if res.Created {
		files = append(files, placedFile{dir: l.BinaryDir, name: l.BinaryFile})
	}

	if err := refuseInsecure(l, filepath.Join(l.PolicyDir, l.PolicyFile), fileWant(uid, gid, 0o644)); err != nil {
		return rollback(fmt.Errorf("policy: %w", err))
	}
	pres, err := polDir.WriteFileAtomic(l.PolicyFile, pol.Bytes(), fileWant(uid, gid, 0o644))
	if err != nil {
		return rollback(fmt.Errorf("policy: %w", err))
	}
	rep.Steps = append(rep.Steps, stepOf("policy", l.Path(l.PolicyDir, l.PolicyFile), pres))
	if pres.Created {
		files = append(files, placedFile{dir: l.PolicyDir, name: l.PolicyFile})
	}

	unitDir, err := openShared(l, l.UnitDir, uid, gid)
	if err != nil {
		return rollback(fmt.Errorf("unit: %w", err))
	}
	defer func() { _ = unitDir.Close() }()
	unitBody := unitBytes(l.OS)
	if err := refuseInsecure(l, filepath.Join(l.UnitDir, l.UnitFile), fileWant(uid, gid, 0o644)); err != nil {
		return rollback(fmt.Errorf("unit: %w", err))
	}
	ures, err := unitDir.WriteFileAtomic(l.UnitFile, unitBody, fileWant(uid, gid, 0o644))
	if err != nil {
		return rollback(fmt.Errorf("unit: %w", err))
	}
	rep.Steps = append(rep.Steps, stepOf("unit", l.Path(l.UnitDir, l.UnitFile), ures))
	if ures.Created {
		files = append(files, placedFile{dir: l.UnitDir, name: l.UnitFile})
	}
	if l.OS == "linux" && cfg.Supervisor != nil && actionOf(ures) != ActionUnchanged {
		if err := cfg.Supervisor.ReloadUnits(ctx); err != nil {
			return rollback(fmt.Errorf("reload: %w", err))
		}
	}
	if createdLockDir {
		dirs = append(dirs, filepath.Dir(l.LockFile))
	}
	if err := writeCreatedManifest(l, uid, gid, dirs); err != nil {
		return rollback(fmt.Errorf("manifest: %w", err))
	}
	return rep, nil
}

func writeCreatedManifest(l Layout, uid, gid uint32, created []string) error {
	prev, _ := readCreatedManifest(l, uid, gid)
	seen := map[string]bool{}
	var lines []string
	for _, dir := range append(prev, created...) {
		if dir == "" || seen[dir] || !allowedCreatedDir(l, dir) {
			continue
		}
		seen[dir] = true
		lines = append(lines, dir)
	}
	if len(lines) == 0 {
		return nil
	}
	d, err := openShared(l, l.PolicyDir, uid, gid)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	_, err = d.WriteFileAtomic(l.CreatedFile, []byte(strings.Join(lines, "\n")+"\n"), fileWant(uid, gid, 0o644))
	return err
}

func readCreatedManifest(l Layout, uid, gid uint32) ([]string, error) {
	b, err := securefs.ReadFileVerifiedFrom(l.fsRoot(), l.rel(filepath.Join(l.PolicyDir, l.CreatedFile)), fileWant(uid, gid, 0o644), 4096)
	if err != nil || !createdManifestOK(l, b) {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

func createdManifestOK(l Layout, b []byte) bool {
	if len(b) == 0 || len(bytes.TrimSpace(b)) == 0 {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !allowedCreatedDir(l, line) {
			return false
		}
	}
	return true
}

func allowedCreatedDir(l Layout, dir string) bool {
	return dir == l.PolicyDir || dir == l.BinaryDir || dir == l.RuntimeDir
}

func installedBinaryRelation(cfg RunConfig) string {
	l := cfg.Layout
	existing, err := securefs.ReadFileVerifiedFrom(l.fsRoot(), l.rel(filepath.Join(l.BinaryDir, l.BinaryFile)), fileWant(cfg.TrustedUID, cfg.TrustedGID, 0o755), 256<<20)
	if err != nil || len(existing) == 0 {
		return ""
	}
	_, rel, _ := compareBinary(existing, cfg)
	return rel
}

func actionOf(res securefs.Result) Action {
	switch {
	case res.Unchanged:
		return ActionUnchanged
	case res.Replaced:
		return ActionReplace
	default:
		return ActionCreate
	}
}

func stepOf(name, path string, res securefs.Result) Step {
	act := actionOf(res)
	return Step{Name: name, Action: act, Path: path, Detail: string(act)}
}

func unitBytes(goos string) []byte {
	if goos == "darwin" {
		return RenderLaunchdPlist()
	}
	return RenderSystemdService()
}

func fileWant(uid, gid uint32, mode os.FileMode) securefs.Want {
	return securefs.Want{UID: uid, GID: gid, Mode: mode, Kind: securefs.KindFile, ExactMode: true, ExactGID: true}
}

func dirWant(uid, gid uint32, exact bool) securefs.Want {
	return securefs.Want{UID: uid, GID: gid, Mode: 0o755, Kind: securefs.KindDir, ExactMode: exact, ExactGID: exact}
}

func ensure(l Layout, path string, uid, gid uint32) (securefs.Dir, bool, error) {
	return securefs.EnsureDir(l.fsRoot(), l.rel(path), dirWant(uid, gid, true))
}

func openShared(l Layout, path string, uid, gid uint32) (securefs.Dir, error) {
	return securefs.OpenDir(l.fsRoot(), l.rel(path), dirWant(uid, gid, false))
}

func refuseInsecure(l Layout, path string, want securefs.Want) error {
	abs := l.abs(path)
	if _, err := os.Lstat(abs); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	h, err := securefs.VerifyChainFrom(l.fsRoot(), l.rel(path), want)
	if err != nil {
		return err
	}
	_ = h.Close()
	return nil
}

func removeEmpty(l Layout, path string, uid, gid uint32) error {
	return removeEmptyDir(l, path, uid, gid)
}

func removeAll(ctx context.Context, cfg RunConfig, purge bool) (Report, []string, error) {
	_ = ctx
	var rep Report
	l := cfg.Layout
	uid, gid := cfg.TrustedUID, cfg.TrustedGID

	// Unit first.
	if kept, removed, err := removeIdentified(l, l.UnitDir, l.UnitFile, uid, gid, func(b []byte) (bool, string) {
		if bytes.Equal(b, unitBytes(l.OS)) {
			return true, ""
		}
		return false, "content does not match"
	}); err != nil {
		return rep, nil, err
	} else {
		rep.Kept = append(rep.Kept, kept...)
		if removed {
			rep.Steps = append(rep.Steps, Step{Name: "unit", Action: "removed", Path: l.Path(l.UnitDir, l.UnitFile)})
			if l.OS == "linux" && cfg.Supervisor != nil {
				_ = cfg.Supervisor.ReloadUnits(ctx)
			}
		}
	}
	if kept, hash, err := removeBinary(l, uid, gid); err != nil {
		return rep, nil, err
	} else {
		rep.Kept = append(rep.Kept, kept...)
		if hash != "" {
			rep.BinarySHA256 = hash
			rep.Steps = append(rep.Steps, Step{Name: "binary", Action: "removed", Detail: hash})
		}
	}
	if kept, err := removePolicy(l, cfg.Host, uid, gid); err != nil {
		return rep, nil, err
	} else {
		rep.Kept = append(rep.Kept, kept...)
	}
	kept, err := sweepRuntime(l, uid, gid)
	if err != nil {
		return rep, nil, err
	}
	rep.Kept = append(rep.Kept, kept...)
	// Before the manifest goes: a failure here leaves it for the next attempt.
	notes, err := audit(l, uid, gid, purge)
	rep.Notes = append(rep.Notes, notes...)
	if err != nil {
		return rep, nil, err
	}
	created, _ := readCreatedManifest(l, uid, gid)
	if _, _, err := removeIdentified(l, l.PolicyDir, l.CreatedFile, uid, gid, func(b []byte) (bool, string) {
		if createdManifestOK(l, b) {
			return true, ""
		}
		return false, "content does not match"
	}); err != nil {
		return rep, nil, err
	}
	return rep, created, nil
}

func removeIdentified(l Layout, dirPath, name string, uid, gid uint32, match func([]byte) (bool, string)) (kept []string, removed bool, err error) {
	abs := l.Path(dirPath, name)
	_, mode, err := securefs.StatNoFollow(l.fsRoot(), l.rel(filepath.Join(dirPath, name)), uid)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if mode&os.ModeSymlink != 0 || !mode.IsRegular() {
		return []string{abs + " (not a regular file)"}, false, nil
	}
	if !owned(l, dirPath, name, uid) {
		return []string{abs + " (not owned by the trusted user)"}, false, nil
	}
	b, err := securefs.ReadFileVerifiedFrom(l.fsRoot(), l.rel(filepath.Join(dirPath, name)), fileWant(uid, gid, 0o644), 1<<20)
	if err != nil {
		if errors.Is(err, securefs.ErrInsecure) || errors.Is(err, securefs.ErrNotRegular) {
			return []string{abs + " (" + err.Error() + ")"}, false, nil
		}
		return nil, false, err
	}
	ok, why := match(b)
	if !ok {
		return []string{abs + " (" + why + ")"}, false, nil
	}
	d, err := openShared(l, dirPath, uid, gid)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = d.Close() }()
	if err := d.Remove(name); err != nil {
		return nil, false, err
	}
	_, _ = d.SweepTemps(name)
	return nil, true, nil
}

func removeBinary(l Layout, uid, gid uint32) ([]string, string, error) {
	dirPath, name := l.BinaryDir, l.BinaryFile
	var kept []string
	d, err := openShared(l, dirPath, uid, gid)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", nil
		}
		return nil, "", err
	}
	defer func() { _ = d.Close() }()
	names, err := d.Names()
	if err != nil {
		return nil, "", err
	}
	var sum string
	for _, n := range names {
		if n == name || strings.HasPrefix(n, ".") {
			continue
		}
		if strings.HasPrefix(n, name) {
			kept = append(kept, l.Path(dirPath, n)+" (name-alike)")
		}
	}
	abs := l.Path(dirPath, name)
	_, mode, err := securefs.StatNoFollow(l.fsRoot(), l.rel(filepath.Join(dirPath, name)), uid)
	if err != nil {
		if os.IsNotExist(err) {
			return kept, "", nil
		}
		return nil, "", err
	}
	if !mode.IsRegular() || mode&os.ModeSymlink != 0 {
		return append(kept, abs+" (not a regular file)"), "", nil
	}
	if !owned(l, dirPath, name, uid) {
		return append(kept, abs+" (not owned by the trusted user)"), "", nil
	}
	b, err := securefs.ReadFileVerifiedFrom(l.fsRoot(), l.rel(filepath.Join(dirPath, name)), fileWant(uid, gid, 0o755), 256<<20)
	if err != nil {
		if errors.Is(err, securefs.ErrInsecure) || errors.Is(err, securefs.ErrNotRegular) {
			return append(kept, abs+" ("+err.Error()+")"), "", nil
		}
		return nil, "", err
	}
	h := sha256.Sum256(b)
	sum = hex.EncodeToString(h[:])
	if err := d.Remove(name); err != nil {
		return nil, "", err
	}
	return kept, sum, nil
}

func removePolicy(l Layout, host helperpolicy.Host, uid, gid uint32) ([]string, error) {
	return removeOne(l, l.PolicyDir, l.PolicyFile, uid, gid, func(b []byte) (bool, string) {
		if _, issues := helperpolicy.Load(b, host); len(issues) > 0 {
			return false, "content does not validate"
		}
		return true, ""
	})
}

func removeOne(l Layout, dirPath, name string, uid, gid uint32, match func([]byte) (bool, string)) ([]string, error) {
	kept, _, err := removeIdentified(l, dirPath, name, uid, gid, match)
	if err != nil {
		return nil, err
	}
	// Other files in a directory we own are reported and left in place.
	if dirPath == l.PolicyDir {
		d, err := openShared(l, dirPath, uid, gid)
		if err != nil {
			if os.IsNotExist(err) {
				return kept, nil
			}
			return kept, nil
		}
		defer func() { _ = d.Close() }()
		names, err := d.Names()
		if err != nil {
			return kept, nil
		}
		for _, n := range names {
			if n == name || n == l.CreatedFile || strings.HasPrefix(n, ".") {
				continue
			}
			// On macOS both live here. They are removed, or reported, later.
			if p := filepath.Join(dirPath, n); p == l.LockFile || p == l.RuntimeDir {
				continue
			}
			kept = append(kept, l.Path(dirPath, n)+" (unrelated)")
		}
	}
	return kept, nil
}

func sweepRuntime(l Layout, uid, gid uint32) ([]string, error) {
	abs := l.Path(l.RuntimeDir, "")
	st, err := os.Lstat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return []string{abs + " (symlink)"}, nil
	}
	if !st.IsDir() {
		return []string{abs + " (not a directory)"}, nil
	}
	d, err := openShared(l, l.RuntimeDir, uid, gid)
	if err != nil {
		return []string{abs + " (" + err.Error() + ")"}, nil
	}
	defer func() { _ = d.Close() }()
	names, err := d.Names()
	if err != nil {
		return nil, err
	}
	var kept []string
	for _, n := range names {
		p := l.Path(l.RuntimeDir, n)
		seen, mode, err := securefs.StatNoFollow(l.fsRoot(), l.rel(filepath.Join(l.RuntimeDir, n)), uid)
		if err != nil {
			continue
		}
		if n == l.SocketName && mode&os.ModeSocket != 0 && seen == uid {
			if err := d.Remove(n); err != nil {
				return nil, err
			}
			continue
		}
		if (n == ServeLockName || n == UpdateLockName) && mode.IsRegular() && seen == uid {
			if err := d.Remove(n); err != nil {
				return nil, err
			}
			continue
		}
		why := "unrelated"
		if mode&os.ModeSymlink != 0 {
			why = "symlink"
		} else if mode.IsDir() {
			why = "directory"
		} else if seen != uid {
			why = "not owned by the trusted user"
		}
		kept = append(kept, p+" ("+why+")")
	}
	if len(kept) == 0 {
		_ = removeEmptyDir(l, l.RuntimeDir, uid, gid)
	}
	return kept, nil
}

func removeEmptyDir(l Layout, path string, uid, gid uint32) error {
	d, err := openShared(l, path, uid, gid)
	if err != nil {
		return err
	}
	names, err := d.Names()
	_ = d.Close()
	if err != nil || len(names) > 0 {
		return err
	}
	parent := filepath.Dir(path)
	pd, err := openShared(l, parent, uid, gid)
	if err != nil {
		return err
	}
	defer func() { _ = pd.Close() }()
	return pd.RemoveEmptyChild(filepath.Base(path))
}

// logFiles lists the logs that only a purge removes.
func logFiles(l Layout) []string {
	if l.StderrLog == "" {
		return []string{l.AuditLog}
	}
	return []string{l.AuditLog, l.StderrLog}
}

func audit(l Layout, uid, gid uint32, purge bool) ([]string, error) {
	var notes []string
	// The helper never writes through a link here, so what is behind one is not its log.
	if dir := l.abs(filepath.Dir(l.AuditLog)); purge {
		if st, err := os.Lstat(dir); err == nil && !st.IsDir() {
			return []string{"logs kept: " + dir + " is not a directory"}, nil
		}
	}
	removed := false
	for _, log := range logFiles(l) {
		what := "audit log"
		if log != l.AuditLog {
			what = "error log"
		}
		abs := l.abs(log)
		st, err := os.Lstat(abs)
		if err != nil {
			if !os.IsNotExist(err) {
				return notes, err
			}
			if log == l.AuditLog {
				notes = append(notes, "no audit log at "+abs)
			}
			continue
		}
		if !purge {
			notes = append(notes, what+" kept: "+abs)
			continue
		}
		if !st.Mode().IsRegular() || ownerUID(st) != uid {
			notes = append(notes, "kept: "+abs+" (not the "+what+")")
			continue
		}
		if err := removeLog(l, log, uid, gid); err != nil {
			return notes, err
		}
		notes = append(notes, "removed "+what+" "+abs)
		removed = true
	}
	if removed {
		_ = removeEmptyDir(l, filepath.Dir(l.AuditLog), uid, gid)
	}
	return notes, nil
}

// removeLog opens the directory with EnsureDir because, unlike OpenDir, it
// refuses a link as the last component.
func removeLog(l Layout, log string, uid, gid uint32) error {
	d, _, err := securefs.EnsureDir(l.fsRoot(), l.rel(filepath.Dir(log)), dirWant(uid, gid, false))
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Remove(filepath.Base(log))
}

func owned(l Layout, dir, name string, uid uint32) bool {
	seen, _, err := securefs.StatNoFollow(l.fsRoot(), l.rel(filepath.Join(dir, name)), uid)
	return err == nil && seen == uid
}

func hashFile(f *os.File) (string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeIssues(w io.Writer, issues []helperpolicy.Issue) {
	for _, iss := range issues {
		say(w, "%s: %s\n", iss.Field, iss.Message)
	}
}

func readConfirm(r io.Reader) (string, bool) {
	if r == nil {
		return "", true
	}
	line, err := bufio.NewReader(r).ReadString('\n')
	line = strings.TrimRight(line, "\r\n")
	if err != nil && strings.TrimSpace(line) == "" {
		return "", true
	}
	return strings.TrimSpace(line), false
}

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

func sayln(w io.Writer, args ...any) { _, _ = fmt.Fprintln(w, args...) }

// NotesText joins uninstall notes.
func (r Report) NotesText() string { return strings.Join(r.Notes, "\n") }
