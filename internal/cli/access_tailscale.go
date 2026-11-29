package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/remote"
)

// A tailnet Gate (ADR 0022): OpenSSH serves the Gate user only to peers on
// the tailnet, with a ForceCommand that identifies the Member through
// tailscaled, and refuses the Gate user from anywhere else.

// gateKeysPath is the root-owned AuthorizedKeysCommand of a tailnet Gate.
// It lives under /etc/yoho: sshd requires the command and every ancestor
// directory to be root-owned and not group or other writable, and Debian's
// /usr/local can be 2775 root:staff.
const gateKeysPath = "/etc/yoho/gate-keys"

// gateSSHDConfig is the Gate's sshd drop-in.
const gateSSHDConfig = "/etc/ssh/sshd_config.d/yoho-gate.conf"

// keysCommandUser runs the AuthorizedKeysCommand.
const keysCommandUser = "nobody"

// tailnetCIDRs are the addresses tailscaled assigns (CGNAT and Tailscale's
// IPv6 ULA prefix).
const tailnetCIDRs = "100.64.0.0/10,fd7a:115c:a1e0::/48"

// notTailnetCIDRs matches every address outside the tailnet (sshd: a list
// of only negations never matches, so it starts with "*").
const notTailnetCIDRs = "*,!100.64.0.0/10,!fd7a:115c:a1e0::/48"

// Addresses for `sshd -T -C`: a tailnet peer and local address, and
// documentation addresses (RFC 5737) for the public side.
const (
	checkTailnetPeer  = "100.101.102.103"
	checkTailnetLocal = "100.64.0.1"
	checkPublicPeer   = "192.0.2.1"
	checkPublicLocal  = "198.51.100.1"
)

// gateTailnetCommand is the ForceCommand of the tailnet Match.
func gateTailnetCommand() string { return "sudo -n " + GateBinary + " gate --via tailscale" }

// gateKeysScript is the AuthorizedKeysCommand (`%u %t %k`): for the Gate
// user it echoes the offered key back, restricted to the Gate. Any key is
// accepted; the tailnet identity checked by the Gate is the credential, so
// no key is stored and none is shared.
func gateKeysScript(user, command string) string {
	return "#!/bin/sh\n" +
		"# Managed by yoho (`yoho access install --network tailscale`): sshd's\n" +
		"# AuthorizedKeysCommand for tailnet peers. It accepts the offered key for\n" +
		"# the Gate user only, restricted to the Gate, which identifies the Member\n" +
		"# with tailscaled.\n" +
		"set -eu\n" +
		"[ \"$#\" -eq 3 ] || exit 0\n" +
		"[ \"$1\" = " + remote.Quote(user) + " ] || exit 0\n" +
		"case \"$2\" in ''|*[!A-Za-z0-9@.-]*) exit 0 ;; esac\n" +
		"case \"$3\" in ''|*[!A-Za-z0-9+/=]*) exit 0 ;; esac\n" +
		"printf '%s %s %s\\n' " + remote.Quote(`restrict,command="`+command+`"`) + " \"$2\" \"$3\"\n"
}

// sshdTailnetConfig is the sshd drop-in of a tailnet Gate: the Gate user
// from a tailnet peer to a tailnet address gets only the Gate, with every
// kind of forwarding off (each set explicitly: before OpenSSH 10,
// DisableForwarding missed X11 and agent forwarding, CVE-2025-32728); from
// anywhere else it is denied. No global DenyUsers: it would beat the Match.
// It ends with `Match all`, so on an sshd that does not end Match blocks
// at the end of an included file the main config's later lines apply to
// everyone again.
func sshdTailnetConfig(user string) string {
	return "# Managed by yoho (`yoho access install --network tailscale`): Members reach\n" +
		"# the Gate only from the tailnet; their Tailscale identity is the credential.\n" +
		"Match User " + user + " Address " + tailnetCIDRs + " LocalAddress " + tailnetCIDRs + "\n" +
		"\tAuthenticationMethods publickey\n" +
		"\tAuthorizedKeysFile none\n" +
		"\tAuthorizedKeysCommand " + gateKeysPath + " %u %t %k\n" +
		"\tAuthorizedKeysCommandUser " + keysCommandUser + "\n" +
		"\tForceCommand " + gateTailnetCommand() + "\n" +
		"\tPermitTTY no\n" +
		"\tDisableForwarding yes\n" +
		"\tAllowTcpForwarding no\n" +
		"\tAllowStreamLocalForwarding no\n" +
		"\tX11Forwarding no\n" +
		"\tAllowAgentForwarding no\n" +
		"\tPermitTunnel no\n" +
		"\tPermitUserRC no\n" +
		"Match User " + user + " Address " + notTailnetCIDRs + "\n" +
		"\tDenyUsers " + user + "\n" +
		"Match User " + user + " LocalAddress " + notTailnetCIDRs + "\n" +
		"\tDenyUsers " + user + "\n" +
		"Match all\n"
}

// tailscaleSelf is what tailscale says about the Server.
type tailscaleSelf struct {
	BackendState string
	DNSName      string
	IPs          []string
	Tags         []string
	// RunSSH: Tailscale SSH is on. It then answers tailnet port 22 for the
	// Gate user itself, with a shell instead of the ForceCommand, so a
	// tailnet Gate needs it confirmed off. RunSSHKnown is false when
	// `tailscale debug prefs` could not be read.
	RunSSH      bool
	RunSSHKnown bool
}

// LoggedIn reports a node that is up on a tailnet.
func (t *tailscaleSelf) LoggedIn() bool { return t != nil && t.BackendState == "Running" }

// addrs parses the node's tailnet addresses.
func (t *tailscaleSelf) addrs() []netip.Addr {
	if t == nil {
		return nil
	}
	var out []netip.Addr
	for _, s := range t.IPs {
		if a, err := netip.ParseAddr(s); err == nil {
			out = append(out, a.Unmap())
		}
	}
	return out
}

// sshOff reports Tailscale SSH confirmed off.
func (t *tailscaleSelf) sshOff() bool { return t != nil && t.RunSSHKnown && !t.RunSSH }

