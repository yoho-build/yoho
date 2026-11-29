package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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

// openTsnetGate is openGate for a tsnet Gate.
func (a *app) openTsnetGate() (*remote.Gate, string, error) {
	addr := a.tsnetGateAddr()
	dial := func(ctx context.Context) (net.Conn, error) {
		if tsnetGateDial != nil {
			return tsnetGateDial(ctx, addr)
		}
		return memberTailnet.dial(ctx, addr, a.tsnetClientConfig())
	}
	return remote.NewGateDialer(a.dest.Servers[0], addr, dial, a.cfg.App, a.destName), addr + " (tsnet)", nil
}

// tsnetGateDial, when set, replaces the tailnet dial; tests use it.
var tsnetGateDial func(ctx context.Context, addr string) (net.Conn, error)

// tsnetClientSettings is how this CLI joins the tailnet when the host has
// no running tailscaled.
type tsnetClientSettings struct {
	// Mode: auto (host tailscaled if running, else embedded), host or
	// embedded ($YOHO_TSNET).
	Mode      string
	AuthKey   string
	Ephemeral bool
	Tags      []string
	StateDir  string
	Hostname  string
	// OnAuthURL prints the login URL of an interactive login (once).
	OnAuthURL func(string)
	// Err is a configuration error, reported on first use.
	Err error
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
		s.AuthKey, s.Ephemeral = v, true
	} else if p := a.g.tailscaleAuthKeyFile; p != "" {
		k, err := readAuthKeyFile(p)
		if err != nil {
			s.Err = err
			return s
		}
		s.AuthKey = k
	}
	for _, t := range strings.Split(os.Getenv("YOHO_TSNET_TAGS"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			if err := gate.ValidTailscaleTag(t); err != nil {
				s.Err = fmt.Errorf("YOHO_TSNET_TAGS: %w", err)
				return s
			}
			s.Tags = append(s.Tags, t)
		}
	}
	// An OAuth client secret mints a key for tagged nodes only.
	if strings.HasPrefix(s.AuthKey, "tskey-client-") && len(s.Tags) == 0 {
		s.Tags = []string{"tag:yoho-ci"}
	}
	host, _ := os.Hostname()
	s.Hostname = gate.TsnetHostname(host)
	s.Hostname = "yoho-member-" + strings.TrimPrefix(s.Hostname, gate.TsnetHostnamePrefix)
	if s.Ephemeral {
		s.Hostname = "yoho-ci"
	} else {
		cfg, err := os.UserConfigDir()
		if err != nil || !filepath.IsAbs(cfg) {
			s.Err = fmt.Errorf("no place for this CLI's tailnet node state (%v); set XDG_CONFIG_HOME or HOME, or TS_AUTHKEY for an ephemeral node", err)
			return s
		}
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
	node *tsnode.Node
	host bool
	tmp  string
	err  error
	done bool
}

// dial connects to addr over the tailnet.
func (c *tailnetClient) dial(ctx context.Context, addr string, s tsnetClientSettings) (net.Conn, error) {
	if s.Err != nil {
		return nil, s.Err
	}
	c.mu.Lock()
	if !c.done {
		c.err = c.setup(ctx, s)
		if c.err == nil || ctx.Err() == nil {
			c.done = true
		}
	}
	node, host, err := c.node, c.host, c.err
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if host {
		d := net.Dialer{Timeout: 15 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("%w (through this machine's tailscaled; set gate_address to the Gate node's MagicDNS name or 100.x address if MagicDNS is off)", err)
		}
		return conn, nil
	}
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return node.Dial(dctx, addr)
}

// setup picks the host's tailscaled or starts the embedded node.
func (c *tailnetClient) setup(ctx context.Context, s tsnetClientSettings) error {
	if s.Mode != "embedded" && hostTailscaleRunning(ctx) {
		c.host = true
		return nil
	}
	if s.Mode == "host" {
		return errors.New("YOHO_TSNET=host, but this machine's tailscaled is not running and logged in (`tailscale status`)")
	}
	if !tsnode.Available {
		return fmt.Errorf("%w; start tailscaled on this machine instead", tsnode.ErrUnavailable)
	}
	dir := s.StateDir
	if dir == "" {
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
	c.node = node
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
	c.done, c.err = false, nil
}

// hostTailscaleRunning reports a local tailscaled that is up and logged in.
func hostTailscaleRunning(ctx context.Context) bool {
	bin := tailscaleCLI()
	if bin == "" {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, bin, "status", "--json", "--peers=false").Output()
	if err != nil && len(bytes.TrimSpace(out)) == 0 {
		return false
	}
	var st struct{ BackendState string }
	return json.Unmarshal(out, &st) == nil && st.BackendState == "Running"
}

// tailscaleCLI finds the tailscale CLI, including the macOS app's.
func tailscaleCLI() string {
	if p, err := exec.LookPath("tailscale"); err == nil {
		return p
	}
	for _, p := range []string{"/Applications/Tailscale.app/Contents/MacOS/Tailscale"} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

// tsnetGateHint is the step hint when a tsnet Gate cannot be reached.
func (a *app) tsnetGateHint(addr string) string {
	return "check that the Gate's node is up (`yoho doctor` for the operator), that the tailnet policy grants you tcp:" + strconv.Itoa(gate.DefaultTsnetPort) +
		" on the Gate's tag (tag:yoho-gate unless the operator chose another), and that the operator added you with `yoho access add NAME --tailscale LOGIN` (CI: --tailscale-tag TAG); the CLI dials " + addr +
		" through this machine's tailscaled, or its own node (TS_AUTHKEY, --tailscale-auth-key-file or a login URL)"
}
