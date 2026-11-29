package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/secrets"
	"github.com/yoho-build/yoho/internal/tsnode"
)

// The Member side of a tsnet Gate (ADR 0023): a plain TCP connection to
// yoho-gate-<server>:7022 over the tailnet, through the host's tailscaled
// when it is up, else through an embedded tsnet node of this CLI.

// tsnetGate reports whether Members reach the Gate through its own node.
func (a *app) tsnetGate() bool { return a.dest.GateNetwork == gate.NetworkTsnet }

// tsnetGateAddr is host:port of the tsnet Gate: gate_address (port 7022
// unless it names one), else gate_tsnet_hostname, else yoho-gate-<server>.
func (a *app) tsnetGateAddr() string {
	if addr := a.dest.GateAddress; addr != "" {
		if _, _, err := net.SplitHostPort(addr); err == nil {
			return addr
		}
		return net.JoinHostPort(strings.Trim(addr, "[]"), strconv.Itoa(gate.DefaultTsnetPort))
	}
	return net.JoinHostPort(a.tsnetHostname(), strconv.Itoa(gate.DefaultTsnetPort))
}

// tsnetHostname is the Gate node's hostname: gate_tsnet_hostname, else
// yoho-gate-<server>.
func (a *app) tsnetHostname() string {
	if a.dest.GateTsnetHostname != "" {
		return a.dest.GateTsnetHostname
	}
	return gate.TsnetHostname(a.dest.Servers[0])
}

// tsnetTag is the tag the Gate's node must carry: gate_tsnet_tag, else
// tag:yoho-gate.
func (a *app) tsnetTag() string {
	if a.dest.GateTsnetTag != "" {
		return a.dest.GateTsnetTag
	}
	return gate.DefaultTsnetTag
}

// openTsnetGate is openGate for a tsnet Gate. Each call resolves the Gate
// among the tailnet's peers (by name, and it must carry the Gate tag) and
// dials that peer's tailnet address, never a name the system resolver
// might answer from elsewhere.
func (a *app) openTsnetGate() (*remote.Gate, string, error) {
	addr := a.tsnetGateAddr()
	tag := a.tsnetTag()
	dial := func(ctx context.Context) (net.Conn, error) {
		path := tsnetPathOverride
		if path == nil {
			p, err := memberTailnet.path(ctx, a.tsnetClientConfig())
			if err != nil {
				return nil, err
			}
			path = p
		}
		return dialTsnetGate(ctx, path, addr, tag)
	}
	return remote.NewGateDialer(a.dest.Servers[0], addr, dial, a.cfg.App, a.destName), addr + " (tsnet)", nil
}

// tailnetPath is a way onto the tailnet: this machine's tailscaled or the
// CLI's own node. Dial connects over the tailnet transport only (never the
// host's routing table) and the conn names the peer as its remote
// address; WhoIs asks the same node who owns an address.
type tailnetPath interface {
	Peers(ctx context.Context) ([]tsnode.Peer, error)
	Dial(ctx context.Context, addr string) (net.Conn, error)
	WhoIs(ctx context.Context, addr string) (*tsnode.Identity, error)
}

// tsnetPathOverride, when set, replaces the tailnet path; tests use it.
var tsnetPathOverride tailnetPath