// Address is the node's tailnet name, else its first address.
func (t *tailscaleSelf) Address() string {
	if t == nil {
		return ""
	}
	if n := strings.TrimSuffix(t.DNSName, "."); n != "" {
		return n
	}
	if len(t.IPs) > 0 {
		return t.IPs[0]
	}
	return ""
}

// serverTag is the tag to name in the policy snippet.
func (t *tailscaleSelf) serverTag() string {
	if t != nil && len(t.Tags) > 0 {
		return t.Tags[0]
	}
	return "tag:yoho-server"
}

// parseTailscaleStatus reads `tailscale status --json` and `tailscale debug
// prefs`; empty status (no tailscale CLI, no tailscaled) is nil. Prefs
// that cannot be read leave RunSSH unknown.
func parseTailscaleStatus(status, prefs []byte) (*tailscaleSelf, error) {
	if len(bytes.TrimSpace(status)) == 0 {
		return nil, nil
	}
	var r struct {
		BackendState string
		Self         *struct {
			DNSName      string
			TailscaleIPs []string
			Tags         []string
		}
	}
	if err := json.Unmarshal(status, &r); err != nil {
		return nil, fmt.Errorf("tailscale status: %w", err)
	}
	t := &tailscaleSelf{BackendState: r.BackendState}
	if r.Self != nil {
		t.DNSName, t.IPs, t.Tags = r.Self.DNSName, r.Self.TailscaleIPs, r.Self.Tags
	}
	var p struct{ RunSSH *bool }
	if json.Unmarshal(prefs, &p) == nil && p.RunSSH != nil {
		t.RunSSH, t.RunSSHKnown = *p.RunSSH, true
	}
	return t, nil
}

// tailscaleProbeScript prints @@status and @@prefs sections; both are empty
// without tailscale.
const tailscaleProbeScript = "echo '@@status'\n" +
	"if command -v tailscale >/dev/null 2>&1; then tailscale status --json --peers=false 2>/dev/null || tailscale status --json 2>/dev/null || true; fi\n" +
	"echo '@@prefs'\n" +
	"if command -v tailscale >/dev/null 2>&1; then tailscale debug prefs 2>/dev/null || true; fi\n"

func tailscaleStatus(ctx context.Context, h remote.Host, sudo bool) (*tailscaleSelf, error) {
	out, err := h.Output(ctx, remote.Cmd{Script: tailscaleProbeScript, Sudo: sudo})
	if err != nil {
		return nil, err
	}
	s := doctorSections(out)
	return parseTailscaleStatus([]byte(s["status"]), []byte(s["prefs"]))
}

// publicTailscaleSSHWarning is printed (install) and reported (doctor) for
// a public Gate on a Server whose Tailscale SSH is on or unknown:
// tailscaled would give the Gate user a shell if the tailnet policy's ssh
// rules allow it.
const publicTailscaleSSHWarning = "Tailscale SSH is on (or cannot be confirmed off) on this Server: the tailnet policy's ssh rules must not allow the Gate user, or tailscaled gives it a shell (\"autogroup:nonroot\" includes it); list users explicitly, or turn Tailscale SSH off with `tailscale set --ssh=false`"

// tailscaleSSHHint is the fix for Tailscale SSH on a tailnet Gate.
const tailscaleSSHHint = "turn Tailscale SSH off on the Server with `tailscale set --ssh=false` (check with `sudo tailscale debug prefs`), or pass --network public"

// gateNetworkChoice is what `access install` decided.
type gateNetworkChoice struct {
	Network string
	Why     string
	// Switch: an existing Gate changes network.
	Switch bool
}

// gateNetworkInputs is what `access install` chooses the network from.
type gateNetworkInputs struct {
	Flag       string // --network
	Configured string // gate_network
	// Recorded is the existing Gate's config (nil on a first install).
	Recorded *GateConfig
	// Pending: a first install that failed before writing gate.json left
	// its marker; PendingNetwork is the network it chose (empty from a
	// yoho older than tsnet Gates).
	Pending        bool
	PendingNetwork string
	Tailscale      *tailscaleSelf
	// Systemd: the Server runs systemd, which a tsnet Gate needs.
	Systemd bool
	// NoTsnet: this yoho is built without tsnet, so it never picks tsnet
	// by itself (an explicit tsnet is still checked on the Server binary).
	NoTsnet bool
}

