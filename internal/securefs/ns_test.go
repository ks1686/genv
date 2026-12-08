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
	noPath := filepath.Join(dir, "no")
	if err := os.WriteFile(noPath, []byte("no"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(noPath, 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChainFrom(dir, "no", want); err == nil {
		t.Fatal("foreign-owned file was accepted")
	}
	link := filepath.Join(dir, "slink")
	if err := os.Symlink("ok", link); err != nil {
		t.Fatal(err)
	}
	if err := unix.Lchown(link, 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyChainFrom(dir, "slink", want); err == nil {
		t.Fatal("foreign-owned symlink was accepted")
	}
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
unshare -Um --fork --kill-child bash -c 'echo $BASHPID > "$1"; read -r _ < "$2"; shift 2; mkdir -p /tmp/genv-ns && mount -t tmpfs tmpfs /tmp/genv-ns && export TMPDIR=/tmp/genv-ns && exec "$@"' _ "$pidfile" "$fifo" "$@" &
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