// dialTsnetGate finds the Gate's peer and dials its tailnet address. The
// connection is bound to that peer: before dialing and again on the
// connected remote address, before any request byte is sent, the node
// must say the address belongs to the selected node and that node carries
// the Gate tag. Anything else fails closed.
func dialTsnetGate(ctx context.Context, path tailnetPath, addr, tag string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	peers, err := path.Peers(pctx)
	if err != nil {
		return nil, fmt.Errorf("list the tailnet's nodes: %w", err)
	}
	peer, err := pickGatePeer(peers, host, tag)
	if err != nil {
		return nil, err
	}
	ip := gatePeerIP(peer, host)
	target := net.JoinHostPort(ip, port)
	if err := confirmGatePeer(pctx, path, target, peer, tag); err != nil {
		return nil, err
	}
	dctx, cancel2 := context.WithTimeout(ctx, 30*time.Second)
	defer cancel2()
	conn, err := path.Dial(dctx, target)
	if err != nil {
		return nil, err
	}
	remoteAddr := conn.RemoteAddr().String()
	if ra, err := netip.ParseAddrPort(remoteAddr); err != nil || ra.Addr().Unmap().String() != netip.MustParseAddr(ip).Unmap().String() {
		conn.Close()
		return nil, fmt.Errorf("the connection to the Gate %s came back from %s, not %s; refused", peer.DNSName, remoteAddr, target)
	}
	if err := confirmGatePeer(dctx, path, remoteAddr, peer, tag); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// gatePeerIP is the address to dial: an IP literal in gate_address as
// given (IPv6 stays IPv6), else the peer's IPv4 address if it has one.
func gatePeerIP(peer tsnode.Peer, host string) string {
	if a, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return a.Unmap().String()
	}
	ip := peer.IPs[0]
	for _, p := range peer.IPs {
		if a, err := netip.ParseAddr(p); err == nil && a.Is4() {
			ip = p
			break
		}
	}
	return ip
}

// confirmGatePeer asks the tailnet node who owns addr: it must be the
// selected peer (same stable node ID) and carry the Gate tag.
func confirmGatePeer(ctx context.Context, path tailnetPath, addr string, peer tsnode.Peer, tag string) error {
	if peer.NodeID == "" {
		return fmt.Errorf("the tailnet node %s has no node ID, so it cannot be confirmed as the Gate; refused", peer.DNSName)
	}
	id, err := path.WhoIs(ctx, addr)
	if err != nil {
		return fmt.Errorf("cannot confirm that %s is the Gate %s (WhoIs: %v); refused", addr, peer.DNSName, err)
	}
	if id.NodeID != peer.NodeID {
		return fmt.Errorf("%s belongs to tailnet node %s (%s), not the Gate %s (%s); refused", addr, id.Node, id.NodeID, peer.DNSName, peer.NodeID)
	}
	if !slices.Contains(id.Tags, tag) {
		return fmt.Errorf("the tailnet node at %s does not carry %s (tags: %s); refused", addr, tag, strings.Join(orNone(id.Tags), ","))
	}
	return nil
}

// pickGatePeer returns the one tailnet peer named host (its MagicDNS
// name, the first label of it, its hostname, or one of its addresses)
// that carries tag. Anything else fails closed.
func pickGatePeer(peers []tsnode.Peer, host, tag string) (tsnode.Peer, error) {
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	ip, ipErr := netip.ParseAddr(host)
	var named, tagged []tsnode.Peer
	for _, p := range peers {
		match := false
		if ipErr == nil {
			for _, s := range p.IPs {
				if a, err := netip.ParseAddr(s); err == nil && a.Unmap() == ip.Unmap() {
					match = true
				}
			}
		} else {
			dns := strings.ToLower(p.DNSName)
			first, _, _ := strings.Cut(dns, ".")
			match = dns == host || first == host || strings.EqualFold(p.HostName, host) && dns == ""
		}
		if !match || len(p.IPs) == 0 {
			continue
		}
		named = append(named, p)
		if slices.Contains(p.Tags, tag) {
			tagged = append(tagged, p)
		}
	}
	switch {
	case len(tagged) == 1:
		return tagged[0], nil
	case len(tagged) > 1:
		var names []string
		for _, p := range tagged {
			names = append(names, p.DNSName)
		}
		return tsnode.Peer{}, fmt.Errorf("several tailnet nodes named %s carry %s (%s); set gate_address to the Gate node's MagicDNS name", host, tag, strings.Join(names, ", "))
	case len(named) > 0:
		return tsnode.Peer{}, fmt.Errorf("the tailnet node %s does not carry %s (tags: %s), so it is not trusted as the Gate; set gate_tsnet_tag if the operator chose another tag", named[0].DNSName, tag, strings.Join(orNone(named[0].Tags), ","))
	}
	return tsnode.Peer{}, fmt.Errorf("no node named %s on the tailnet this machine is on (is the Gate's node up, and does the tailnet policy let you see it?)", host)
}