// pickGateNetwork chooses the Gate network: --network, else gate_network,
// else the network of an existing Gate (recorded non-nil). A first install
// (no gate.json, no pending marker, no Gate older than gate.json) gets
// tsnet (ADR 0023) on a Server with systemd; a retry of a failed first
// install keeps the network it chose. Without systemd, or for a marker
// from an older yoho, it detects as ADR 0022 did: tailscale when the Server
// is logged in to a tailnet and Tailscale SSH is confirmed off, else
// public. A tailnet Gate always needs a logged-in node and Tailscale SSH
// confirmed off; a tsnet Gate needs systemd.
func pickGateNetwork(in gateNetworkInputs) (gateNetworkChoice, error) {
	st, recorded := in.Tailscale, in.Recorded
	c := gateNetworkChoice{Network: in.Flag, Why: "--network"}
	if c.Network == "" {
		c.Network, c.Why = in.Configured, "gate_network"
	}
	if c.Network == "" && recorded != nil {
		c.Network, c.Why = recorded.Network, "kept from the existing Gate"
		if c.Network == "" {
			c.Network = gate.NetworkPublic
		}
	}
	if c.Network == "" && in.Pending && in.PendingNetwork != "" {
		c.Network, c.Why = in.PendingNetwork, "retrying the first install"
	}
	if c.Network == "" && !in.Pending && in.Systemd && !in.NoTsnet {
		c.Network, c.Why = gate.NetworkTsnet, "first install: the Gate is its own tailnet node"
	}
	switch c.Network {
	case gate.NetworkPublic:
	case gate.NetworkTsnet:
		if !in.Systemd {
			return c, &hintError{"cannot install a tsnet Gate: the Server does not run systemd",
				"a tsnet Gate is the " + gate.TsnetUnit + " systemd unit; pass --network public (or tailscale) on this Server"}
		}
	case gate.NetworkTailscale:
		if !st.LoggedIn() {
			state := "tailscale is not installed"
			if st != nil {
				state = "tailscale is " + st.BackendState
			}
			return c, &hintError{"cannot install a tailnet Gate: " + state + " on the Server",
				"install Tailscale on the Server and run `tailscale up --advertise-tags=tag:yoho-server`, or pass --network tsnet (no tailscaled needed) or public"}
		}
		if !st.sshOff() {
			why := "Tailscale SSH is on, so tailscaled would answer port 22 for the Gate user with a shell"
			if !st.RunSSHKnown {
				why = "cannot confirm that Tailscale SSH is off (`tailscale debug prefs` gave no RunSSH)"
			}
			return c, &hintError{"cannot install a tailnet Gate: " + why, tailscaleSSHHint}
		}
	case "":
		first := "first install"
		switch {
		case in.Pending:
			first = "retrying a first install"
		case !in.Systemd:
			first = "first install without systemd"
		case in.NoTsnet:
			first = "first install by a yoho built without tsnet"
		}
		switch {
		case st.LoggedIn() && st.sshOff():
			c.Network, c.Why = gate.NetworkTailscale, first+"; the Server is logged in to a tailnet"
		case st.LoggedIn():
			c.Network, c.Why = gate.NetworkPublic, first+"; Tailscale SSH is on or unknown"
		default:
			c.Network, c.Why = gate.NetworkPublic, first+"; the Server is not on a tailnet"
		}
	default:
		return c, &hintError{fmt.Sprintf("network %q must be tsnet, public or tailscale", c.Network), "pass --network tsnet, --network public or --network tailscale"}
	}
	if recorded != nil {
		old := recorded.Network
		if old == "" {
			old = gate.NetworkPublic
		}
		c.Switch = old != c.Network
	}
	return c, nil
}

// strandedMembers lists the Members ("app/destination: member") that have
// no usable credential on a Gate of network: those without a Tailscale
// selector on a tailnet or tsnet Gate, those without a key on a public one.
func strandedMembers(network string, members map[string]*gate.Members, keyed map[string]bool) []string {
	var out []string
	for _, ad := range sortedKeys(members) {
		for _, name := range sortedKeys(members[ad].Members) {
			mem := members[ad].Members[name]
			if (network == gate.NetworkTailscale || network == gate.NetworkTsnet) && len(mem.Selectors()) == 0 ||
				network == gate.NetworkPublic && !keyed[name] {
				out = append(out, ad+": "+name)
			}
		}
	}
	return out
}

// allMembersScript prints every App Destination's members.yml as a
// section named by its path.
func allMembersScript(root string) string {
	return "set -eu\nfor f in " + remote.Quote(path.Join(root, "apps")) + "/*/*/access/members.yml; do\n" +
		"  [ -f \"$f\" ] || continue\n  printf '@@%s\\n' \"$f\"\n  cat \"$f\"\n  echo\ndone\n"
}

// parseAllMembers reads allMembersScript output into "app/destination" →
// Members; unreadable files are skipped.
func parseAllMembers(out string) map[string]*gate.Members {
	res := map[string]*gate.Members{}
	for p, body := range doctorSections(out) {
		access := path.Dir(p)
		dest := path.Dir(access)
		app := path.Dir(dest)
		m, err := gate.ParseMembers([]byte(body))
		if err != nil || path.Base(access) != "access" {
			continue
		}
		res[path.Base(app)+"/"+path.Base(dest)] = m
	}
	return res
}

// warnStranded warns, on a network switch, about Members the new network
// leaves without a credential.
func (a *app) warnStranded(ctx context.Context, h remote.Host, network string) {
	out, err := h.Output(ctx, remote.Cmd{Script: allMembersScript(a.root()), Sudo: true})
	if err != nil {
		a.ui.Warn("could not read Members to check the switch: %v", err)
		return
	}
	keyed := map[string]bool{}
	if keys, err := readGateKeys(ctx, h, a.gateUser()); err == nil {
		for _, k := range keys {
			keyed[k.Member] = true
		}
	}
	if s := strandedMembers(network, parseAllMembers(out), keyed); len(s) > 0 {
		hint := "add a Tailscale selector with `yoho access add NAME --tailscale LOGIN` (or --tailscale-tag TAG)"
		if network == gate.NetworkPublic {
			hint = "add a key with `yoho access key add NAME KEY.pub`"
		}
		a.ui.Warn("switching the Gate to %s leaves these Members without a usable credential: %s; %s", network, strings.Join(s, ", "), hint)
	}
}

// GatePendingPath marks a first install that has not written gate.json
// yet, so a retry after a failure is still a first install, not a Gate
// older than gate.json.
const GatePendingPath = "/etc/yoho/gate.pending"

// gateLockDir serializes `yoho access install` runs on a Server, from
// reading the recorded network until gate.json is written. It is a
// directory (atomic mkdir) because the install spans several SSH
// sessions, which an flock held by one script cannot cover.
const gateLockDir = "/etc/yoho/gate.lock.d"

// gateLegacyCond is a shell condition: no gate.json, but a Gate was
// installed before gate.json existed (the Gate user or its sudoers rule
// exists) and not by an unfinished first install (pending marker).
func gateLegacyCond(user, pending, sudoers string) string {
	return "{ [ ! -e " + remote.Quote(pending) + " ] && { id -u " + remote.Quote(user) + " >/dev/null 2>&1 || [ -e " + remote.Quote(sudoers) + " ]; }; }"
}

// gateConfigScript prints @@gate.json with the Gate config, or @@legacy
// for a Gate older than gate.json (gateLegacyCond), or nothing.
func gateConfigScript(user string) string {
	return gateConfigScriptAt(GateConfigPath, GatePendingPath, sudoersPath, user)
}

func gateConfigScriptAt(conf, pending, sudoers, user string) string {
	return "set -u\nf=" + remote.Quote(conf) + "\n" +
		"if [ -f \"$f\" ]; then echo '@@gate.json'; cat \"$f\"; echo\n" +
		"elif " + gateLegacyCond(user, pending, sudoers) + "; then echo '@@legacy'\n" +
		"elif [ -e " + remote.Quote(pending) + " ]; then echo '@@pending'; head -c 64 " + remote.Quote(pending) + "; echo\nfi\n"
}

