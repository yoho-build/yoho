package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/remote"
)

// Gate networks (ADR 0022). public: Members reach the Gate over OpenSSH
// with a restricted key (ADR 0011). tailscale: OpenSSH serves the Gate user
// only to tailnet peers, and the Member's tailnet identity is the credential.
const (
	NetworkPublic    = "public"
	NetworkTailscale = "tailscale"
)

// ViaTailscale is `yoho gate --via tailscale`, the ForceCommand sshd runs
// for the Gate user when a tailnet peer connects to a tailnet address.
const ViaTailscale = "tailscale"

// DefaultWhoisTimeout bounds `tailscale whois`.
const DefaultWhoisTimeout = 5 * time.Second

// TailscaleIdentity is who tailscaled says is on the other end of a
// connection, as recorded in audit.log.
type TailscaleIdentity struct {
	// Login is the user's login name; tagged nodes have no user identity.
	Login  string   `json:"login,omitempty"`
	Node   string   `json:"node,omitempty"`
	NodeID string   `json:"node_id,omitempty"`
	Tags   []string `json:"tags,omitempty"`
}

// String names the identity for messages: the tags of a tagged node, else
// the user login, with the node name.
func (id *TailscaleIdentity) String() string {
	who := id.Login
	if len(id.Tags) > 0 {
		who = strings.Join(id.Tags, ",")
	}
	if id.Node != "" {
		who += " on " + id.Node
	}
	return who
}

// WhoisFunc asks tailscaled who owns a tailnet address.
type WhoisFunc func(ctx context.Context, addr netip.Addr) (*TailscaleIdentity, error)

// tailnetPrefixes are the addresses tailscaled assigns: the CGNAT range
// and Tailscale's IPv6 ULA prefix.
var tailnetPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fd7a:115c:a1e0::/48"),
}

// TailnetAddr reports whether a is a Tailscale node address.
func TailnetAddr(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range tailnetPrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// ConnAddrs reads the peer and local address of the SSH session from
// SSH_CONNECTION ("peer port local port"), which sshd sets.
func ConnAddrs(getenv func(string) string) (peer, local netip.Addr, err error) {
	f := strings.Fields(getenv("SSH_CONNECTION"))
	if len(f) == 0 {
		return peer, local, errors.New("no client address (SSH_CONNECTION is not set)")
	}
	if len(f) != 4 {
		return peer, local, fmt.Errorf("SSH_CONNECTION %q is not \"peer port local port\"", getenv("SSH_CONNECTION"))
	}
	if peer, err = netip.ParseAddr(f[0]); err != nil {
		return peer, local, fmt.Errorf("SSH_CONNECTION has no valid client address (%q)", f[0])
	}
	if local, err = netip.ParseAddr(f[2]); err != nil {
		return peer, local, fmt.Errorf("SSH_CONNECTION has no valid local address (%q)", f[2])
	}
	return peer.Unmap(), local.Unmap(), nil
}

// ServerNode is the Server's own tailnet node.
type ServerNode struct {
	IPs    []netip.Addr
	NodeID string
	// RunSSH: Tailscale SSH is on. It then answers tailnet port 22 itself,
	// skipping sshd's ForceCommand, so a tailnet Gate refuses to serve.
	// RunSSHKnown is false when tailscaled's prefs could not be read.
	RunSSH      bool
	RunSSHKnown bool
}

// SelfFunc describes the Server's own tailnet node.
type SelfFunc func(ctx context.Context) (*ServerNode, error)

// ParseServerNode reads `tailscale status --json --peers=false` and
// `tailscale debug prefs` (empty or unreadable prefs: RunSSH unknown).
func ParseServerNode(status, prefs []byte) (*ServerNode, error) {
	var st struct {
		BackendState string
		Self         *struct {
			ID           string
			TailscaleIPs []string
		}
	}
	if err := json.Unmarshal(status, &st); err != nil {
		return nil, fmt.Errorf("tailscale status: %w", err)
	}
	if st.BackendState != "Running" || st.Self == nil {
		return nil, fmt.Errorf("tailscale is %s, not logged in", strings.ToLower(st.BackendState))
	}
	n := &ServerNode{NodeID: st.Self.ID}
	for _, s := range st.Self.TailscaleIPs {
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("tailscale status: %q is not an address", s)
		}
		n.IPs = append(n.IPs, a.Unmap())
	}
	if len(n.IPs) == 0 {
		return nil, errors.New("tailscale status: the Server has no tailnet address")
	}
	var p struct{ RunSSH *bool }
	if json.Unmarshal(prefs, &p) == nil && p.RunSSH != nil {
		n.RunSSH, n.RunSSHKnown = *p.RunSSH, true
	}
	return n, nil
}

