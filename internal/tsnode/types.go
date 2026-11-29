// Package tsnode is Yoho's only door to tailscale.com: an embedded Tailscale
// node (tsnet) for the tsnet Gate (ADR 0023) and for the Member CLI that
// reaches it. Nothing else in Yoho imports tailscale.com, and building with
// -tags notsnet replaces this package with stubs that return ErrUnavailable,
// so the dependency can be left out of a build entirely.
package tsnode

import (
	"errors"
	"net/netip"
	"time"
)

// ErrUnavailable is returned by every call in a build without tsnet.
var ErrUnavailable = errors.New("this yoho was built without tsnet (-tags notsnet); a tsnet Gate needs a yoho built without that tag")

// Config describes one embedded node.
type Config struct {
	// Dir holds the node's state (keys, logs config). Required: tsnet would
	// otherwise pick a directory by itself.
	Dir string
	// Hostname is the node's name on the tailnet (MagicDNS).
	Hostname string
	// AuthKey logs the node in without a browser. It is used only while the
	// node has no state; never logged.
	AuthKey string
	// Tags are advertised for the node (required with an OAuth client
	// secret as AuthKey).
	Tags []string
	// Ephemeral nodes are removed by the control server when they go
	// offline (CI).
	Ephemeral bool
	// Memory keeps the node's state in memory only (ephemeral CI nodes).
	Memory bool
	// ControlURL is the coordination server (default Tailscale's; headscale
	// or a test control server otherwise).
	ControlURL string
	// Logf receives the node's user-facing messages (login URL, state);
	// nil discards them. Debugf receives the verbose backend log.
	Logf   func(format string, args ...any)
	Debugf func(format string, args ...any)
}

// Status is what the node reports about itself.
type Status struct {
	// BackendState: NoState, NeedsLogin, NeedsMachineAuth, Stopped,
	// Starting or Running.
	BackendState string `json:"backend_state"`
	// AuthURL is where a person logs the node in (interactive login).
	AuthURL string   `json:"auth_url,omitempty"`
	Node    string   `json:"node,omitempty"`    // MagicDNS name, without the final dot
	NodeID  string   `json:"node_id,omitempty"` // stable node ID
	IPs     []string `json:"ips,omitempty"`
	Tags    []string `json:"tags,omitempty"`
	// KeyExpiry is when the node key expires; nil when expiry is disabled
	// (the default for tagged nodes).
	KeyExpiry *time.Time `json:"key_expiry,omitempty"`
	Expired   bool       `json:"expired,omitempty"`
	Health    []string   `json:"health,omitempty"`
}

// Running reports a node that is logged in and up.
func (s *Status) Running() bool { return s != nil && s.BackendState == "Running" }

// Identity is who the control server says is on the other end of a
// connection to the node.
type Identity struct {
	// Login is the user's login name; empty for a tagged node, which has
	// no user identity.
	Login  string
	Node   string // MagicDNS name, without the final dot
	NodeID string // stable node ID
	Tags   []string
}

// ParseAddrPort parses "ip:port" into the peer address, for callers that
// only need the IP.
func ParseAddrPort(s string) (netip.Addr, error) {
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		return netip.Addr{}, err
	}
	return ap.Addr().Unmap(), nil
}

// Peer is another node on the tailnet, as this node sees it.
type Peer struct {
	HostName string
	DNSName  string // without the final dot
	NodeID   string
	IPs      []string
	Tags     []string
}