// gateLockScript takes the install lock dir, waiting up to wait seconds,
// and records the holder from stdin. It is never reclaimed automatically
// (reclaiming races); the error says how to remove a stale one.
func gateLockScript(dir string, wait int) string {
	d := remote.Quote(dir)
	return "set -eu\nd=" + d + "\n" +
		"install -d -m 0755 \"$(dirname \"$d\")\"\n" +
		"waited=0\n" +
		"until mkdir \"$d\" 2>/dev/null; do\n" +
		"  waited=$((waited + 1))\n" +
		"  if [ \"$waited\" -gt " + strconv.Itoa(wait) + " ]; then\n" +
		"    echo \"another yoho access install holds $d ($(cat \"$d/holder\" 2>/dev/null || true)); if none is running, remove it with: sudo rm -rf $d\" >&2; exit 1\n" +
		"  fi\n" +
		"  sleep 1\n" +
		"done\n" +
		"cat > \"$d/holder\"\n"
}

// lockGate takes the Server-wide install lock and returns its release.
func lockGate(ctx context.Context, h remote.Host) (func(), error) {
	host, _ := os.Hostname()
	holder := fmt.Sprintf("%s from %s at %s", "pid "+strconv.Itoa(os.Getpid()), host, time.Now().UTC().Format(time.RFC3339))
	if err := h.Run(ctx, remote.Cmd{Script: gateLockScript(gateLockDir, 60), Stdin: strings.NewReader(holder), Sudo: true}); err != nil {
		return nil, err
	}
	return func() {
		_ = h.Run(context.WithoutCancel(ctx), remote.Cmd{Script: "rm -rf " + remote.Quote(gateLockDir), Sudo: true})
	}, nil
}

// parseGateConfig reads gateConfigScript output: nil for a first install,
// a public config for a Gate older than gate.json.
func parseGateConfig(out string) (*GateConfig, error) {
	secs := doctorSections(out)
	if b, ok := secs["gate.json"]; ok {
		var c GateConfig
		if err := json.Unmarshal([]byte(b), &c); err != nil {
			return nil, fmt.Errorf("%s: %w", GateConfigPath, err)
		}
		return &c, nil
	}
	if _, ok := secs["legacy"]; ok {
		return &GateConfig{Network: gate.NetworkPublic}, nil
	}
	return nil, nil
}

// readGateConfig reads the existing Gate's config on the Server; nil when
// no Gate was ever installed there.
func readGateConfig(ctx context.Context, h remote.Host, user string) (*GateConfig, error) {
	st, err := readGateState(ctx, h, user)
	return st.Recorded, err
}

// gateState is the Server's Gate as install finds it.
type gateState struct {
	Recorded       *GateConfig
	Pending        bool
	PendingNetwork string
}

// parseGateState reads gateConfigScript output.
func parseGateState(out string) (gateState, error) {
	c, err := parseGateConfig(out)
	if err != nil || c != nil {
		return gateState{Recorded: c}, err
	}
	p, ok := doctorSections(out)["pending"]
	if !ok {
		return gateState{}, nil
	}
	st := gateState{Pending: true}
	switch n := strings.TrimSpace(p); n {
	case gate.NetworkPublic, gate.NetworkTailscale, gate.NetworkTsnet:
		st.PendingNetwork = n
	}
	return st, nil
}

// readGateState reads the Gate's config, or the first-install marker.
func readGateState(ctx context.Context, h remote.Host, user string) (gateState, error) {
	out, err := h.Output(ctx, remote.Cmd{Script: gateConfigScript(user), Sudo: true})
	if err != nil {
		return gateState{}, err
	}
	return parseGateState(out)
}

// tailscaleACLSnippet is the tailnet policy grant a tailnet Gate needs:
// plain network access to sshd on the Server, not an ssh rule.
func tailscaleACLSnippet(serverTag string) string {
	return `"grants": [
  {"src": ["alice@example.com", "tag:yoho-ci"], "dst": ["` + serverTag + `"], "ip": ["tcp:22"]}
]`
}

// rootFileInstallScript writes a root-owned file of mode from stdin, in a
// root-owned 0755 directory.
func rootFileInstallScript(p, mode string) string {
	return "set -eu\numask 0022\nf=" + remote.Quote(p) + "\n" +
		"install -d -m 0755 -o root -g root \"$(dirname \"$f\")\"\n" +
		"t=\"$f.yoho-new\"\ntrap 'rm -f \"$t\"' EXIT\ncat > \"$t\"\nchown root:root \"$t\"\nchmod " + mode + " \"$t\"\nmv -f \"$t\" \"$f\"\ntrap - EXIT\n"
}

// ancestorsScript prints "uid mode path" for p and every ancestor up to /.
func ancestorsScript(p string) string {
	return "p=" + remote.Quote(p) + "\nwhile :; do\n  stat -c '%u %a %n' \"$p\" 2>/dev/null || echo \"missing - $p\"\n" +
		"  [ \"$p\" = / ] && break\n  p=$(dirname \"$p\")\ndone\n"
}

// judgeAncestors checks ancestorsScript output: sshd runs an
// AuthorizedKeysCommand only if it and every ancestor are root-owned and
// not group or other writable.
func judgeAncestors(out string) []string {
	var bad []string
	n := 0
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		n++
		switch {
		case f[0] == "missing":
			bad = append(bad, f[2]+" is missing")
		case f[0] != "0" || !modeSafe(f[1]):
			bad = append(bad, fmt.Sprintf("%s must be owned by root and not writable by group or others (uid %s, mode %s)", f[2], f[0], f[1]))
		}
	}
	if n == 0 {
		bad = append(bad, "cannot read "+gateKeysPath)
	}
	return bad
}

