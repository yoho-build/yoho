package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/remote"
)

// gateDoctorScript reads what doctor needs to judge the Gate, in sections
// that start with "@@name". Read-only. tailscale's prefs and the sshd
// sections need root.
func gateDoctorScript(user string) string {
	k := remote.Quote(gateKeysPath)
	return "set -u\nPATH=\"$PATH:/usr/sbin:/sbin\"\n" +
		"f=" + remote.Quote(GateConfigPath) + "\n" +
		"if [ ! -f \"$f\" ]; then\n" +
		"  if " + gateLegacyCond(user, GatePendingPath, sudoersPath) + "; then echo '@@legacy'\n" + tailscaleProbeScript + "  else echo '@@absent'; fi\n" +
		"  exit 0\nfi\n" +
		"echo '@@gate.json'; cat \"$f\"; echo\n" +
		"if grep -Eq '\"network\"[[:space:]]*:[[:space:]]*\"tsnet\"' \"$f\"; then\n" + tsnetProbeScript() + "  exit 0\nfi\n" +
		"echo '@@keys'; if [ -f " + k + " ]; then sha256sum " + k + " | cut -d' ' -f1; fi\n" +
		"echo '@@ancestors'\n" + ancestorsScript(gateKeysPath) +
		tailscaleProbeScript +
		"echo '@@sshd'\n" +
		"if ! command -v sshd >/dev/null 2>&1; then echo absent\n" +
		"elif [ \"$(id -u)\" != 0 ]; then echo noroot\n" +
		"else echo ok\n" + sshdEffectiveScript(user, doctorLaddr) + "fi\n"
}

// doctorSections splits output into sections that start with "@@name".
func doctorSections(out string) map[string]string {
	secs := map[string]string{}
	name := ""
	var b strings.Builder
	flush := func() {
		if name != "" {
			secs[name] = strings.TrimSpace(b.String())
		}
		b.Reset()
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "@@") {
			flush()
			name = strings.TrimPrefix(strings.TrimSpace(l), "@@")
			secs[name] = ""
			continue
		}
		b.WriteString(l + "\n")
	}
	flush()
	return secs
}

func checkDoctorGate(ctx context.Context, a *app, h plan.NamedHost) []doctorFinding {
	user := a.gateUser()
	out, err := h.Host.Output(ctx, remote.Cmd{Script: gateDoctorScript(user), Sudo: h.Server.Sudo})
	if err != nil {
		return []doctorFinding{{Check: "gate", Severity: severityWarning, Subject: h.Name, Message: "Gate check failed: " + err.Error(), Hint: "check " + GateConfigPath + " on the Server"}}
	}
	return gateDoctorFindings(h.Name, user, out)
}