// tsnetClientSettings is how this CLI joins the tailnet.
type tsnetClientSettings struct {
	// Mode: auto (host tailscaled if running, else embedded), host or
	// embedded ($YOHO_TSNET). An explicit embedded setting (TS_AUTHKEY,
	// --tailscale-auth-key-file, YOHO_TSNET_TAGS, TS_CONTROL_URL) makes
	// auto embedded.
	Mode      string
	Explicit  bool
	AuthKey   string
	Ephemeral bool
	Tags      []string
	StateDir  string
	// StateErr is why there is no state dir; it matters only for an
	// embedded node that is not ephemeral.
	StateErr error
	Hostname string
	// OnAuthURL prints the login URL of an interactive login (once).
	OnAuthURL func(string)
	// Err is a configuration error, reported on first use.
	Err error
}

// memberHostname is this machine's node name: yoho-member-<host>, one DNS
// label of at most 63 characters.
func memberHostname(host string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(host) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	h := b.String()
	for strings.Contains(h, "--") {
		h = strings.ReplaceAll(h, "--", "-")
	}
	h = strings.Trim(h, "-")
	if h == "" {
		return "yoho-member"
	}
	h = "yoho-member-" + h
	if len(h) > 63 {
		h = strings.TrimRight(h[:63], "-")
	}
	return h
}

// tsnetClientConfig reads the settings: TS_AUTHKEY from the environment
// (an ephemeral node: CI), else the --tailscale-auth-key-file, else an
// interactive login whose URL is printed once; state under
// <user config dir>/yoho/tsnet (0700) unless the node is ephemeral.
func (a *app) tsnetClientConfig() tsnetClientSettings {
	s := tsnetClientSettings{Mode: strings.TrimSpace(os.Getenv("YOHO_TSNET"))}
	switch s.Mode {
	case "", "auto", "host", "embedded":
	default:
		s.Err = fmt.Errorf("YOHO_TSNET=%q must be auto, host or embedded", s.Mode)
		return s
	}
	if v := strings.TrimSpace(os.Getenv("TS_AUTHKEY")); v != "" {
		s.AuthKey, s.Ephemeral, s.Explicit = v, true, true
	} else if p := a.g.tailscaleAuthKeyFile; p != "" {
		k, err := readAuthKeyFile(p)
		if err != nil {
			s.Err = err
			return s
		}
		s.AuthKey, s.Explicit = k, true
	}
	if strings.TrimSpace(os.Getenv("TS_CONTROL_URL")) != "" {
		s.Explicit = true
	}
	for _, t := range strings.Split(os.Getenv("YOHO_TSNET_TAGS"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			if err := gate.ValidTailscaleTag(t); err != nil {
				s.Err = fmt.Errorf("YOHO_TSNET_TAGS: %w", err)
				return s
			}
			s.Tags, s.Explicit = append(s.Tags, t), true
		}
	}
	if s.Mode == "host" && s.Explicit {
		s.Err = errors.New("YOHO_TSNET=host uses this machine's tailscaled, but TS_AUTHKEY, --tailscale-auth-key-file, YOHO_TSNET_TAGS or TS_CONTROL_URL asks for Yoho's own node; unset one of them")
		return s
	}
	// An OAuth client secret mints a key for tagged nodes only.
	if strings.HasPrefix(s.AuthKey, "tskey-client-") && len(s.Tags) == 0 {
		s.Tags = []string{"tag:yoho-ci"}
	}
	host, _ := os.Hostname()
	s.Hostname = memberHostname(host)
	if s.Ephemeral {
		s.Hostname = "yoho-ci"
	} else if cfg, err := os.UserConfigDir(); err != nil || !filepath.IsAbs(cfg) {
		s.StateErr = fmt.Errorf("no place for this CLI's tailnet node state (%v); set XDG_CONFIG_HOME or HOME, or TS_AUTHKEY for an ephemeral node", err)
	} else {
		s.StateDir = filepath.Join(cfg, "yoho", "tsnet")
	}
	ui := a.ui
	s.OnAuthURL = func(u string) {
		ui.Warn("this machine is not on the tailnet: log Yoho's own tailnet node in at %s (or set TS_AUTHKEY, or start tailscaled)", u)
	}
	return s
}