// reloadSSHDFunc defines reload_sshd for scripts.
const reloadSSHDFunc = `reload_sshd() {
  if command -v systemctl >/dev/null 2>&1; then
    systemctl reload ssh 2>/dev/null && return 0
    systemctl reload sshd 2>/dev/null && return 0
  fi
  if command -v service >/dev/null 2>&1; then
    service ssh reload 2>/dev/null && return 0
    service sshd reload 2>/dev/null && return 0
  fi
  return 1
}
`

// sshdSpec is `sshd -T -C` for one connection.
func sshdSpec(user, addr, laddr string) string {
	return "sshd -T -C user=" + user + ",host=yoho-check,addr=" + addr + ",laddr=" + laddr + ",lport=22 2>&1 || true\n"
}

// sshdEffectiveScript prints `sshd -T` for the cases a tailnet Gate cares
// about, as sections: tailnet (a tailnet peer to the Server's tailnet
// address laddr), public (peer outside), publiclocal (local address
// outside), other (root from the tailnet, to catch a Match that leaks),
// groups (the Gate user's groups, for AllowGroups/DenyGroups), plus the
// OpenSSH version. laddr is a shell word (quoted address or command
// substitution); empty falls back to a tailnet address. Needs root.
func sshdEffectiveScript(user, laddr string) string {
	q := remote.Quote(user)
	return "laddr=" + laddr + "\n[ -n \"$laddr\" ] || laddr=" + checkTailnetLocal + "\n" +
		"echo '@@version'; ssh -V 2>&1 || true\n" +
		"echo '@@groups'; id -Gn " + q + " 2>/dev/null || true\n" +
		"echo '@@tailnet'; " + sshdSpec(q, checkTailnetPeer, "$laddr") +
		"echo '@@public'; " + sshdSpec(q, checkPublicPeer, "$laddr") +
		"echo '@@publiclocal'; " + sshdSpec(q, checkTailnetPeer, checkPublicLocal) +
		"echo '@@other'; " + sshdSpec("root", checkTailnetPeer, "$laddr")
}

// doctorLaddr is the shell word for the Server's first tailnet address.
const doctorLaddr = `"$(tailscale ip 2>/dev/null | head -n 1)"`

// sshdInstallScript installs the drop-in from stdin, keeping the previous
// one as .yoho-old until the reload succeeds (sshdReloadScript) or the
// check fails (sshdRestoreScript). It prints @@baseline (root's effective
// config before the change, to catch a leaking Match, for the same
// connection as the @@other section after it), checks `sshd -t`
// (restoring on failure), and prints the sshdEffectiveScript sections.
// Without an OpenSSH server it prints only @@absent.
func sshdInstallScript(user, laddr string) string {
	return "set -eu\nPATH=\"$PATH:/usr/sbin:/sbin\"\n" +
		"if ! command -v sshd >/dev/null 2>&1; then cat >/dev/null; echo '@@absent'; exit 0; fi\n" +
		"f=" + remote.Quote(gateSSHDConfig) + "\n" +
		"laddr=" + remote.Quote(laddr) + "\n" +
		"echo '@@baseline'; " + sshdSpec("root", checkTailnetPeer, "$laddr") +
		"install -d -m 0755 -o root -g root \"$(dirname \"$f\")\"\n" +
		"t=\"$f.yoho-new\"\ntrap 'rm -f \"$t\"' EXIT\ncat > \"$t\"\nchown root:root \"$t\"\nchmod 0644 \"$t\"\n" +
		"rm -f \"$f.yoho-old\" \"$f.yoho-none\"\n" +
		"if [ -f \"$f\" ]; then cp -p \"$f\" \"$f.yoho-old\"; else : > \"$f.yoho-none\"; fi\n" +
		"mv -f \"$t\" \"$f\"\ntrap - EXIT\n" +
		"if ! sshd -t; then\n" + restoreDropIn +
		"  echo 'sshd -t refused the Gate drop-in; restored the previous one' >&2; exit 1\nfi\n" +
		sshdEffectiveScript(user, remote.Quote(laddr))
}

// restoreDropIn puts back the drop-in saved by sshdInstallScript (or
// removes the new one when there was none). Needs f.
const restoreDropIn = "  if [ -f \"$f.yoho-old\" ]; then mv -f \"$f.yoho-old\" \"$f\"; elif [ -f \"$f.yoho-none\" ]; then rm -f \"$f\"; fi\n" +
	"  rm -f \"$f.yoho-none\"\n"

// sshdRestoreScript restores the previous drop-in after a failed check.
func sshdRestoreScript() string {
	return "set -eu\nf=" + remote.Quote(gateSSHDConfig) + "\n" + restoreDropIn
}

// sshdReloadScript reloads sshd. On success it drops the backup and prints
// reloaded; on failure it restores the previous drop-in (so the files match
// the running daemon) and prints noreload.
func sshdReloadScript() string {
	return "set -eu\nPATH=\"$PATH:/usr/sbin:/sbin\"\n" + reloadSSHDFunc +
		"f=" + remote.Quote(gateSSHDConfig) + "\n" +
		"if reload_sshd; then rm -f \"$f.yoho-old\" \"$f.yoho-none\"; echo reloaded; exit 0; fi\n" +
		restoreDropIn + "echo noreload\n"
}

// sshdAllowScript removes the drop-in of a tailnet Gate (back to public):
// it checks `sshd -t` and reloads sshd, putting the drop-in back if either
// fails. A .yoho-old left by an interrupted earlier attempt (renamed, not
// reloaded) is finished the same way. With force (a network switch) it
// reloads even when there is nothing to remove, so the running daemon
// matches the files before gate.json changes. It prints removed,
// reloaded or none, or fails.
func sshdAllowScript(force bool) string {
	f := "0"
	if force {
		f = "1"
	}
	return "set -eu\nPATH=\"$PATH:/usr/sbin:/sbin\"\n" + reloadSSHDFunc +
		"f=" + remote.Quote(gateSSHDConfig) + "\nforce=" + f + "\n" +
		"changed=0\n" +
		"if [ -e \"$f\" ]; then rm -f \"$f.yoho-old\" \"$f.yoho-none\"; mv -f \"$f\" \"$f.yoho-old\"; changed=1\n" +
		"elif [ -e \"$f.yoho-old\" ]; then changed=1\nfi\n" +
		"rm -f \"$f.yoho-none\"\n" +
		"if [ \"$changed\" = 0 ] && [ \"$force\" = 0 ]; then echo none; exit 0; fi\n" +
		"if command -v sshd >/dev/null 2>&1; then\n" +
		"  if ! sshd -t; then [ ! -e \"$f.yoho-old\" ] || mv -f \"$f.yoho-old\" \"$f\"; echo 'sshd -t fails without the Gate drop-in; kept it' >&2; exit 1; fi\n" +
		"  if ! reload_sshd; then [ ! -e \"$f.yoho-old\" ] || mv -f \"$f.yoho-old\" \"$f\"; echo 'could not reload sshd; kept the Gate drop-in' >&2; exit 1; fi\n" +
		"fi\n" +
		"rm -f \"$f.yoho-old\"\n" +
		"if [ \"$changed\" = 1 ]; then echo removed; else echo reloaded; fi\n"
}

