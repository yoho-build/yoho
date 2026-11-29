//go:build notsnet

package tsnode

import (
	"context"
	"net"
)

// Available reports whether this build embeds tsnet.
const Available = false

// Node is a stand-in: every call returns ErrUnavailable.
type Node struct{}

// New returns ErrUnavailable.
func New(Config) (*Node, error) { return nil, ErrUnavailable }

// Start returns ErrUnavailable.
func (*Node) Start() error { return ErrUnavailable }

// Up returns ErrUnavailable.
func (*Node) Up(context.Context, func(string)) (*Status, error) { return nil, ErrUnavailable }

// Status returns ErrUnavailable.
func (*Node) Status(context.Context) (*Status, error) { return nil, ErrUnavailable }

// Listen returns ErrUnavailable.
func (*Node) Listen(string) (net.Listener, error) { return nil, ErrUnavailable }

// Dial returns ErrUnavailable.
func (*Node) Dial(context.Context, string) (net.Conn, error) { return nil, ErrUnavailable }

// WhoIs returns ErrUnavailable.
func (*Node) WhoIs(context.Context, string) (*Identity, error) { return nil, ErrUnavailable }

// Close does nothing.
func (*Node) Close() error { return nil }

// Peers returns ErrUnavailable.
func (*Node) Peers(context.Context) ([]Peer, error) { return nil, ErrUnavailable }

// Host is this machine's tailscaled; unavailable without tsnet.
type Host struct{}

// NewHost returns a Host whose calls return ErrUnavailable.
func NewHost() *Host { return &Host{} }

func (*Host) Status(context.Context) (*Status, error)          { return nil, ErrUnavailable }
func (*Host) Peers(context.Context) ([]Peer, error)            { return nil, ErrUnavailable }
func (*Host) WhoIs(context.Context, string) (*Identity, error) { return nil, ErrUnavailable }
func (*Host) Dial(context.Context, string) (net.Conn, error)   { return nil, ErrUnavailable }