// TailscaleSelf runs `tailscale status --json --peers=false` and `tailscale
// debug prefs` (no shell).
func TailscaleSelf(ctx context.Context) (*ServerNode, error) {
	bin, err := exec.LookPath("tailscale")
	if err != nil {
		return nil, errors.New("the tailscale CLI is not installed on the Server")
	}
	status, err := exec.CommandContext(ctx, bin, "status", "--json", "--peers=false").Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("tailscale status timed out")
		}
		return nil, fmt.Errorf("tailscale status: %v", err)
	}
	prefs, _ := exec.CommandContext(ctx, bin, "debug", "prefs").Output()
	return ParseServerNode(status, prefs)
}

// tailnetGuard refuses to serve a tailnet Gate unless tailscaled is up and
// Tailscale SSH is confirmed off: with it on, tailscaled answers port 22
// for the Gate user with a shell, and that shell could run the Gate with a
// forged SSH_CONNECTION.
func tailnetGuard(ctx context.Context, o Options) (*ServerNode, error) {
	self := o.Self
	if self == nil {
		self = TailscaleSelf
	}
	timeout := o.WhoisTimeout
	if timeout <= 0 {
		timeout = DefaultWhoisTimeout
	}
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	node, err := self(sctx)
	if err != nil {
		return nil, denied("cannot read the Server's tailnet node: "+err.Error(),
			"the operator checks tailscaled on the Server (`tailscale status`); the Gate refuses everyone while it cannot")
	}
	if !node.RunSSHKnown || node.RunSSH {
		why := "Tailscale SSH is on"
		if !node.RunSSHKnown {
			why = "cannot confirm that Tailscale SSH is off"
		}
		return nil, denied(why+", so this tailnet Gate refuses to serve",
			"the operator runs `tailscale set --ssh=false` on the Server")
	}
	return node, nil
}