// sshdSettings parses `sshd -T` output: lowercased keyword → values (one
// per line; OpenSSH 10 prints keywords in CamelCase).
func sshdSettings(out string) map[string][]string {
	m := map[string][]string{}
	for _, l := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), " ")
		if !ok {
			continue
		}
		m[strings.ToLower(k)] = append(m[strings.ToLower(k)], strings.TrimSpace(v))
	}
	return m
}

func sshdDenies(s map[string][]string, user string) bool {
	for _, v := range s["denyusers"] {
		if slices.Contains(strings.Fields(v), user) {
			return true
		}
	}
	return false
}

// openSSHVersion reads "OpenSSH_9.6p1 ..." as (9, 6).
func openSSHVersion(s string) (int, int, bool) {
	i := strings.Index(s, "OpenSSH_")
	if i < 0 {
		return 0, 0, false
	}
	v := s[i+len("OpenSSH_"):]
	maj, rest, ok := strings.Cut(v, ".")
	if !ok {
		return 0, 0, false
	}
	n := 0
	for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
		n++
	}
	a, err1 := strconv.Atoi(maj)
	b, err2 := strconv.Atoi(rest[:n])
	return a, b, err1 == nil && err2 == nil
}

// listensOnTailnet reports whether sshd's effective ListenAddress values
// include port 22 on one of the Server's tailnet addresses ips: the
// address itself, or the wildcard of its family (sshd binds :: with
// IPV6_V6ONLY, so 0.0.0.0 covers IPv4 and :: covers IPv6 only). Without
// ips it accepts any tailnet address.
func listensOnTailnet(s map[string][]string, ips []netip.Addr) bool {
	for _, la := range s["listenaddress"] {
		host, port, ok := strings.Cut(strings.TrimPrefix(la, "["), "]:")
		if !ok {
			i := strings.LastIndex(la, ":")
			if i < 0 {
				continue
			}
			host, port = la[:i], la[i+1:]
		}
		if f := strings.Fields(port); len(f) > 0 {
			port = f[0] // "rdomain" may follow
		}
		if port != "22" {
			continue
		}
		a, err := netip.ParseAddr(host)
		if err != nil {
			continue
		}
		a = a.Unmap()
		if len(ips) == 0 {
			if a.IsUnspecified() || gate.TailnetAddr(a) {
				return true
			}
			continue
		}
		for _, ip := range ips {
			if a == ip || a.IsUnspecified() && a.Is4() == ip.Is4() {
				return true
			}
		}
	}
	return false
}

// sshdPatternMatch reports whether an sshd AllowUsers/DenyUsers pattern
// (USER or USER@HOST, with * and ? wildcards) names user, and whether it
// is scoped to an address (HOST), which install cannot verify: it does
// not know every Member's tailnet address.
func sshdPatternMatch(pattern, user string) (match, scoped bool) {
	u, _, hasHost := strings.Cut(pattern, "@")
	ok, _ := path.Match(u, user)
	return ok, hasHost
}

// sshdAdmits judges sshd's user and group lists for user (with groups).
// bad is why sshd keeps user out from every address; warn is why it may
// keep some tailnet peers out (an address-scoped AllowUsers or DenyUsers
// pattern), which install reports as unverified instead of failing.
func sshdAdmits(s map[string][]string, user string, groups []string) (bad, warn string) {
	fields := func(k string) []string {
		var out []string
		for _, v := range s[k] {
			out = append(out, strings.Fields(v)...)
		}
		return out
	}
	anyGroup := func(patterns []string) string {
		for _, p := range patterns {
			for _, g := range groups {
				if ok, _ := path.Match(p, g); ok {
					return p
				}
			}
		}
		return ""
	}
	var warns []string
	for _, p := range fields("denyusers") {
		switch m, scoped := sshdPatternMatch(p, user); {
		case m && !scoped:
			return "DenyUsers " + p + " denies " + user + " (a global DenyUsers beats the tailnet Match)", ""
		case m:
			warns = append(warns, "DenyUsers "+p+" denies "+user+" from some addresses")
		}
	}
	if p := anyGroup(fields("denygroups")); p != "" {
		return "DenyGroups " + p + " denies " + user, ""
	}
	if allow := fields("allowusers"); len(allow) > 0 {
		var only []string
		admitted := false
		for _, p := range allow {
			if m, scoped := sshdPatternMatch(p, user); m && !scoped {
				admitted = true
			} else if m {
				only = append(only, p)
			}
		}
		switch {
		case admitted:
		case len(only) > 0:
			warns = append(warns, "AllowUsers admits "+user+" only from some addresses ("+strings.Join(only, " ")+")")
		default:
			return "AllowUsers (" + strings.Join(allow, " ") + ") does not admit " + user, ""
		}
	}
	if allow := fields("allowgroups"); len(allow) > 0 && anyGroup(allow) == "" {
		return "AllowGroups (" + strings.Join(allow, " ") + ") admits none of " + user + "'s groups (" + strings.Join(groups, " ") + ")", ""
	}
	return "", strings.Join(warns, "; ")
}

