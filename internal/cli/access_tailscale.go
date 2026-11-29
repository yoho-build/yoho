package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/remote"
)

// A tailnet Gate (ADR 0022): Members log in as the Gate user over Tailscale
// SSH only, and their tailnet identity selects the Member.

// gateShellPath is the root-owned login shell of the Gate user on a tailnet
// Gate.
const gateShellPath = "/usr/local/lib/yoho/gate-shell"

// gateSSHDConfig is the Gate's sshd drop-in: on a tailnet Gate it makes
// OpenSSH refuse the Gate user, so Tailscale SSH is the only way in.
const gateSSHDConfig = "/etc/ssh/sshd_config.d/yoho-gate.conf"

// sshdCheckAddr is a documentation address (RFC 5737) for `sshd -T -C`.
const sshdCheckAddr = "192.0.2.1"

// gateShellScript is the Gate user's login shell on a tailnet Gate.
// Tailscale SSH has no forced command, so the shell is the forced command:
// it ignores every argument (-c COMMAND, -l) and runs only the Gate, which
// reads one request on stdin. pathEnv and binary are fixed in production
// (remote.SafePath, GateBinary); tests point them at fakes.
func gateShellScript(pathEnv, binary string) string {
	return "#!/bin/sh\n" +
		"# Managed by yoho (`yoho access install --network tailscale`): the login\n" +
		"# shell of the Gate user. Arguments are ignored on purpose; the Gate\n" +
		"# reads one request on stdin and identifies the Member with tailscaled.\n" +
		"PATH=" + remote.Quote(pathEnv) + "\n" +
		"export PATH\n" +
		"exec sudo -n " + remote.Quote(binary) + " gate --via tailscale\n"
}

// sshdDenyConfig is the sshd drop-in of a tailnet Gate.
func sshdDenyConfig(user string) string {
	return "# Managed by yoho (`yoho access install --network tailscale`): Members\n" +
		"# reach the Gate only over Tailscale SSH, never through OpenSSH.\n" +
		"DenyUsers " + user + "\n"
}

