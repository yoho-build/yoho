package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/remote"
)

// A tailnet Gate (ADR 0022): OpenSSH serves the Gate user only to peers on
// the tailnet, with a ForceCommand that identifies the Member through
// tailscaled, and refuses the Gate user from anywhere else.

// gateKeysPath is the root-owned AuthorizedKeysCommand of a tailnet Gate.
const gateKeysPath = "/usr/local/lib/yoho/gate-keys"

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
		"\tDenyUsers " + user + "\n"
}

// tailscaleSelf is what tailscale says about the Server.
type tailscaleSelf struct {
	BackendState string
	DNSName      string
	IPs          []string
	Tags         []string
	// RunSSH: Tailscale SSH is on, so tailscaled answers tailnet port 22
	// and OpenSSH never sees those connections.
	RunSSH bool
}

// LoggedIn reports a node that is up on a tailnet.
func (t *tailscaleSelf) LoggedIn() bool { return t != nil && t.BackendState == "Running" }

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
// prefs`; empty status (no tailscale CLI, no tailscaled) is nil.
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
	if len(bytes.TrimSpace(prefs)) > 0 {
		var p struct{ RunSSH bool }
		if err := json.Unmarshal(prefs, &p); err != nil {
			return nil, fmt.Errorf("tailscale debug prefs: %w", err)
		}
		t.RunSSH = p.RunSSH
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

// gateNetworkChoice is what `access install` decided.
type gateNetworkChoice struct {
	Network string
	Why     string
	// Switch: an existing Gate changes network.
	Switch bool
}

// pickGateNetwork chooses the Gate network: --network, else gate_network,
// else the network recorded in an existing gate.json (recorded non-nil),
// else, for a first install only, tailscale when the Server is logged in
// to a tailnet and Tailscale SSH does not take the Gate port, and public
// otherwise. A tailnet Gate needs a logged-in node and a port tailscaled
// does not answer.
func pickGateNetwork(flag, configured string, recorded *GateConfig, st *tailscaleSelf, port int) (gateNetworkChoice, error) {
	c := gateNetworkChoice{Network: flag, Why: "--network"}
	if c.Network == "" {
		c.Network, c.Why = configured, "gate_network"
	}
	if c.Network == "" && recorded != nil {
		c.Network, c.Why = recorded.Network, "kept from "+GateConfigPath
		if c.Network == "" {
			c.Network = gate.NetworkPublic
		}
	}
	hijacked := st != nil && st.RunSSH && (port == 0 || port == 22)
	switch c.Network {
	case gate.NetworkPublic:
	case gate.NetworkTailscale:
		if !st.LoggedIn() {
			state := "tailscale is not installed"
			if st != nil {
				state = "tailscale is " + st.BackendState
			}
			return c, &hintError{"cannot install a tailnet Gate: " + state + " on the Server",
				"install Tailscale on the Server and run `tailscale up --advertise-tags=tag:yoho-server`, or pass --network public"}
		}
		if hijacked {
			return c, &hintError{"cannot install a tailnet Gate: Tailscale SSH is on, so tailscaled answers tailnet port 22 and OpenSSH never sees Members",
				"turn it off with `tailscale set --ssh=false`, or make sshd also listen on another port (e.g. `Port 2222`) and pass --gate-port 2222 (Members set gate_address HOST:2222)"}
		}
	case "":
		switch {
		case st.LoggedIn() && !hijacked:
			c.Network, c.Why = gate.NetworkTailscale, "first install; the Server is logged in to a tailnet"
		case st.LoggedIn():
			c.Network, c.Why = gate.NetworkPublic, "first install; Tailscale SSH takes tailnet port 22"
		default:
			c.Network, c.Why = gate.NetworkPublic, "first install; the Server is not on a tailnet"
		}
	default:
		return c, &hintError{fmt.Sprintf("network %q must be public or tailscale", c.Network), "pass --network public or --network tailscale"}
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
// selector on a tailnet Gate, those without a key on a public one.
func strandedMembers(network string, members map[string]*gate.Members, keyed map[string]bool) []string {
	var out []string
	for _, ad := range sortedKeys(members) {
		for _, name := range sortedKeys(members[ad].Members) {
			mem := members[ad].Members[name]
			if network == gate.NetworkTailscale && len(mem.Selectors()) == 0 ||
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

// readGateConfig reads gate.json on the Server; nil when there is none.
func readGateConfig(ctx context.Context, h remote.Host) (*GateConfig, error) {
	b, err := h.ReadFile(ctx, GateConfigPath, true)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c GateConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", GateConfigPath, err)
	}
	return &c, nil
}

// tailscaleACLSnippet is the tailnet policy grant a tailnet Gate needs:
// plain network access to the Gate port on the Server, not an ssh rule.
func tailscaleACLSnippet(serverTag string, port int) string {
	if port == 0 {
		port = 22
	}
	return `"grants": [
  {"src": ["alice@example.com", "tag:yoho-ci"], "dst": ["` + serverTag + `"], "ip": ["tcp:` + strconv.Itoa(port) + `"]}
]`
}

// rootFileInstallScript writes a root-owned file of mode from stdin.
func rootFileInstallScript(p, mode string) string {
	return "set -eu\numask 0022\nf=" + remote.Quote(p) + "\n" +
		"install -d -m 0755 -o root -g root \"$(dirname \"$f\")\"\n" +
		"t=\"$f.yoho-new\"\ntrap 'rm -f \"$t\"' EXIT\ncat > \"$t\"\nchown root:root \"$t\"\nchmod " + mode + " \"$t\"\nmv -f \"$t\" \"$f\"\ntrap - EXIT\n"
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

// sshdEffectiveScript prints `sshd -T` for the cases a tailnet Gate cares
// about, as sections: tailnet (peer and local address on the tailnet),
// public (peer outside), publiclocal (local address outside), other (another
// user from the tailnet, to catch a Match that leaks), plus the OpenSSH
// version. Needs root.
func sshdEffectiveScript(user string, port int) string {
	if port == 0 {
		port = 22
	}
	q := remote.Quote(user)
	spec := func(u, addr, laddr string) string {
		return "sshd -T -C user=" + u + ",host=yoho-check,addr=" + addr + ",laddr=" + laddr + ",lport=" + strconv.Itoa(port) + " 2>&1 || true\n"
	}
	return "echo '@@version'; ssh -V 2>&1 || true\n" +
		"echo '@@tailnet'; " + spec(q, checkTailnetPeer, checkTailnetLocal) +
		"echo '@@public'; " + spec(q, checkPublicPeer, checkTailnetLocal) +
		"echo '@@publiclocal'; " + spec(q, checkTailnetPeer, checkPublicLocal) +
		"echo '@@other'; " + spec("root", checkTailnetPeer, checkTailnetLocal)
}

// sshdInstallScript installs the drop-in from stdin (keeping the previous
// one as .yoho-old), checks it with `sshd -t` (restoring on failure), and
// prints @@changed and the sshdEffectiveScript sections. Without an
// OpenSSH server it prints only @@absent.
func sshdInstallScript(user string, port int) string {
	return "set -eu\nPATH=\"$PATH:/usr/sbin:/sbin\"\n" +
		"if ! command -v sshd >/dev/null 2>&1; then cat >/dev/null; echo '@@absent'; exit 0; fi\n" +
		"f=" + remote.Quote(gateSSHDConfig) + "\n" +
		"install -d -m 0755 -o root -g root \"$(dirname \"$f\")\"\n" +
		"t=\"$f.yoho-new\"\ntrap 'rm -f \"$t\"' EXIT\ncat > \"$t\"\nchown root:root \"$t\"\nchmod 0644 \"$t\"\n" +
		"changed=1\nif [ -f \"$f\" ] && cmp -s \"$t\" \"$f\"; then changed=0; fi\n" +
		"rm -f \"$f.yoho-old\"\nif [ -f \"$f\" ]; then cp -p \"$f\" \"$f.yoho-old\"; fi\n" +
		"mv -f \"$t\" \"$f\"\ntrap - EXIT\n" +
		"if ! sshd -t; then\n  if [ -f \"$f.yoho-old\" ]; then mv -f \"$f.yoho-old\" \"$f\"; else rm -f \"$f\"; fi\n" +
		"  echo 'sshd -t refused the Gate drop-in; restored the previous one' >&2; exit 1\nfi\n" +
		"echo '@@changed'; echo \"$changed\"\n" +
		sshdEffectiveScript(user, port)
}

// sshdRestoreScript puts the previous drop-in back after a failed check.
func sshdRestoreScript() string {
	return "set -eu\nf=" + remote.Quote(gateSSHDConfig) + "\n" +
		"if [ -f \"$f.yoho-old\" ]; then mv -f \"$f.yoho-old\" \"$f\"; else rm -f \"$f\"; fi\n"
}

// sshdReloadScript reloads sshd and drops the backup; prints reloaded or
// noreload.
func sshdReloadScript() string {
	return "set -eu\nPATH=\"$PATH:/usr/sbin:/sbin\"\n" + reloadSSHDFunc +
		"rm -f " + remote.Quote(gateSSHDConfig+".yoho-old") + "\n" +
		"if reload_sshd; then echo reloaded; else echo noreload; fi\n"
}

// sshdAllowScript removes the drop-in of a tailnet Gate (back to public)
// and reloads sshd. It prints removed or none.
func sshdAllowScript() string {
	return "set -eu\nPATH=\"$PATH:/usr/sbin:/sbin\"\n" + reloadSSHDFunc +
		"f=" + remote.Quote(gateSSHDConfig) + "\n" +
		"if [ ! -e \"$f\" ]; then echo none; exit 0; fi\nrm -f \"$f\" \"$f.yoho-old\"\n" +
		"if command -v sshd >/dev/null 2>&1 && sshd -t; then reload_sshd || true; fi\n" +
		"echo removed\n"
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

// judgeSSHD checks the effective sshd configuration of a tailnet Gate (the
// sshdEffectiveScript sections) and returns what is wrong.
func judgeSSHD(user string, port int, secs map[string]string) []string {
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
	if sshdDenies(tn, user) {
		bad = append(bad, "tailnet peers: sshd denies "+user+" (a global DenyUsers beats the tailnet Match)")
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
	if !sshdDenies(sshdSettings(secs["public"]), user) {
		bad = append(bad, "sshd does not deny "+user+" to peers outside the tailnet")
	}
	if !sshdDenies(sshdSettings(secs["publiclocal"]), user) {
		bad = append(bad, "sshd does not deny "+user+" on non-tailnet local addresses")
	}
	if fc := strings.Join(sshdSettings(secs["other"])["forcecommand"], " "); fc == gateTailnetCommand() {
		bad = append(bad, "the Gate's Match applies to other users too (sshd does not end Match blocks at the end of included files)")
	}
	if port != 0 && port != 22 {
		listening := slices.Contains(tn["port"], strconv.Itoa(port))
		for _, la := range tn["listenaddress"] {
			listening = listening || strings.HasSuffix(la, ":"+strconv.Itoa(port))
		}
		if !listening {
			bad = append(bad, fmt.Sprintf("sshd does not listen on port %d", port))
		}
	}
	return bad
}

// installTailnetSSHD installs the AuthorizedKeysCommand and the sshd
// drop-in, checks the effective configuration for both address classes,
// and reloads sshd. A failed check restores the previous drop-in.
func (a *app) installTailnetSSHD(ctx context.Context, h remote.Host, user string, port int) error {
	step := a.ui.Step(h.Name(), "Authorized keys command %s", gateKeysPath)
	if err := h.Run(ctx, remote.Cmd{Script: rootFileInstallScript(gateKeysPath, "0755"), Stdin: strings.NewReader(gateKeysScript(user, gateTailnetCommand())), Sudo: true}); err != nil {
		step.Fail(err, "")
		return &silentError{err}
	}
	step.Done()
	step = a.ui.Step(h.Name(), "OpenSSH serves %s only from the tailnet (%s)", user, gateSSHDConfig)
	out, err := h.Output(ctx, remote.Cmd{Script: sshdInstallScript(user, port), Stdin: strings.NewReader(sshdTailnetConfig(user)), Sudo: true})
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
	if bad := judgeSSHD(user, port, secs); len(bad) > 0 {
		_ = h.Run(ctx, remote.Cmd{Script: sshdRestoreScript(), Sudo: true})
		err := errors.New("the effective sshd configuration is not what a tailnet Gate needs: " + strings.Join(bad, "; "))
		step.Fail(err, "sshd must read /etc/ssh/sshd_config.d/*.conf (an `Include` at the top of /etc/ssh/sshd_config) and the main config must not override it; the previous drop-in was restored")
		return &silentError{err}
	}
	if secs["changed"] == "1" {
		r, err := h.Output(ctx, remote.Cmd{Script: sshdReloadScript(), Sudo: true})
		if err != nil || strings.TrimSpace(r) != "reloaded" {
			if err == nil {
				err = errors.New("could not reload sshd")
			}
			step.Fail(err, "reload it yourself (`systemctl reload ssh`), then run `yoho doctor`")
			return &silentError{err}
		}
	}
	step.Done()
	return nil
}

// allowGateSSHD removes a tailnet Gate's drop-in when going back to public.
func (a *app) allowGateSSHD(ctx context.Context, h remote.Host) error {
	out, err := h.Output(ctx, remote.Cmd{Script: sshdAllowScript(), Sudo: true})
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "removed" {
		a.ui.Step(h.Name(), "Remove %s (public Gate)", gateSSHDConfig).Done()
	}
	return nil
}

// tailnetInstallMessage ends `yoho access install --network tailscale`.
func tailnetInstallMessage(server string, ts *tailscaleSelf, port int) string {
	var b strings.Builder
	b.WriteString("Tailnet Gate installed on " + server + ": OpenSSH serves the Gate user only to tailnet peers, and their Tailscale identity is the credential\n")
	b.WriteString("  the tailnet policy must let Members reach the Server's SSH port (a plain grant, not an ssh rule):\n")
	for _, l := range strings.Split(tailscaleACLSnippet(ts.serverTag(), port), "\n") {
		b.WriteString("    " + l + "\n")
	}
	if ts == nil || len(ts.Tags) == 0 {
		b.WriteString("  tag the Server so the grant can name it: `tailscale up --advertise-tags=tag:yoho-server`\n")
	}
	b.WriteString("  next: `yoho access secrets push`, `yoho access add alice --tailscale alice@example.com`, `yoho access add ci --tailscale-tag tag:yoho-ci`\n")
	b.WriteString("  Members set gate_network: tailscale")
	if addr := ts.Address(); addr != "" {
		if port != 0 && port != 22 {
			addr += ":" + strconv.Itoa(port)
		}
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

// tailnetIdentity returns the key to offer a tailnet Gate: "" when ssh has
// one already (an agent, or a default key in ~/.ssh), else Yoho's own key
// under configDir/yoho, made with keygen on first use. The Gate accepts
// any key; the tailnet identity is the credential.
func tailnetIdentity(home, configDir string, agent bool, keygen func(path string) error) (string, error) {
	if agent {
		return "", nil
	}
	for _, k := range []string{"id_ed25519", "id_ecdsa", "id_ed25519_sk", "id_ecdsa_sk", "id_rsa"} {
		if _, err := os.Stat(filepath.Join(home, ".ssh", k)); err == nil {
			return "", nil
		}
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