// sshdUnverified returns the address-scoped sshd user rules install and
// doctor cannot check against every Member's tailnet address.
func sshdUnverified(user string, secs map[string]string) string {
	_, warn := sshdAdmits(sshdSettings(secs["tailnet"]), user, strings.Fields(secs["groups"]))
	if warn == "" {
		return ""
	}
	return "unverified: " + warn + "; check that it admits every Member's tailnet address"
}

// leakKeys are root's settings that the Gate's drop-in must not change.
var leakKeys = []string{"passwordauthentication", "pubkeyauthentication", "permitrootlogin", "x11forwarding", "allowtcpforwarding", "permittty", "forcecommand", "subsystem", "usepam"}

// judgeSSHD checks the effective sshd configuration of a tailnet Gate (the
// sshdEffectiveScript sections, and @@baseline when install captured it)
// and returns what is wrong.
func judgeSSHD(user string, ips []netip.Addr, secs map[string]string) []string {
	var bad []string
	if maj, min, ok := openSSHVersion(secs["version"]); ok && (maj < 7 || maj == 7 && min < 4) {
		bad = append(bad, fmt.Sprintf("OpenSSH %d.%d is too old; a tailnet Gate needs 7.4 or newer", maj, min))
	}
	tn := sshdSettings(secs["tailnet"])
	if len(tn) == 0 {
		return append(bad, "`sshd -T` printed nothing for a tailnet peer")
	}
	want := map[string]string{
		"forcecommand":               gateTailnetCommand(),
		"authorizedkeyscommand":      gateKeysPath + " %u %t %k",
		"authorizedkeyscommanduser":  keysCommandUser,
		"authorizedkeysfile":         "none",
		"authenticationmethods":      "publickey",
		"permittty":                  "no",
		"disableforwarding":          "yes",
		"allowtcpforwarding":         "no",
		"allowstreamlocalforwarding": "no",
		"x11forwarding":              "no",
		"allowagentforwarding":       "no",
		"permittunnel":               "no",
		"permituserrc":               "no",
	}
	for _, k := range sortedKeys(want) {
		if got := strings.Join(tn[k], " "); got != want[k] {
			bad = append(bad, fmt.Sprintf("tailnet peers: %s is %q, want %q", k, got, want[k]))
		}
	}
	if why, _ := sshdAdmits(tn, user, strings.Fields(secs["groups"])); why != "" {
		bad = append(bad, "tailnet peers: "+why)
	}
	for _, v := range tn["acceptenv"] {
		for _, p := range strings.Fields(v) {
			for _, env := range []string{"SSH_CONNECTION", "SSH_CLIENT"} {
				if ok, _ := path.Match(p, env); ok {
					bad = append(bad, "tailnet peers: AcceptEnv "+p+" lets a client set "+env+", which the Gate trusts")
				}
			}
		}
	}
	if !listensOnTailnet(tn, ips) {
		where := "a tailnet address"
		if len(ips) > 0 {
			var addrs []string
			for _, ip := range ips {
				addrs = append(addrs, ip.String())
			}
			where = "the Server's tailnet address (" + strings.Join(addrs, ", ") + ")"
		}
		bad = append(bad, "sshd does not listen on port 22 on "+where+" or its family's wildcard (ListenAddress: "+strings.Join(tn["listenaddress"], ", ")+")")
	}
	if !sshdDenies(sshdSettings(secs["public"]), user) {
		bad = append(bad, "sshd does not deny "+user+" to peers outside the tailnet")
	}
	if !sshdDenies(sshdSettings(secs["publiclocal"]), user) {
		bad = append(bad, "sshd does not deny "+user+" on non-tailnet local addresses")
	}
	other := sshdSettings(secs["other"])
	if strings.Join(other["forcecommand"], " ") == gateTailnetCommand() {
		bad = append(bad, "the Gate's Match applies to other users too")
	}
	if base, ok := secs["baseline"]; ok && strings.TrimSpace(base) != "" {
		b := sshdSettings(base)
		for _, k := range leakKeys {
			if strings.Join(b[k], "|") != strings.Join(other[k], "|") {
				bad = append(bad, fmt.Sprintf("the drop-in changed %s for other users (%q, was %q): sshd does not end Match blocks at the end of included files", k, strings.Join(other[k], " "), strings.Join(b[k], " ")))
			}
		}
	}
	return bad
}

// installTailnetSSHD installs the AuthorizedKeysCommand and the sshd
// drop-in, checks the effective configuration for both address classes,
// and reloads sshd (always, so a daemon that missed an earlier reload
// catches up). A failed check or reload restores the previous drop-in.
func (a *app) installTailnetSSHD(ctx context.Context, h remote.Host, user string, ts *tailscaleSelf) error {
	ips := ts.addrs()
	if len(ips) == 0 {
		err := errors.New("tailscale reports no tailnet address for the Server")
		a.ui.Step(h.Name(), "OpenSSH serves %s only from the tailnet", user).Fail(err, "check `tailscale status` on the Server")
		return &silentError{err}
	}
	step := a.ui.Step(h.Name(), "Authorized keys command %s", gateKeysPath)
	if err := h.Run(ctx, remote.Cmd{Script: rootFileInstallScript(gateKeysPath, "0755"), Stdin: strings.NewReader(gateKeysScript(user, gateTailnetCommand())), Sudo: true}); err != nil {
		step.Fail(err, "")
		return &silentError{err}
	}
	out, err := h.Output(ctx, remote.Cmd{Script: ancestorsScript(gateKeysPath), Sudo: true})
	if err == nil {
		if bad := judgeAncestors(out); len(bad) > 0 {
			err = errors.New(strings.Join(bad, "; "))
		}
	}
	if err != nil {
		step.Fail(err, "sshd ignores an AuthorizedKeysCommand unless it and every directory above it are root-owned and not group or other writable")
		return &silentError{err}
	}
	step.Done()
	step = a.ui.Step(h.Name(), "OpenSSH serves %s only from the tailnet (%s)", user, gateSSHDConfig)
	out, err = h.Output(ctx, remote.Cmd{Script: sshdInstallScript(user, ips[0].String()), Stdin: strings.NewReader(sshdTailnetConfig(user)), Sudo: true})
	if err != nil {
		step.Fail(err, "check `sshd -t` on the Server; a tailnet Gate needs OpenSSH 8.2+ with `Include /etc/ssh/sshd_config.d/*.conf`")
		return &silentError{err}
	}
	secs := doctorSections(out)
	if _, ok := secs["absent"]; ok {
		err := errors.New("no OpenSSH server on the Server")
		step.Fail(err, "install openssh-server; a tailnet Gate is served by OpenSSH")
		return &silentError{err}
	}
	if bad := judgeSSHD(user, ips, secs); len(bad) > 0 {
		_ = h.Run(ctx, remote.Cmd{Script: sshdRestoreScript(), Sudo: true})
		err := errors.New("the effective sshd configuration is not what a tailnet Gate needs: " + strings.Join(bad, "; "))
		step.Fail(err, "sshd must read /etc/ssh/sshd_config.d/*.conf (an `Include` at the top of /etc/ssh/sshd_config), listen on port 22 on the tailnet, admit "+user+" in any AllowUsers/AllowGroups, and the main config must not override the drop-in; the previous drop-in was restored")
		return &silentError{err}
	}
	if w := sshdUnverified(user, secs); w != "" {
		a.ui.Warn("%s", w)
	}
	r, err := h.Output(ctx, remote.Cmd{Script: sshdReloadScript(), Sudo: true})
	if err != nil || strings.TrimSpace(r) != "reloaded" {
		if err == nil {
			err = errors.New("could not reload sshd; restored the previous drop-in")
		}
		step.Fail(err, "check `systemctl status ssh`, then run `yoho access install --network tailscale` again")
		return &silentError{err}
	}
	step.Done()
	return nil
}

