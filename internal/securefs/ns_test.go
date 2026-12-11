//go:build unix

package securefs

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func attachUserACL(path string, uid uint32) error {
	setfacl, err := exec.LookPath("setfacl")
	if err != nil {
		return err
	}
	cmd := exec.Command(setfacl, "-m", fmt.Sprintf("u:%d:rw", uid), path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	return nil
}

func testForeignOwnerLayout(t *testing.T) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Fatal("namespace did not map the caller to uid 0")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	okPath := filepath.Join(dir, "ok")
	if err := os.WriteFile(okPath, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(okPath, 0, 0); err != nil {
		t.Fatal(err)
	}
	want := Want{UID: 0, GID: 0, Mode: 0o644, Kind: KindFile, ExactMode: true, ExactGID: true}
	if _, err := VerifyChainFrom(dir, "ok", want); err != nil {
		t.Fatalf("uid 0 file: %v", err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	// The testing parent is 0700. uid 1 has to traverse it to create the file.
	if err := os.Chmod(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	noPath := filepath.Join(dir, "no")
	if err := createAsUID(t, noPath, "file", "no"); err != nil {
		if namespaceRefused(err) {
			t.Skipf("this kernel refuses a second uid in the user namespace: %v", err)
		}
		t.Fatalf("create foreign file: %v", err)
	}
	link := filepath.Join(dir, "slink")
	if err := createAsUID(t, link, "symlink", "ok"); err != nil {
		if namespaceRefused(err) {
			t.Skipf("this kernel refuses a second uid in the user namespace: %v", err)
		}
		t.Fatalf("create foreign symlink: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChainFrom(dir, "no", want); err == nil {
		t.Fatal("foreign-owned file was accepted")
	}
	if _, err := VerifyChainFrom(dir, "slink", want); err == nil {
		t.Fatal("foreign-owned symlink was accepted")
	}
}

func createForeignEntry(t *testing.T) {
	t.Helper()
	uid, err := strconv.Atoi(os.Getenv("GENV_HELPER_UID"))
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Setgid(uid); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setuid(uid); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("GENV_HELPER_PATH")
	switch os.Getenv("GENV_HELPER_KIND") {
	case "file":
		if err := os.WriteFile(path, []byte("no"), 0o644); err != nil {
			t.Fatal(err)
		}
	case "symlink":
		if err := os.Symlink(os.Getenv("GENV_HELPER_TARGET"), path); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown kind %q", os.Getenv("GENV_HELPER_KIND"))
	}
}

func createAsUID(t *testing.T, path, kind, target string) error {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=TestR1OwnerMismatch$", "-test.v")
	cmd.Env = append(os.Environ(),
		"GENV_HELPER_NS=1",
		"GENV_HELPER_AS=1",
		"GENV_HELPER_UID=1",
		"GENV_HELPER_PATH="+path,
		"GENV_HELPER_KIND="+kind,
		"GENV_HELPER_TARGET="+target,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		mapb, _ := os.ReadFile("/proc/self/uid_map")
		return fmt.Errorf("%w: %s uid_map=%s", err, out, mapb)
	}
	return nil
}

func namespaceRefused(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "operation not permitted") || strings.Contains(msg, "invalid argument")
}

func runInUserNamespace(t *testing.T, cmd *exec.Cmd) ([]byte, error) {
	t.Helper()
	subuid, err := firstSubID("/etc/subuid")
	if err != nil {
		return nil, err
	}
	subgid, err := firstSubID("/etc/subgid")
	if err != nil {
		return nil, err
	}
	dir := t.TempDir()
	fifo := filepath.Join(dir, "go")
	pidfile := filepath.Join(dir, "pid")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		return nil, err
	}
	script := `set -eu
fifo=$1
pidfile=$2
shift 2
unshare -U --fork --kill-child bash -c 'echo $BASHPID > "$1"; read -r _ < "$2"; shift 2; exec "$@"' _ "$pidfile" "$fifo" "$@" &
child=$!
for _ in $(seq 1 100); do
  if [ -s "$pidfile" ]; then
    break
  fi
  sleep 0.05
done
pid=$(cat "$pidfile")
newuidmap "$pid" 0 ` + strconv.Itoa(os.Getuid()) + ` 1 1 ` + strconv.Itoa(subuid) + ` 1
newgidmap "$pid" 0 ` + strconv.Itoa(os.Getgid()) + ` 1 1 ` + strconv.Itoa(subgid) + ` 1
echo go > "$fifo"
wait "$child"
`
	args := append([]string{"-c", script, "bash", fifo, pidfile}, cmd.Args...)
	c := exec.Command("bash", args...)
	c.Env = cmd.Env
	return c.CombinedOutput()
}

func firstSubID(path string) (int, error) {
	u, err := user.Current()
	if err != nil {
		return 0, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) != 3 {
			continue
		}
		if fields[0] == u.Username || fields[0] == u.Uid {
			return strconv.Atoi(fields[1])
		}
	}
	return 0, fmt.Errorf("no subordinate id in %s", path)
}