// ParseWhois reads `tailscale whois --json`.
func ParseWhois(b []byte) (*TailscaleIdentity, error) {
	var r struct {
		Node *struct {
			ID       int64    `json:"ID"`
			StableID string   `json:"StableID"`
			Name     string   `json:"Name"`
			Tags     []string `json:"Tags"`
		} `json:"Node"`
		UserProfile *struct {
			LoginName string `json:"LoginName"`
		} `json:"UserProfile"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("tailscale whois: %w", err)
	}
	if r.Node == nil {
		return nil, errors.New("tailscale whois: no node for this address")
	}
	id := &TailscaleIdentity{Node: strings.TrimSuffix(r.Node.Name, "."), NodeID: r.Node.StableID, Tags: r.Node.Tags}
	if id.NodeID == "" && r.Node.ID != 0 {
		id.NodeID = strconv.FormatInt(r.Node.ID, 10)
	}
	if r.UserProfile != nil && len(id.Tags) == 0 {
		id.Login = r.UserProfile.LoginName
	}
	if id.Login == "" && len(id.Tags) == 0 {
		return nil, errors.New("tailscale whois: the node has neither a user nor tags")
	}
	return id, nil
}

// TailscaleWhois runs `tailscale whois --json ADDR` (no shell), which asks
// the local tailscaled through its LocalAPI.
func TailscaleWhois(ctx context.Context, addr netip.Addr) (*TailscaleIdentity, error) {
	bin, err := exec.LookPath("tailscale")
	if err != nil {
		return nil, errors.New("the tailscale CLI is not installed on the Server")
	}
	var out, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "whois", "--json", addr.String())
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("tailscale whois timed out")
		}
		return nil, fmt.Errorf("tailscale whois %s: %v: %s", addr, err, truncate(strings.TrimSpace(stderr.String()), 200))
	}
	return ParseWhois(out.Bytes())
}

var (
	// A login: a user name, optionally @domain; headscale logins may have
	// no domain (alice, alice@). No spaces, quotes or control characters.
	tailscaleLoginRe = regexp.MustCompile(`^[A-Za-z0-9._%+-]+(@[A-Za-z0-9._-]*)?$`)
	tailscaleTagRe   = regexp.MustCompile(`^tag:[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
)

// ValidTailscaleLogin checks a members.yml `tailscale` selector.
func ValidTailscaleLogin(s string) error {
	if len(s) > 256 || !tailscaleLoginRe.MatchString(s) {
		return fmt.Errorf("invalid Tailscale login %q (e.g. alice@example.com, alice@github or a headscale user name)", s)
	}
	return nil
}

// ValidTailscaleTag checks a members.yml `tailscale_tag` selector.
func ValidTailscaleTag(s string) error {
	if !tailscaleTagRe.MatchString(s) {
		return fmt.Errorf("invalid Tailscale tag %q (e.g. tag:yoho-ci)", s)
	}
	return nil
}

// matches reports whether mem's selectors select id. A tagged node is
// identified by its tags only (Tailscale gives it no user); an untagged
// node by its user's login.
func (mem Member) matches(id *TailscaleIdentity) bool {
	if len(id.Tags) > 0 {
		return mem.TailscaleTag != "" && slices.Contains(id.Tags, mem.TailscaleTag)
	}
	return mem.Tailscale != "" && strings.EqualFold(mem.Tailscale, id.Login)
}

// MatchTailscale returns the one Member whose selector matches id. None, or
// more than one, is refused.
func (m *Members) MatchTailscale(id *TailscaleIdentity) (string, error) {
	var hits []string
	for _, name := range sortedKeys(m.Members) {
		if m.Members[name].matches(id) {
			hits = append(hits, name)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		hint := "ask the operator to run `yoho access add NAME --tailscale " + id.Login + "`"
		if len(id.Tags) > 0 {
			hint = "ask the operator to run `yoho access add NAME --tailscale-tag " + id.Tags[0] + "`"
		}
		return "", denied("Tailscale identity "+id.String()+" is not a Member here", hint)
	}
	return "", denied("Tailscale identity "+id.String()+" matches several Members ("+strings.Join(hits, ", ")+")",
		"the operator gives each Member a selector no other Member shares (`yoho access ls`)")
}

// identifyTailscale resolves the Member of a tailnet connection: the peer
// must be a tailnet address other than the Server's own, the connection
// must have arrived on one of the Server's tailnet addresses, tailscaled
// must know the peer as a node other than the Server, and exactly one
// Member of the App Destination must match. Anything else fails closed. It
// returns the members.yml snapshot it matched against.
func identifyTailscale(ctx context.Context, o Options, node *ServerNode, req *remote.GateRequest) (*TailscaleIdentity, string, *Members, error) {
	const hint = "this Gate accepts Members only from the tailnet: connect to the Server's tailnet name or 100.x address"
	addr, local, err := ConnAddrs(o.Getenv)
	if err != nil {
		return nil, "", nil, denied(err.Error(), hint)
	}
	if !TailnetAddr(addr) {
		return nil, "", nil, denied("connection from "+addr.String()+" did not come from the tailnet", hint)
	}
	if slices.Contains(node.IPs, addr) {
		return nil, "", nil, denied("connection from "+addr.String()+" came from the Server itself", "connect from your own device on the tailnet")
	}
	if !slices.Contains(node.IPs, local) {
		return nil, "", nil, denied("connection to "+local.String()+" did not arrive on the Server's tailnet address", hint)
	}
	whois := o.Whois
	if whois == nil {
		whois = TailscaleWhois
	}
	timeout := o.WhoisTimeout
	if timeout <= 0 {
		timeout = DefaultWhoisTimeout
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	id, err := whois(wctx, addr)
	if err != nil {
		return nil, "", nil, denied("cannot identify "+addr.String()+": "+err.Error(),
			"the operator checks tailscaled on the Server (`tailscale status`); the Gate refuses everyone while it cannot ask tailscaled")
	}
	if id == nil {
		return nil, "", nil, denied("cannot identify "+addr.String(), "the operator checks tailscaled on the Server (`tailscale status`)")
	}
	if node.NodeID != "" && id.NodeID == node.NodeID {
		return id, "", nil, denied("connection from "+addr.String()+" came from the Server's own node", "connect from your own device on the tailnet")
	}
	member, members, err := matchTailnetMember(id, req)
	return id, member, members, err
}

// matchTailnetMember returns the one Member of the requested App
// Destination whose selector matches id, with the members.yml snapshot it
// matched against (identity and verbs come from one read).
func matchTailnetMember(id *TailscaleIdentity, req *remote.GateRequest) (string, *Members, error) {
	if err := ValidAppDest(req.App, req.Destination); err != nil {
		return "", nil, invalid(err.Error())
	}
	members, err := loadMembers(req.App, req.Destination)
	if err != nil {
		return "", nil, fmt.Errorf("access: %w", err)
	}
	member, err := members.MatchTailscale(id)
	return member, members, err
}

// AncestorsFunc lists the names of the Gate process's ancestors, nearest
// first.
type AncestorsFunc func() ([]string, error)

// ProcAncestors walks /proc from the parent of this process up to pid 1,
// naming each by its exe basename (comm when exe is unreadable). Without
// /proc (not Linux) it returns nothing.
func ProcAncestors() ([]string, error) {
	if _, err := os.Stat("/proc/self/status"); err != nil {
		return nil, nil
	}
	var names []string
	pid := os.Getpid()
	for range 64 {
		ppid, err := procPPid(pid)
		if err != nil || ppid <= 1 {
			return names, err
		}
		name := ""
		if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", ppid)); err == nil {
			name = filepath.Base(strings.TrimSuffix(exe, " (deleted)"))
		} else if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", ppid)); err == nil {
			name = strings.TrimSpace(string(b))
		}
		names = append(names, name)
		pid = ppid
	}
	return names, nil
}

func procPPid(pid int) (int, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, err
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "PPid:"); ok {
			return strconv.Atoi(strings.TrimSpace(v))
		}
	}
	return 0, fmt.Errorf("/proc/%d/status has no PPid", pid)
}

// checkNotTailscaleSSH refuses a request whose process ancestry includes
// tailscaled: the session came through Tailscale SSH (which ran a shell
// for the Gate user), not through OpenSSH's forced command or ForceCommand,
// so its SSH_CONNECTION and arguments cannot be trusted. It is best-effort
// and can be bypassed: a shell user can reparent a process to init (for
// example with setsid and a double fork) before running sudo, and ancestry
// that cannot be read is not a refusal. The only fix on a public Gate is a
// Tailscale SSH policy that excludes yoho-gate, or Tailscale SSH off; a
// tailnet Gate requires Tailscale SSH off (tailnetGuard).
func checkNotTailscaleSSH(o Options) error {
	anc := o.Ancestors
	if anc == nil {
		anc = ProcAncestors
	}
	names, _ := anc()
	if slices.Contains(names, "tailscaled") {
		return denied("this request came through Tailscale SSH, not OpenSSH, so the Gate refuses it",
			"the operator removes the Gate user from the tailnet policy's ssh rules (autogroup:nonroot includes it) or runs `tailscale set --ssh=false`")
	}
	return nil
}