// allowGateSSHD removes a tailnet Gate's drop-in when going back to
// public (also finishing an interrupted earlier attempt); on a network
// switch it reloads sshd even with nothing to remove.
func (a *app) allowGateSSHD(ctx context.Context, h remote.Host, switching bool) error {
	out, err := h.Output(ctx, remote.Cmd{Script: sshdAllowScript(switching), Sudo: true})
	if err != nil {
		step := a.ui.Step(h.Name(), "Remove %s (public Gate)", gateSSHDConfig)
		step.Fail(err, "check `sshd -t` and `systemctl status ssh` on the Server, then run `yoho access install --network public` again")
		return &silentError{err}
	}
	if strings.TrimSpace(out) == "removed" {
		a.ui.Step(h.Name(), "Remove %s (public Gate)", gateSSHDConfig).Done()
	}
	return nil
}

// tailnetInstallMessage ends `yoho access install --network tailscale`.
func tailnetInstallMessage(server string, ts *tailscaleSelf) string {
	var b strings.Builder
	b.WriteString("Tailnet Gate installed on " + server + ": OpenSSH serves the Gate user only to tailnet peers, and their Tailscale identity is the credential\n")
	b.WriteString("  the tailnet policy must let Members reach the Server's SSH port (a plain grant, not an ssh rule):\n")
	for _, l := range strings.Split(tailscaleACLSnippet(ts.serverTag()), "\n") {
		b.WriteString("    " + l + "\n")
	}
	if ts == nil || len(ts.Tags) == 0 {
		b.WriteString("  tag the Server so the grant can name it: `tailscale up --advertise-tags=tag:yoho-server`\n")
	}
	b.WriteString("  keep Tailscale SSH off (`tailscale set --ssh=false`): with it on, the Gate refuses to serve\n")
	b.WriteString("  next: `yoho access secrets push`, `yoho access add alice --tailscale alice@example.com`, `yoho access add ci --tailscale-tag tag:yoho-ci`\n")
	b.WriteString("  Members set gate_network: tailscale")
	if addr := ts.Address(); addr != "" {
		b.WriteString(" and gate_address: " + addr)
	}
	b.WriteString(" on the Destination; any SSH key works (Yoho makes one if there is none)")
	return b.String()
}

// selectorConflict refuses a Tailscale selector another Member already
// has: one identity must select one Member.
func selectorConflict(m *gate.Members, name string, mem gate.Member) error {
	for _, other := range sortedKeys(m.Members) {
		o := m.Members[other]
		if other == name {
			continue
		}
		if mem.Tailscale != "" && strings.EqualFold(o.Tailscale, mem.Tailscale) {
			return &hintError{fmt.Sprintf("Member %s already has --tailscale %s", other, o.Tailscale), "one Tailscale identity selects one Member; change or remove the other Member first"}
		}
		if mem.TailscaleTag != "" && o.TailscaleTag == mem.TailscaleTag {
			return &hintError{fmt.Sprintf("Member %s already has --tailscale-tag %s", other, o.TailscaleTag), "one Tailscale identity selects one Member; change or remove the other Member first"}
		}
	}
	return nil
}

// tailnetKeyName is the key Yoho makes for a Member with no SSH key.
const tailnetKeyName = "tailnet-gate_ed25519"

// tailnetIdentity returns Yoho's own passphrase-less key for a tailnet
// Gate, under configDir/yoho, made with keygen on first use. The CLI
// passes it with -i, so ssh offers it whatever the agent, IdentitiesOnly
// or a passphrase on a default key would do; the Gate accepts any key, and
// the tailnet identity is the credential. configErr is os.UserConfigDir's
// error: the key is never written to a relative path.
func tailnetIdentity(configDir string, configErr error, keygen func(path string) error) (string, error) {
	if configErr != nil || configDir == "" || !filepath.IsAbs(configDir) {
		if configErr == nil {
			configErr = fmt.Errorf("%q is not an absolute directory", configDir)
		}
		return "", fmt.Errorf("no place for the tailnet Gate's SSH key (%v); set XDG_CONFIG_HOME or HOME", configErr)
	}
	p := filepath.Join(configDir, "yoho", tailnetKeyName)
	if _, err := os.Stat(p); err == nil {
		return p, nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	if err := keygen(p); err != nil {
		return "", fmt.Errorf("make an SSH key for the tailnet Gate: %w", err)
	}
	return p, nil
}

// sshKeygen makes a passphrase-less ed25519 key at p.
func sshKeygen(p string) error {
	out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "yoho tailnet Gate", "-f", p).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ssh-keygen: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
