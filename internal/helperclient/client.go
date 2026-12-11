//go:build unix

// Package helperclient dials the privileged update helper socket.
// Part 2 uses it for serve tests; part 3 wires the unattended worker.
package helperclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"time"

	"github.com/ks1686/genv/internal/helperserve"
)

// Client talks to a helperserve socket.
type Client struct {
	Socket  string
	Timeout time.Duration
	Dial    func(ctx context.Context, network, address string) (net.Conn, error)
}

// Call sends one request and reads one response.
func (c Client) Call(ctx context.Context, req helperserve.Request) (helperserve.Response, error) {
	if req.V == 0 {
		req.V = helperserve.ProtocolVersion
	}
	timeout := c.Timeout
	if timeout <= 0 {
		// Package upgrades commonly exceed 30s; leave Timeout unset for the default.
		timeout = 10 * time.Minute
	}
	dial := c.Dial
	if dial == nil {
		dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			var d net.Dialer
			d.Timeout = timeout
			return d.DialContext(ctx, network, address)
		}
	}
	conn, err := dial(ctx, "unix", c.Socket)
	if err != nil {
		return helperserve.Response{}, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	body, err := json.Marshal(req)
	if err != nil {
		return helperserve.Response{}, err
	}
	if _, err := conn.Write(append(body, '\n')); err != nil {
		return helperserve.Response{}, err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return helperserve.Response{}, err
	}
	var resp helperserve.Response
	if err := json.Unmarshal(line, &resp); err != nil {
		return helperserve.Response{}, fmt.Errorf("decode response: %w", err)
	}
	return resp, nil
}
