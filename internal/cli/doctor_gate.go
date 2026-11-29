package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/remote"
)

// gateDoctorScript reads what doctor needs to judge the Gate, in sections
// that start with "@@name". Read-only.
func gateDoctorScript(user string) string {
	q := remote.Quote(user)
	p := remote.Quote(gateShellPath)
	return "set -u\nPATH=\"$PATH:/usr/sbin:/sbin\"\n" +
		"f=" + remote.Quote(GateConfigPath) + "\n" +
		"if [ ! -f \"$f\" ]; then echo '@@absent'; exit 0; fi\n" +
		"echo '@@gate.json'; cat \"$f\"; echo\n" +
		"echo '@@shell'; getent passwd " + q + " | cut -d: -f7\n" +
		"echo '@@gate-shell'; if [ -f " + p + " ]; then stat -c '%u %a' " + p + "; sha256sum " + p + " | cut -d' ' -f1; fi\n" +
		"echo '@@tailscale'; " + tailscaleStatusScript + "\n" +
		"echo '@@sshd'\n" +
		"if ! command -v sshd >/dev/null 2>&1; then echo absent\n" +
		"elif [ \"$(id -u)\" != 0 ]; then echo noroot\n" +
		"else sshd -T -C user=" + q + ",host=yoho-doctor,addr=" + sshdCheckAddr + " 2>/dev/null | grep -i '^denyusers' || echo none; fi\n"
}

// doctorSections splits gateDoctorScript output.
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
// Gate needs tailscaled logged in, the Gate shell (root-owned, this
// version) as the Gate user's shell, and OpenSSH refusing the Gate user.
func gateDoctorFindings(server, user, out string) []doctorFinding {
	secs := doctorSections(out)
	if _, ok := secs["gate.json"]; !ok {
		return nil // no Gate on this Server
	}
	f := func(sev, msg, hint string) doctorFinding {
		return doctorFinding{Check: "gate", Severity: sev, Subject: server, Message: msg, Hint: hint}
	}
	var conf GateConfig
	if err := json.Unmarshal([]byte(secs["gate.json"]), &conf); err != nil {
		return []doctorFinding{f(severityError, GateConfigPath+" is not valid JSON: "+err.Error(), "run `yoho access install`")}
	}
	switch conf.Network {
	case "", gate.NetworkPublic:
		return []doctorFinding{f(severityInfo, "Gate: public network (Members use restricted OpenSSH keys)", "")}
	case gate.NetworkTailscale:
	default:
		return []doctorFinding{f(severityError, fmt.Sprintf("%s: unknown network %q", GateConfigPath, conf.Network), "run `yoho access install --network tailscale` or `--network public`")}
	}
	reinstall := "run `yoho access install --network tailscale`"
	var res []doctorFinding
	ts, err := parseTailscaleStatus([]byte(secs["tailscale"]))
	switch {
	case err != nil:
		res = append(res, f(severityError, "tailnet Gate: cannot read `tailscale status`: "+err.Error(), "check tailscaled on the Server"))
	case ts == nil:
		res = append(res, f(severityError, "tailnet Gate: tailscale is not installed or tailscaled is not running, so the Gate refuses every Member", "install Tailscale and run `tailscale up --ssh` on the Server"))
	case !ts.LoggedIn():
		res = append(res, f(severityError, "tailnet Gate: tailscale is "+ts.BackendState+", so the Gate refuses every Member", "run `tailscale up --ssh` on the Server"))
	default:
		res = append(res, f(severityInfo, "tailnet Gate: tailscale is logged in as "+ts.Address(), ""))
	}
	if sh := secs["shell"]; sh != gateShellPath {
		if sh == "" {
			res = append(res, f(severityError, "tailnet Gate: the Gate user "+user+" does not exist", reinstall))
		} else {
			res = append(res, f(severityError, "tailnet Gate: the login shell of "+user+" is "+sh+", not "+gateShellPath, reinstall))
		}
	}
	gs := strings.Fields(secs["gate-shell"])
	want := fmt.Sprintf("%x", sha256.Sum256([]byte(gateShellScript(remote.SafePath, GateBinary))))
	switch {
	case len(gs) < 3:
		res = append(res, f(severityError, "tailnet Gate: "+gateShellPath+" is missing", reinstall))
	case gs[0] != "0" || !modeSafe(gs[1]):
		res = append(res, f(severityError, fmt.Sprintf("tailnet Gate: %s must be owned by root and not writable by group or others (uid %s, mode %s)", gateShellPath, gs[0], gs[1]), reinstall))
	case gs[2] != want:
		res = append(res, f(severityWarning, "tailnet Gate: "+gateShellPath+" differs from this yoho version's", reinstall))
	}
	switch sshd := secs["sshd"]; {
	case sshd == "absent":
		res = append(res, f(severityInfo, "tailnet Gate: no OpenSSH server, so Tailscale SSH is the only way in", ""))
	case sshd == "noroot":
		res = append(res, f(severityWarning, "tailnet Gate: cannot check that OpenSSH refuses "+user+" without root", "give the deploy user sudo (servers.<name>.sudo: true) or run doctor as root"))
	case denyUsersHas(sshd, user):
		res = append(res, f(severityInfo, "tailnet Gate: OpenSSH refuses "+user, ""))
	default:
		res = append(res, f(severityError, "tailnet Gate: OpenSSH still accepts "+user+", so restricted keys bypass the tailnet", reinstall+"; sshd must read "+gateSSHDConfig))
	}
	addr := ts.Address()
	if addr == "" {
		addr = "SERVER"
	}
	res = append(res, f(severityInfo, "tailnet Gate: doctor cannot read the tailnet policy",
		`the policy needs an ssh rule with "users": ["`+user+`"] for your Members; test it with `+"`ssh "+user+"@"+addr+"`"+` from a Member's device`))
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

// denyUsersHas reports whether `sshd -T` denyusers lines name user.
func denyUsersHas(sshd, user string) bool {
	for _, l := range strings.Split(sshd, "\n") {
		f := strings.Fields(l)
		if len(f) > 1 && strings.EqualFold(f[0], "denyusers") {
			for _, u := range f[1:] {
				if u == user {
					return true
				}
			}
		}
	}
	return false
}
