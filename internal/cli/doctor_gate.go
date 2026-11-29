package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/remote"
)

// gateDoctorScript reads what doctor needs to judge the Gate, in sections
// that start with "@@name". Read-only. The sshd sections need root.
func gateDoctorScript(user string, port int) string {
	k := remote.Quote(gateKeysPath)
	return "set -u\nPATH=\"$PATH:/usr/sbin:/sbin\"\n" +
		"f=" + remote.Quote(GateConfigPath) + "\n" +
		"if [ ! -f \"$f\" ]; then echo '@@absent'; exit 0; fi\n" +
		"echo '@@gate.json'; cat \"$f\"; echo\n" +
		"echo '@@keys'; if [ -f " + k + " ]; then stat -c '%u %a' " + k + "; stat -c '%u %a' \"$(dirname " + k + ")\"; sha256sum " + k + " | cut -d' ' -f1; fi\n" +
		tailscaleProbeScript +
		"echo '@@sshd'\n" +
		"if ! command -v sshd >/dev/null 2>&1; then echo absent\n" +
		"elif [ \"$(id -u)\" != 0 ]; then echo noroot\n" +
		"else echo ok\n" + sshdEffectiveScript(user, port) + "fi\n"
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
	// The port is in gate.json; read it first so sshd is checked on it.
	port := 0
	if b, err := h.Host.ReadFile(ctx, GateConfigPath, h.Server.Sudo); err == nil {
		var c GateConfig
		if json.Unmarshal(b, &c) == nil {
			port = c.Port
		}
	}
	out, err := h.Host.Output(ctx, remote.Cmd{Script: gateDoctorScript(user, port), Sudo: h.Server.Sudo})
	if err != nil {
		return []doctorFinding{{Check: "gate", Severity: severityWarning, Subject: h.Name, Message: "Gate check failed: " + err.Error(), Hint: "check " + GateConfigPath + " on the Server"}}
	}
	return gateDoctorFindings(h.Name, user, out)
}

// gateDoctorFindings judges a Gate from gateDoctorScript output. A tailnet
// Gate needs tailscaled logged in, Tailscale SSH off the Gate port, the
// AuthorizedKeysCommand root-owned and this version's, and sshd serving
// the Gate user only from the tailnet with forwarding off.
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
	port := conf.Port
	if port == 0 {
		port = 22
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
	if ts != nil && ts.RunSSH && port == 22 {
		res = append(res, f(severityError, "tailnet Gate: Tailscale SSH is on, so tailscaled answers tailnet port 22 and OpenSSH never sees Members",
			"turn it off with `tailscale set --ssh=false`, or have sshd also listen on another port and run `yoho access install --network tailscale --gate-port PORT`"))
	}
	ks := strings.Fields(secs["keys"])
	want := fmt.Sprintf("%x", sha256.Sum256([]byte(gateKeysScript(user, gateTailnetCommand()))))
	switch {
	case len(ks) < 5:
		res = append(res, f(severityError, "tailnet Gate: "+gateKeysPath+" is missing", reinstall))
	case ks[0] != "0" || !modeSafe(ks[1]) || ks[2] != "0" || !modeSafe(ks[3]):
		res = append(res, f(severityError, fmt.Sprintf("tailnet Gate: %s and its directory must be owned by root and not writable by group or others (uid %s mode %s, directory uid %s mode %s); sshd refuses it otherwise", gateKeysPath, ks[0], ks[1], ks[2], ks[3]), reinstall))
	case ks[4] != want:
		res = append(res, f(severityWarning, "tailnet Gate: "+gateKeysPath+" differs from this yoho version's", reinstall))
	}
	switch strings.TrimSpace(secs["sshd"]) {
	case "absent":
		res = append(res, f(severityError, "tailnet Gate: no OpenSSH server, so Members cannot connect", "install openssh-server, then "+reinstall))
	case "noroot":
		res = append(res, f(severityWarning, "tailnet Gate: cannot check sshd's effective configuration without root", "give the deploy user sudo (servers.<name>.sudo: true) or run doctor as root"))
	default:
		if bad := judgeSSHD(user, conf.Port, secs); len(bad) > 0 {
			for _, b := range bad {
				res = append(res, f(severityError, "tailnet Gate: "+b, reinstall+"; sshd must read "+gateSSHDConfig))
			}
		} else {
			res = append(res, f(severityInfo, "tailnet Gate: OpenSSH serves "+user+" only to tailnet peers, with forwarding off", ""))
		}
	}
	addr := ts.Address()
	if addr == "" {
		addr = "SERVER"
	}
	res = append(res, f(severityInfo, "tailnet Gate: doctor cannot read the tailnet policy",
		"the policy needs a grant from your Members to tcp:"+strconv.Itoa(port)+" on the Server; test it with `ssh "+user+"@"+addr+"` from a Member's device"))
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
