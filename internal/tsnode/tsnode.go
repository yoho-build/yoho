//go:build !notsnet

package tsnode

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/ipn/store/mem"
	"tailscale.com/tsnet"
)

// Available reports whether this build embeds tsnet.
const Available = true

// Node is an embedded Tailscale node.
type Node struct {
	s     *tsnet.Server
	mu    sync.Mutex
	start bool
}

// New prepares a node; nothing connects until Start, Up, Listen or Dial.
func New(c Config) (*Node, error) {
	if c.Dir == "" {
		return nil, errors.New("tsnode: no state directory")
	}
	s := &tsnet.Server{
		Dir:           c.Dir,
		Hostname:      c.Hostname,
		AuthKey:       c.AuthKey,
		AdvertiseTags: c.Tags,
		Ephemeral:     c.Ephemeral,
		ControlURL:    c.ControlURL,
		UserLogf:      discardIfNil(c.Logf),
		Logf:          discardIfNil(c.Debugf),
	}
	if c.Memory {
		s.Store = new(mem.Store)
	}
	return &Node{s: s}, nil
}

func discardIfNil(f func(string, ...any)) func(string, ...any) {
	if f == nil {
		return func(string, ...any) {}
	}
	return f
}

// Start starts the node in the background (logging in with the auth key,
// or starting an interactive login).
func (n *Node) Start() error {
	n.mu.Lock()
	n.start = true
	n.mu.Unlock()
	return n.s.Start()
}

// Up waits until the node is logged in and running. onAuthURL is called
// once for each new login URL while the node waits for a person to log it
// in (nil: not called).
func (n *Node) Up(ctx context.Context, onAuthURL func(string)) (*Status, error) {
	if err := n.Start(); err != nil {
		return nil, err
	}
	lc, err := n.s.LocalClient()
	if err != nil {
		return nil, err
	}
	seen := ""
	for {
		st, err := lc.StatusWithoutPeers(ctx)
		if err == nil {
			s := convertStatus(st)
			if s.Running() && len(s.IPs) > 0 {
				return s, nil
			}
			if s.AuthURL != "" && s.AuthURL != seen && onAuthURL != nil {
				seen = s.AuthURL
				onAuthURL(s.AuthURL)
			}
		}
		select {
		case <-ctx.Done():
			if err == nil {
				err = ctx.Err()
			}
			return nil, fmt.Errorf("tailnet node did not come up: %w", err)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Status reports the node's state.
func (n *Node) Status(ctx context.Context) (*Status, error) {
	lc, err := n.s.LocalClient()
	if err != nil {
		return nil, err
	}
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil {
		return nil, err
	}
	return convertStatus(st), nil
}

func convertStatus(st *ipnstate.Status) *Status {
	s := &Status{BackendState: st.BackendState, AuthURL: st.AuthURL, Health: st.Health}
	for _, ip := range st.TailscaleIPs {
		s.IPs = append(s.IPs, ip.String())
	}
	if p := st.Self; p != nil {
		s.Node = strings.TrimSuffix(p.DNSName, ".")
		s.NodeID = string(p.ID)
		if p.Tags != nil {
			s.Tags = p.Tags.AsSlice()
		}
		if p.KeyExpiry != nil && !p.KeyExpiry.IsZero() {
			t := *p.KeyExpiry
			s.KeyExpiry = &t
		}
		s.Expired = p.Expired
		if len(s.IPs) == 0 {
			for _, ip := range p.TailscaleIPs {
				s.IPs = append(s.IPs, ip.String())
			}
		}
	}
	return s
}

// Peers lists the other nodes of the tailnet this node can see.
func (n *Node) Peers(ctx context.Context) ([]Peer, error) {
	lc, err := n.s.LocalClient()
	if err != nil {
		return nil, err
	}
	st, err := lc.Status(ctx)
	if err != nil {
		return nil, err
	}
	return convertPeers(st), nil
}

func convertPeers(st *ipnstate.Status) []Peer {
	var out []Peer
	for _, p := range st.Peer {
		if p == nil {
			continue
		}
		pe := Peer{HostName: p.HostName, DNSName: strings.TrimSuffix(p.DNSName, "."), NodeID: string(p.ID)}
		for _, ip := range p.TailscaleIPs {
			pe.IPs = append(pe.IPs, ip.String())
		}
		if p.Tags != nil {
			pe.Tags = p.Tags.AsSlice()
		}
		out = append(out, pe)
	}
	return out
}

// Listen listens for TCP on addr (":7022") on the node's tailnet
// addresses only: the listener lives in the node's own network stack and
// is not reachable from the host's interfaces.
func (n *Node) Listen(addr string) (net.Listener, error) {
	return n.s.Listen("tcp", addr)
}

// Dial connects to addr ("ip:port" of a tailnet peer) through the node's
// own network stack. tsnet dials a known peer's address in its netstack
// and anything else through the host's sockets; a connection that did not
// come from the netstack is refused, so a Gate request never leaves on the
// host's routing table.
func (n *Node) Dial(ctx context.Context, addr string) (net.Conn, error) {
	if _, err := netip.ParseAddrPort(addr); err != nil {
		return nil, fmt.Errorf("tsnode: dial needs ip:port, not %q", addr)
	}
	c, err := n.s.Dial(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if _, ok := c.(*gonet.TCPConn); !ok {
		c.Close()
		return nil, fmt.Errorf("%s is not a peer this tailnet node can reach in its own network stack (tsnet would dial it through the host); refused", addr)
	}
	return c, nil
}

// WhoIs asks the node who owns remoteAddr ("ip:port" of a connection
// accepted on Listen).
func (n *Node) WhoIs(ctx context.Context, remoteAddr string) (*Identity, error) {
	lc, err := n.s.LocalClient()
	if err != nil {
		return nil, err
	}
	r, err := lc.WhoIs(ctx, remoteAddr)
	if err != nil {
		return nil, err
	}
	return identityFrom(r)
}

func identityFrom(r *apitype.WhoIsResponse) (*Identity, error) {
	if r == nil || r.Node == nil {
		return nil, errors.New("no node for this address")
	}
	id := &Identity{
		Node:   strings.TrimSuffix(r.Node.Name, "."),
		NodeID: string(r.Node.StableID),
		Tags:   append([]string(nil), r.Node.Tags...),
	}
	if id.NodeID == "" && r.Node.ID != 0 {
		id.NodeID = strconv.FormatInt(int64(r.Node.ID), 10)
	}
	if len(id.Tags) == 0 && r.UserProfile != nil {
		id.Login = r.UserProfile.LoginName
	}
	if id.Login == "" && len(id.Tags) == 0 {
		return nil, errors.New("the node has neither a user nor tags")
	}
	return id, nil
}

// Close stops the node.
func (n *Node) Close() error {
	n.mu.Lock()
	started := n.start
	n.mu.Unlock()
	if !started {
		return nil
	}
	return n.s.Close()
}
