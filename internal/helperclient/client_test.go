//go:build unix

package helperclient

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/ks1686/genv/internal/helperserve"
)

func TestClientCall(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = bufio.NewReader(conn).ReadBytes('\n')
		resp := helperserve.Response{V: 1, OK: true, Result: helperserve.ResultPong, Op: helperserve.OpPing}
		b, _ := json.Marshal(resp)
		_, _ = conn.Write(append(b, '\n'))
	}()

	cli := Client{Socket: sock, Timeout: 2 * time.Second}
	got, err := cli.Call(context.Background(), helperserve.Request{Op: helperserve.OpPing})
	if err != nil {
		t.Fatal(err)
	}
	if !got.OK || got.Result != helperserve.ResultPong {
		t.Fatalf("%+v", got)
	}
}
