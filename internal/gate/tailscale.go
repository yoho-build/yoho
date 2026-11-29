package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/remote"
)

// Gate networks (ADR 0022). public: Members reach the Gate over OpenSSH
// with a restricted key (ADR 0011). tailscale: only over Tailscale SSH, and
// the Member's tailnet identity is the credential.
const (
	NetworkPublic    = "public"
	NetworkTailscale = "tailscale"
)

// ViaTailscale is `yoho gate --via tailscale`, run by the Gate shell when
// Tailscale SSH logs a Member in as the Gate user.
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

// PeerAddr is the client address of the SSH session: the first field of
// SSH_CONNECTION, or of SSH_CLIENT. Tailscale SSH sets both, like sshd.
func PeerAddr(getenv func(string) string) (netip.Addr, error) {
	for _, k := range []string{"SSH_CONNECTION", "SSH_CLIENT"} {
		if f := strings.Fields(getenv(k)); len(f) > 0 {
			a, err := netip.ParseAddr(f[0])
			if err != nil {
				return netip.Addr{}, fmt.Errorf("%s has no valid client address (%q)", k, f[0])
			}
			return a.Unmap(), nil
		}
	}
	return netip.Addr{}, errors.New("no client address (SSH_CONNECTION is not set)")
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
	tailscaleLoginRe = regexp.MustCompile(`^[A-Za-z0-9._%+'-]+@[A-Za-z0-9._-]+$`)
	tailscaleTagRe   = regexp.MustCompile(`^tag:[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
)

// ValidTailscaleLogin checks a members.yml `tailscale` selector.
func ValidTailscaleLogin(s string) error {
	if len(s) > 256 || !tailscaleLoginRe.MatchString(s) {
		return fmt.Errorf("invalid Tailscale login %q (e.g. alice@example.com or alice@github)", s)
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

// identifyTailscale resolves the Member of a Tailscale SSH connection: the
// peer address must be a tailnet address, tailscaled must know it, and
// exactly one Member of the App Destination must match. Anything else
// fails closed.
func identifyTailscale(ctx context.Context, o Options, req *remote.GateRequest) (*TailscaleIdentity, string, error) {
	addr, err := PeerAddr(o.Getenv)
	if err != nil {
		return nil, "", denied(err.Error(), "this Gate accepts Members only over Tailscale SSH")
	}
	if !TailnetAddr(addr) {
		return nil, "", denied("connection from "+addr.String()+" did not come from the tailnet",
			"this Gate accepts Members only over Tailscale SSH: connect to the Server's tailnet name or 100.x address")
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
		return nil, "", denied("cannot identify "+addr.String()+": "+err.Error(),
			"the operator checks tailscaled on the Server (`tailscale status`); the Gate refuses everyone while it cannot ask tailscaled")
	}
	if id == nil {
		return nil, "", denied("cannot identify "+addr.String(), "the operator checks tailscaled on the Server (`tailscale status`)")
	}
	if err := ValidAppDest(req.App, req.Destination); err != nil {
		return id, "", invalid(err.Error())
	}
	members, err := loadMembers(req.App, req.Destination)
	if err != nil {
		return id, "", fmt.Errorf("access: %w", err)
	}
	member, err := members.MatchTailscale(id)
	return id, member, err
}