// tailscaleSelf is what `tailscale status --json` says about the Server.
type tailscaleSelf struct {
	BackendState string
	DNSName      string
	IPs          []string
	Tags         []string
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

// parseTailscaleStatus reads `tailscale status --json`; empty output (no
// tailscale CLI) is nil.
func parseTailscaleStatus(b []byte) (*tailscaleSelf, error) {
	if len(bytes.TrimSpace(b)) == 0 {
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
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("tailscale status: %w", err)
	}
	t := &tailscaleSelf{BackendState: r.BackendState}
	if r.Self != nil {
		t.DNSName, t.IPs, t.Tags = r.Self.DNSName, r.Self.TailscaleIPs, r.Self.Tags
	}
	return t, nil
}

// tailscaleStatusScript prints `tailscale status --json` without peers, or
// nothing when tailscale is not installed or not running.
const tailscaleStatusScript = "if command -v tailscale >/dev/null 2>&1; then tailscale status --json --peers=false 2>/dev/null || tailscale status --json 2>/dev/null || true; fi"

func tailscaleStatus(ctx context.Context, h remote.Host, sudo bool) (*tailscaleSelf, error) {
	out, err := h.Output(ctx, remote.Cmd{Script: tailscaleStatusScript, Sudo: sudo})
	if err != nil {
		return nil, err
	}
	return parseTailscaleStatus([]byte(out))
}

// pickGateNetwork chooses the Gate network: the --network flag, else the
// Destination's gate_network, else tailscale when the Server is logged in
// to a tailnet and public otherwise. It returns the network and why.
func pickGateNetwork(flag, configured string, st *tailscaleSelf) (string, string, error) {
	n, why := flag, "--network"
	if n == "" {
		n, why = configured, "gate_network"
	}
	switch n {
	case gate.NetworkPublic:
		return n, why, nil
	case gate.NetworkTailscale:
		if !st.LoggedIn() {
			state := "tailscale is not installed"
			if st != nil {
				state = "tailscale is " + st.BackendState
			}
			return "", "", &hintError{"cannot install a tailnet Gate: " + state + " on the Server",
				"install Tailscale on the Server and run `tailscale up --ssh --advertise-tags=tag:yoho-server`, or pass --network public"}
		}
		return n, why, nil
	case "":
	default:
		return "", "", &hintError{fmt.Sprintf("network %q must be public or tailscale", n), "pass --network public or --network tailscale"}
	}
	if st.LoggedIn() {
		return gate.NetworkTailscale, "the Server is logged in to a tailnet", nil
	}
	return gate.NetworkPublic, "the Server is not on a tailnet", nil
}

// serverTag is the tag to name in the ACL snippet: the Server's first tag,
// or a placeholder.
func (t *tailscaleSelf) serverTag() string {
	if t != nil && len(t.Tags) > 0 {
		return t.Tags[0]
	}
	return "tag:yoho-server"
}

// tailscaleACLSnippet is the tailnet policy ssh rule a tailnet Gate needs.
func tailscaleACLSnippet(user, serverTag string) string {
	return `"ssh": [
  {"action": "accept", "src": ["alice@example.com", "tag:yoho-ci"], "dst": ["` + serverTag + `"], "users": ["` + user + `"]}
]`
}

// gateShellInstallScript writes the Gate shell (root-owned, 0755) from stdin.
func gateShellInstallScript() string {
	return "set -eu\numask 0022\nf=" + remote.Quote(gateShellPath) + "\n" +
		"install -d -m 0755 -o root -g root \"$(dirname \"$f\")\"\n" +
		"t=\"$f.yoho-new\"\ntrap 'rm -f \"$t\"' EXIT\ncat > \"$t\"\nchown root:root \"$t\"\nchmod 0755 \"$t\"\nmv -f \"$t\" \"$f\"\ntrap - EXIT\n"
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

// sshdDenyScript installs the drop-in from stdin, checks sshd accepts it
// and that it refuses the Gate user, and reloads sshd when it changed. It
// prints one word: absent (no OpenSSH server), denied, noinclude (sshd does
// not read sshd_config.d) or noreload.
func sshdDenyScript(user string) string {
	q := remote.Quote(user)
	return "set -eu\nPATH=\"$PATH:/usr/sbin:/sbin\"\n" + reloadSSHDFunc +
		"if ! command -v sshd >/dev/null 2>&1; then cat >/dev/null; echo absent; exit 0; fi\n" +
		"f=" + remote.Quote(gateSSHDConfig) + "\n" +
		"install -d -m 0755 -o root -g root \"$(dirname \"$f\")\"\n" +
		"t=\"$f.yoho-new\"\ntrap 'rm -f \"$t\"' EXIT\ncat > \"$t\"\nchown root:root \"$t\"\nchmod 0644 \"$t\"\n" +
		"changed=1\nif [ -f \"$f\" ] && cmp -s \"$t\" \"$f\"; then changed=0; fi\n" +
		"mv -f \"$t\" \"$f\"\ntrap - EXIT\n" +
		"if ! sshd -t; then rm -f \"$f\"; echo 'sshd -t refused the Gate drop-in; removed it' >&2; exit 1; fi\n" +
		"if ! sshd -T -C user=" + q + ",host=yoho-check,addr=" + sshdCheckAddr + " 2>/dev/null | grep -i '^denyusers' | tr ' ' '\\n' | grep -qx " + q + "; then echo noinclude; exit 0; fi\n" +
		"if [ \"$changed\" = 1 ] && ! reload_sshd; then echo noreload; exit 0; fi\n" +
		"echo denied\n"
}

// sshdAllowScript removes the drop-in of an earlier tailnet install (back to
// public) and reloads sshd. It prints removed or none.
func sshdAllowScript() string {
	return "set -eu\nPATH=\"$PATH:/usr/sbin:/sbin\"\n" + reloadSSHDFunc +
		"f=" + remote.Quote(gateSSHDConfig) + "\n" +
		"if [ ! -e \"$f\" ]; then echo none; exit 0; fi\nrm -f \"$f\"\n" +
		"if command -v sshd >/dev/null 2>&1 && sshd -t; then reload_sshd || true; fi\n" +
		"echo removed\n"
}

// installGateShell installs the Gate shell (tailnet Gate).
func (a *app) installGateShell(ctx context.Context, h remote.Host) error {
	step := a.ui.Step(h.Name(), "Gate shell %s", gateShellPath)
	if err := h.Run(ctx, remote.Cmd{Script: gateShellInstallScript(), Stdin: strings.NewReader(gateShellScript(remote.SafePath, GateBinary)), Sudo: true}); err != nil {
		step.Fail(err, "")
		return &silentError{err}
	}
	step.Done()
	return nil
}

// denyGateSSHD makes OpenSSH refuse the Gate user (tailnet Gate).
func (a *app) denyGateSSHD(ctx context.Context, h remote.Host, user string) error {
	step := a.ui.Step(h.Name(), "OpenSSH refuses %s (%s)", user, gateSSHDConfig)
	out, err := h.Output(ctx, remote.Cmd{Script: sshdDenyScript(user), Stdin: strings.NewReader(sshdDenyConfig(user)), Sudo: true})
	if err != nil {
		step.Fail(err, "check `sshd -t` on the Server")
		return &silentError{err}
	}
	switch strings.TrimSpace(out) {
	case "absent":
		step.Done("no OpenSSH server")
	case "denied":
		step.Done()
	case "noreload":
		err := fmt.Errorf("could not reload sshd")
		step.Fail(err, "reload it yourself (`systemctl reload ssh`), then run `yoho doctor`")
		return &silentError{err}
	default:
		err := fmt.Errorf("sshd does not read %s, so it still accepts %s", gateSSHDConfig, user)
		step.Fail(err, "add `Include /etc/ssh/sshd_config.d/*.conf` at the top of /etc/ssh/sshd_config (or `DenyUsers "+user+"`), then run `yoho access install` again")
		return &silentError{err}
	}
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

// tailnetInstallMessage ends `yoho access install --network tailscale`: the
// tailnet policy rule the operator must add, and what Members set.
func tailnetInstallMessage(server, user string, ts *tailscaleSelf) string {
	var b strings.Builder
	b.WriteString("Tailnet Gate installed on " + server + ": Members reach it only over Tailscale SSH as " + user + "\n")
	b.WriteString("  add an ssh rule to the tailnet policy (list your Members' logins and CI tags in src):\n")
	for _, l := range strings.Split(tailscaleACLSnippet(user, ts.serverTag()), "\n") {
		b.WriteString("    " + l + "\n")
	}
	if ts == nil || len(ts.Tags) == 0 {
		b.WriteString("  an ssh rule's dst must be a tag: tag the Server with `tailscale up --ssh --advertise-tags=tag:yoho-server`\n")
	}
	b.WriteString("  next: `yoho access secrets push`, `yoho access add alice --tailscale alice@example.com`, `yoho access add ci --tailscale-tag tag:yoho-ci`\n")
	b.WriteString("  Members set gate_network: tailscale")
	if addr := ts.Address(); addr != "" {
		b.WriteString(" and gate_address: " + addr)
	}
	b.WriteString(" on the Destination")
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
