package remote

import (
	"context"
	"fmt"
	"net"
	"strconv"
)

// Dialer is a Host that can open network connections from the Server, e.g.
// to probe a container port. addr is host:port as seen from the Server
// (IPv6 bracketed, as net.JoinHostPort writes it).
//
// The ctx bounds only the dial; like net.Dialer, the returned connection
// outlives it. Close the connection when done.
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// ReverseForwarder opens a loopback reverse port forward on the Server
// (127.0.0.1:<port> on the Server -> localAddr on the operator's machine) and
// returns the allocated remote port and an idempotent cancel function.
type ReverseForwarder interface {
	ForwardRemote(ctx context.Context, localAddr string) (port int, cancel func(), err error)
}

var (
	_ Dialer           = (*SSH)(nil)
	_ Dialer           = (*Local)(nil)
	_ ReverseForwarder = (*SSH)(nil)
	_ ReverseForwarder = (*Local)(nil)
)

// Dial opens a connection to addr from Server h. It fails when h cannot dial
// (it does not implement Dialer).
func Dial(ctx context.Context, h Host, network, addr string) (net.Conn, error) {
	d, ok := UnwrapHost(h).(Dialer)
	if !ok {
		return nil, fmt.Errorf("dial %s on Server %s: this connection to the Server cannot open network connections", addr, h.Name())
	}
	return d.DialContext(ctx, network, addr)
}

// DialContext implements Dialer with net.Dialer: Local is the Server.
func (l *Local) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// ForwardRemote implements ReverseForwarder: Local is the Server, so a local
// loopback listener is already reachable on the same port.
func (l *Local) ForwardRemote(_ context.Context, localAddr string) (int, func(), error) {
	host, portStr, err := net.SplitHostPort(localAddr)
	if err != nil {
		return 0, nil, fmt.Errorf("reverse forward %q on %s: %w", localAddr, l.Name(), err)
	}
	if host != "127.0.0.1" && host != "::1" && host != "localhost" {
		return 0, nil, fmt.Errorf("reverse forward %q on %s: loopback address required", localAddr, l.Name())
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return 0, nil, fmt.Errorf("reverse forward %q on %s: invalid port", localAddr, l.Name())
	}
	return port, func() {}, nil
}