// readAuthKeyFile reads a Tailscale auth key from a file (trimmed); the
// key never goes through argv.
func readAuthKeyFile(p string) (string, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("--tailscale-auth-key-file: %w", err)
	}
	k := strings.TrimSpace(string(b))
	if k == "" || strings.ContainsAny(k, " \t\r\n") {
		return "", fmt.Errorf("--tailscale-auth-key-file %s must hold one auth key", p)
	}
	return k, nil
}

// memberTailnet is this process's way onto the tailnet, chosen once.
var memberTailnet tailnetClient

type tailnetClient struct {
	mu   sync.Mutex
	p    tailnetPath
	node *tsnode.Node
	tmp  string
	err  error
	done bool
}

// path picks the tailnet path once per process.
func (c *tailnetClient) path(ctx context.Context, s tsnetClientSettings) (tailnetPath, error) {
	if s.Err != nil {
		return nil, s.Err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.done {
		c.err = c.setup(ctx, s)
		if c.err == nil || ctx.Err() == nil {
			c.done = true
		}
	}
	return c.p, c.err
}

// setup picks the host's tailscaled or starts the embedded node.
func (c *tailnetClient) setup(ctx context.Context, s tsnetClientSettings) error {
	if s.Mode == "host" || s.Mode != "embedded" && !s.Explicit {
		host := tsnode.NewHost()
		if hostTailscaleRunning(ctx, host) {
			c.p = hostTailnet{host}
			return nil
		}
		if s.Mode == "host" {
			if !tsnode.Available {
				return fmt.Errorf("YOHO_TSNET=host: %w", tsnode.ErrUnavailable)
			}
			return errors.New("YOHO_TSNET=host, but this machine's tailscaled is not running and logged in (`tailscale status`)")
		}
	}
	if !tsnode.Available {
		return fmt.Errorf("%w; start tailscaled on this machine instead", tsnode.ErrUnavailable)
	}
	dir := s.StateDir
	if !s.Ephemeral && s.StateErr != nil {
		return s.StateErr
	}
	if s.Ephemeral {
		tmp, err := os.MkdirTemp("", "yoho-tsnet-")
		if err != nil {
			return err
		}
		c.tmp, dir = tmp, tmp
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	node, err := tsnode.New(tsnode.Config{Dir: dir, Hostname: s.Hostname, AuthKey: s.AuthKey, Tags: s.Tags, Ephemeral: s.Ephemeral, Memory: s.Ephemeral})
	if err != nil {
		return err
	}
	uctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if _, err := node.Up(uctx, s.OnAuthURL); err != nil {
		node.Close()
		return errors.New(secrets.RedactTailscaleKeys(err.Error()))
	}
	c.node, c.p = node, node
	return nil
}

// close stops the embedded node, if any, and removes an ephemeral node's
// temporary state.
func (c *tailnetClient) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.node != nil {
		c.node.Close()
		c.node = nil
	}
	if c.tmp != "" {
		os.RemoveAll(c.tmp)
		c.tmp = ""
	}
	c.p, c.done, c.err = nil, false, nil
}

// hostTailnet is this machine's tailscaled, over its LocalAPI: peers,
// WhoIs and dials (through tailscaled's own transport, as `tailscale nc`).
type hostTailnet struct{ *tsnode.Host }

// hostTailscaleRunning reports a local tailscaled that is up and logged in.
func hostTailscaleRunning(ctx context.Context, h *tsnode.Host) bool {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	st, err := h.Status(cctx)
	return err == nil && st.Running()
}

// tsnetGateHint is the step hint when a tsnet Gate cannot be reached.
func (a *app) tsnetGateHint(addr string) string {
	return "check that the Gate's node is up (`yoho doctor` for the operator), that the tailnet policy grants you tcp:" + strconv.Itoa(gate.DefaultTsnetPort) +
		" on the Gate's tag (" + a.tsnetTag() + "), and that the operator added you with `yoho access add NAME --tailscale LOGIN` (CI: --tailscale-tag TAG); the CLI dials " + addr +
		" through this machine's tailscaled, or its own node (TS_AUTHKEY, --tailscale-auth-key-file or a login URL)"
}
