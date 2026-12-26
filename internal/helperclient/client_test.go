//go:build unix

package helperclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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

func silentServer(t *testing.T) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	return sock
}

func TestClientCallStopsWithContext(t *testing.T) {
	sock := silentServer(t)
	for _, name := range []string{"deadline", "cancel"} {
		ctx, cancel := context.WithCancel(context.Background())
		if name == "deadline" {
			ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
		} else {
			time.AfterFunc(200*time.Millisecond, cancel)
		}
		defer cancel()
		started := time.Now()
		_, err := Client{Socket: sock}.Call(ctx, helperserve.Request{Op: helperserve.OpPing})
		if !errors.Is(err, ErrNoResponse) {
			t.Fatalf("%s: err=%v", name, err)
		}
		if d := time.Since(started); d > 5*time.Second {
			t.Fatalf("%s: waited %s", name, d)
		}
	}
}

func TestClientCallDialErrorIsNotNoResponse(t *testing.T) {
	_, err := Client{Socket: filepath.Join(t.TempDir(), "none")}.Call(context.Background(), helperserve.Request{Op: helperserve.OpPing})
	if err == nil || errors.Is(err, ErrNoResponse) {
		t.Fatalf("err=%v", err)
	}
}

// The helper closed the connection before it got anything.
func TestClientCallUnwrittenRequestIsNotSent(t *testing.T) {
	c := Client{Socket: "x", Dial: func(context.Context, string, string) (net.Conn, error) {
		a, b := net.Pipe()
		_ = b.Close()
		return a, nil
	}}
	if _, err := c.Call(context.Background(), helperserve.Request{Op: helperserve.OpStatus}); !errors.Is(err, ErrNotSent) {
		t.Fatalf("got %v", err)
	}
}
