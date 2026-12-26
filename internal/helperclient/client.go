//go:build unix

// Package helperclient dials the privileged update helper socket.
// Part 2 uses it for serve tests; part 3 wires the unattended worker.
package helperclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/ks1686/genv/internal/helperserve"
)

// ErrNotSent means the helper was not reached, so it did nothing.
var ErrNotSent = errors.New("helper not reached")

// ErrNoResponse means the request was sent but no answer was read. The helper
// may still be working on it, so the outcome is unknown.
var ErrNoResponse = errors.New("no response from the helper")

// Client talks to a helperserve socket.
type Client struct {
	Socket  string
	Timeout time.Duration
	Dial    func(ctx context.Context, network, address string) (net.Conn, error)
}

// Call sends one request and reads one response. It stops waiting when ctx ends
// or after Timeout, whichever comes first. The helper is not interrupted.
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
		return helperserve.Response{}, fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	defer func() { _ = conn.Close() }()
	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	body, err := json.Marshal(req)
	if err != nil {
		return helperserve.Response{}, err
	}
	if n, err := conn.Write(append(body, '\n')); err != nil {
		if n == 0 {
			err = fmt.Errorf("%w: %w", ErrNotSent, err)
		}
		return helperserve.Response{}, err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return helperserve.Response{}, fmt.Errorf("%w: %w", ErrNoResponse, err)
	}
	var resp helperserve.Response
	if err := json.Unmarshal(line, &resp); err != nil {
		return helperserve.Response{}, fmt.Errorf("decode response: %w", err)
	}
	return resp, nil
}