// gateDoctorFindings judges a Gate from gateDoctorScript output. A tailnet
// Gate needs tailscaled logged in, Tailscale SSH confirmed off, the
// AuthorizedKeysCommand (and every directory above it) root-owned and this
// version's, and sshd serving the Gate user only from the tailnet, with
// forwarding off, listening on the tailnet.
func gateDoctorFindings(server, user, out string) []doctorFinding {
	secs := doctorSections(out)
	_, legacy := secs["legacy"]
	raw, ok := secs["gate.json"]
	if !ok && !legacy {
		return nil // no Gate on this Server
	}
	f := func(sev, msg, hint string) doctorFinding {
		return doctorFinding{Check: "gate", Severity: sev, Subject: server, Message: msg, Hint: hint}
	}
	var conf GateConfig // a Gate older than gate.json is public
	if ok {
		if err := json.Unmarshal([]byte(raw), &conf); err != nil {
			return []doctorFinding{f(severityError, GateConfigPath+" is not valid JSON: "+err.Error(), "run `yoho access install`")}
		}
	}
	switch conf.Network {
	case "", gate.NetworkPublic:
		res := []doctorFinding{f(severityInfo, "Gate: public network (Members use restricted OpenSSH keys)", "")}
		if ts, err := parseTailscaleStatus([]byte(secs["status"]), []byte(secs["prefs"])); err == nil && ts.LoggedIn() && !ts.sshOff() {
			res = append(res, f(severityWarning, "Gate: "+publicTailscaleSSHWarning, "check the tailnet policy's \"ssh\" rules; run doctor with root if Tailscale SSH could not be confirmed off"))
		}
		return res
	case gate.NetworkTsnet:
		return tsnetDoctorFindings(server, conf, out, time.Now())
	case gate.NetworkTailscale:
	default:
		return []doctorFinding{f(severityError, fmt.Sprintf("%s: unknown network %q", GateConfigPath, conf.Network), "run `yoho access install --network tsnet`, `--network tailscale` or `--network public`")}
	}
	reinstall := "run `yoho access install --network tailscale`"
	var res []doctorFinding
	ts, err := parseTailscaleStatus([]byte(secs["status"]), []byte(secs["prefs"]))
	switch {
	case err != nil:
		res = append(res, f(severityError, "tailnet Gate: cannot read tailscale's state: "+err.Error(), "check tailscaled on the Server"))
	case ts == nil:
		res = append(res, f(severityError, "tailnet Gate: tailscale is not installed or tailscaled is not running, so the Gate refuses every Member", "install Tailscale and run `tailscale up` on the Server"))
	case !ts.LoggedIn():
		res = append(res, f(severityError, "tailnet Gate: tailscale is "+ts.BackendState+", so the Gate refuses every Member", "run `tailscale up` on the Server"))
	default:
		res = append(res, f(severityInfo, "tailnet Gate: tailscale is logged in as "+ts.Address(), ""))
	}
	switch {
	case ts == nil:
	case !ts.RunSSHKnown && strings.TrimSpace(secs["sshd"]) == "noroot":
		res = append(res, f(severityWarning, "tailnet Gate: cannot check whether Tailscale SSH is off without sudo", "give the deploy user sudo (servers.<name>.sudo: true) or run doctor as root"))
	case !ts.RunSSHKnown:
		res = append(res, f(severityError, "tailnet Gate: cannot confirm that Tailscale SSH is off, so the Gate refuses every Member", "run doctor with root (servers.<name>.sudo: true); "+tailscaleSSHHint))
	case ts.RunSSH:
		res = append(res, f(severityError, "tailnet Gate: Tailscale SSH is on: it answers tailnet port 22 for the Gate user with a shell, so the Gate refuses every Member", tailscaleSSHHint))
	}
	want := fmt.Sprintf("%x", sha256.Sum256([]byte(gateKeysScript(user, gateTailnetCommand()))))
	switch ks := strings.TrimSpace(secs["keys"]); {
	case ks == "":
		res = append(res, f(severityError, "tailnet Gate: "+gateKeysPath+" is missing", reinstall))
	case ks != want:
		res = append(res, f(severityWarning, "tailnet Gate: "+gateKeysPath+" differs from this yoho version's", reinstall))
	}
	if ks := strings.TrimSpace(secs["keys"]); ks != "" {
		for _, b := range judgeAncestors(secs["ancestors"]) {
			res = append(res, f(severityError, "tailnet Gate: "+b+"; sshd ignores the AuthorizedKeysCommand", "fix the ownership and mode, or "+reinstall))
		}
	}
	switch strings.TrimSpace(secs["sshd"]) {
	case "absent":
		res = append(res, f(severityError, "tailnet Gate: no OpenSSH server, so Members cannot connect", "install openssh-server, then "+reinstall))
	case "noroot":
		res = append(res, f(severityWarning, "tailnet Gate: cannot check sshd's effective configuration without root", "give the deploy user sudo (servers.<name>.sudo: true) or run doctor as root"))
	default:
		if bad := judgeSSHD(user, ts.addrs(), secs); len(bad) > 0 {
			for _, b := range bad {
				res = append(res, f(severityError, "tailnet Gate: "+b, reinstall+"; sshd must read "+gateSSHDConfig))
			}
		} else {
			res = append(res, f(severityInfo, "tailnet Gate: OpenSSH serves "+user+" only to tailnet peers, with forwarding off", ""))
		}
		if w := sshdUnverified(user, secs); w != "" {
			res = append(res, f(severityWarning, "tailnet Gate: "+w, "an address-scoped AllowUsers or DenyUsers entry may keep some Members out"))
		}
	}
	addr := ts.Address()
	if addr == "" {
		addr = "SERVER"
	}
	res = append(res, f(severityInfo, "tailnet Gate: doctor cannot read the tailnet policy",
		"the policy needs a grant from your Members to tcp:22 on the Server; test it with `ssh "+user+"@"+addr+"` from a Member's device"))
	return res
}

// modeSafe reports an octal mode without group or other write bits.
func modeSafe(mode string) bool {
	var m int
	if _, err := fmt.Sscanf(mode, "%o", &m); err != nil {
		return false
	}
	return m&0o022 == 0
}
