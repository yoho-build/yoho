//go:build !notsnet

package tsnode

import (
	"context"
	"fmt"
	"net"
	"net/netip"

	"tailscale.com/client/local"
)

// Host is this machine's tailscaled, reached over its LocalAPI (the
// socket `tailscale` itself uses, or the macOS app's local port).
type Host struct {
	lc local.Client
}

// NewHost returns a client of this machine's tailscaled.
func NewHost() *Host { return &Host{} }

// Status reports the host node's state.
func (h *Host) Status(ctx context.Context) (*Status, error) {
	st, err := h.lc.StatusWithoutPeers(ctx)
	if err != nil {
		return nil, err
	}
	return convertStatus(st), nil
}

// Peers lists the tailnet nodes the host node can see.
func (h *Host) Peers(ctx context.Context) ([]Peer, error) {
	st, err := h.lc.Status(ctx)
	if err != nil {
		return nil, err
	}
	return convertPeers(st), nil
}

// WhoIs asks tailscaled who owns addr ("ip:port").
func (h *Host) WhoIs(ctx context.Context, addr string) (*Identity, error) {
	r, err := h.lc.WhoIs(ctx, addr)
	if err != nil {
		return nil, err
	}
	return identityFrom(r)
}

// Dial connects to addr ("ip:port" of a tailnet peer) through tailscaled
// itself, as `tailscale nc` does: tailscaled opens the connection on its
// tailnet transport and hands the stream back over the LocalAPI. When
// tailscaled answers that addr is not a tailnet route ("dial it
// yourself"), the local client would open a plain socket on the host's
// routing table; that connection is refused. The returned conn reports
// addr as its remote address.
func (h *Host) Dial(ctx context.Context, addr string) (net.Conn, error) {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return nil, fmt.Errorf("tsnode: dial needs ip:port, not %q", addr)
	}
	c, err := h.lc.UserDial(ctx, "tcp", ap.Addr().String(), ap.Port())
	if err != nil {
		return nil, err
	}
	if ta, ok := c.RemoteAddr().(*net.TCPAddr); ok && ta.AddrPort().Addr().Unmap() == ap.Addr().Unmap() {
		// The LocalAPI conn's peer is the local socket, never addr: this
		// is the local client's own direct dial.
		c.Close()
		return nil, fmt.Errorf("tailscaled does not route %s over the tailnet; refused to dial it outside the tailnet", addr)
	}
	return &peerConn{Conn: c, remote: net.TCPAddrFromAddrPort(ap)}, nil
}

// peerConn is a LocalAPI stream to a tailnet peer, naming the peer as its
// remote address.
type peerConn struct {
	net.Conn
	remote net.Addr
}

func (c *peerConn) RemoteAddr() net.Addr { return c.remote }
