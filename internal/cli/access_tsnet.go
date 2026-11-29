package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/remote"
)

// A tsnet Gate (ADR 0023): the root systemd unit yoho-gate-tsnet runs `yoho
// gate serve`, an embedded Tailscale node that accepts Gate requests on one
// tailnet port. No Gate user, no sudoers rule, no sshd change.

// tsnetUnitPath is the systemd unit of a tsnet Gate.
const tsnetUnitPath = "/etc/systemd/system/" + gate.TsnetUnit

// tsnetInstallFlags are `yoho access install`'s tsnet flags.
type tsnetInstallFlags struct {
	Hostname   string
	Port       int
	Tag        string
	TagSet     bool // --tailscale-advertise-tag was given (an empty tag is refused)
	ControlURL string
	// AuthKeyFile is --tailscale-auth-key-file.
	AuthKeyFile  string
	Purge        bool
	LoginTimeout time.Duration
}

// tsnetGateConfig resolves the node's configuration: flags, then
// gate_tsnet_hostname, then the recorded tsnet config, then defaults.
func (a *app) tsnetGateConfig(f tsnetInstallFlags, recorded *GateConfig) (*TsnetGateConfig, error) {
	var old TsnetGateConfig
	if recorded != nil && recorded.Tsnet != nil {
		old = *recorded.Tsnet
	}
	c := &TsnetGateConfig{Hostname: f.Hostname, Port: f.Port, Tag: f.Tag, ControlURL: f.ControlURL}
	if c.Hostname == "" {
		c.Hostname = a.dest.GateTsnetHostname
	}
	if c.Hostname == "" {
		c.Hostname = old.Hostname
	}
	if c.Hostname == "" {
		c.Hostname = gate.TsnetHostname(a.dest.Servers[0])
	}
	if c.Port == 0 {
		c.Port = old.Port
	}
	if c.Port == gate.DefaultTsnetPort {
		c.Port = 0 // the default stays implicit
	}
	switch {
	case f.TagSet && strings.TrimSpace(f.Tag) == "":
		return nil, errors.New("--tailscale-advertise-tag must not be empty: a tsnet Gate node is always tagged, so it belongs to no user and its key does not expire")
	case !f.TagSet && a.dest.GateTsnetTag != "":
		c.Tag = a.dest.GateTsnetTag
	case !f.TagSet && old.Tag != "":
		c.Tag = old.Tag
	case c.Tag == "":
		c.Tag = gate.DefaultTsnetTag
	}
	if c.ControlURL == "" {
		c.ControlURL = old.ControlURL
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// serverHasSystemd reports a Server booted with systemd.
func serverHasSystemd(ctx context.Context, h remote.Host) bool {
	out, err := h.Output(ctx, remote.Cmd{Script: "if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then echo yes; else echo no; fi"})
	return err == nil && strings.TrimSpace(out) == "yes"
}

// tsnetUnitFile is the systemd unit of a tsnet Gate. KillMode=process:
// stopping or restarting the unit stops only `yoho gate serve`; the Gate
// processes it forked end when their connection drops, and a detached
// rollout (its own session, as on every Gate) runs to completion instead
// of being killed with the unit's cgroup.
func tsnetUnitFile() string {
	return "# Managed by yoho (`yoho access install --network tsnet`).\n" +
		"[Unit]\n" +
		"Description=Yoho Gate (embedded tailnet node)\n" +
		"Documentation=https://github.com/yoho-build/yoho/blob/main/docs/adr/0023-tsnet-gate.md\n" +
		"Wants=network-online.target\n" +
		"After=network-online.target docker.service\n" +
		"StartLimitIntervalSec=600\n" +
		"StartLimitBurst=20\n" +
		"\n" +
		"[Service]\n" +
		"Type=simple\n" +
		"ExecStart=" + GateBinary + " gate serve\n" +
		"Restart=always\n" +
		"RestartSec=5\n" +
		"KillMode=process\n" +
		"UMask=0077\n" +
		"StateDirectory=" + strings.TrimPrefix(gate.TsnetStateDir, "/var/lib/") + "\n" +
		"StateDirectoryMode=0700\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=multi-user.target\n"
}

// tsnetPrepareScript creates the state dir root-owned 0700 (tightening an
// existing one), removing it first with purge (the unit stopped), and
// reports whether the node already has state.
func tsnetPrepareScript(purge bool) string {
	return tsnetPrepareScriptAt(gate.TsnetStateDir, gate.TsnetUnit, purge)
}

func tsnetPrepareScriptAt(dir, unit string, purge bool) string {
	d := remote.Quote(dir)
	s := "set -eu\n"
	if purge {
		s += "if command -v systemctl >/dev/null 2>&1; then\n" +
			"  systemctl stop " + remote.Quote(unit) + " >/dev/null 2>&1 || true\n" +
			"  case \"$(systemctl is-active " + remote.Quote(unit) + " 2>/dev/null || true)\" in active|activating|deactivating|reloading) echo " + remote.Quote(unit) + " did not stop >&2; exit 1 ;; esac\n" +
			"fi\nrm -rf " + d + "\n"
	}
	return s + "install -d -m 0755 -o root -g root " + remote.Quote(path.Dir(dir)) + "\n" +
		"[ -L " + d + " ] && { echo " + d + " is a symlink >&2; exit 1; }\n" +
		"install -d -m 0700 -o root -g root " + d + "\n" +
		"chown root:root " + d + "\nchmod 0700 " + d + "\n" +
		"if [ -s " + d + "/tailscaled.state ]; then echo state; else echo fresh; fi\n"
}

// tsnetStartScript installs nothing; it reloads systemd, enables the unit,
// and restarts it (restart=1) or starts it if it is not running.
func tsnetStartScript(restart bool) string {
	u := remote.Quote(gate.TsnetUnit)
	r := "0"
	if restart {
		r = "1"
	}
	return "set -eu\nsystemctl daemon-reload\nsystemctl enable " + u + " >/dev/null 2>&1\n" +
		"if [ " + r + " = 1 ]; then systemctl restart " + u + "; else systemctl start " + u + "; fi\n"
}

// tsnetProbeScript prints what install waits on and doctor judges:
// sections @@tsnet-active (systemctl is-active), -enabled, -status (the
// status file), -statedir ("uid mode" of the state dir), -unit (sha256 of
// the unit file), -authkey (present when the key file is still there),
// -url (a login URL from the unit's log, when the status file has none
// yet), -root and -now (the Server's clock).
// Needs root for the status file.
func tsnetProbeScript() string {
	u := remote.Quote(gate.TsnetUnit)
	d := remote.Quote(gate.TsnetStateDir)
	return "set -u\n" +
		"echo '@@tsnet-active'; systemctl is-active " + u + " 2>/dev/null || true\n" +
		"echo '@@tsnet-enabled'; systemctl is-enabled " + u + " 2>/dev/null || true\n" +
		"echo '@@tsnet-status'; cat " + remote.Quote(gate.TsnetStatusPath) + " 2>/dev/null || true\n" +
		"echo '@@tsnet-statedir'; stat -c '%u %a' " + d + " 2>/dev/null || echo missing\n" +
		"echo '@@tsnet-unit'; if [ -f " + remote.Quote(tsnetUnitPath) + " ]; then sha256sum " + remote.Quote(tsnetUnitPath) + " | cut -d' ' -f1; fi\n" +
		"echo '@@tsnet-authkey'; if [ -e " + remote.Quote(gate.TsnetAuthKeyPath) + " ]; then echo present; fi\n" +
		"echo '@@tsnet-url'; if command -v journalctl >/dev/null 2>&1; then journalctl -u " + u + " -n 60 --no-pager -o cat 2>/dev/null | grep -o 'go to: https://[^ ]*' | tail -n 1 | sed 's/^go to: //'; fi\n" +
		"echo '@@tsnet-show'; systemctl show " + u + " -p MainPID -p NRestarts -p SubState 2>/dev/null || true\n" +
		"echo '@@tsnet-legacy'; for f in " + remote.Quote(sudoersPath) + " " + remote.Quote(gateKeysPath) + " " + remote.Quote(gateSSHDConfig) + "; do [ ! -e \"$f\" ] || echo \"$f\"; done\n" +
		"echo '@@tsnet-root'; id -u\n" +
		"echo '@@tsnet-now'; date -u +%s\n"
}

// tsnetProbe is tsnetProbeScript output.
type tsnetProbe struct {
	Active, Enabled string
	Status          *tsnetServeStatus
	StatusErr       error
	StateDir        string
	UnitSum         string
	AuthKeyPresent  bool
	LogURL          string
	Root            bool
	// Now is the Server's clock (Unix seconds), to judge the status age.
	Now int64
	// MainPID, NRestarts and SubState are systemd's view of the unit.
	MainPID   int
	NRestarts int
	SubState  string
	// Legacy lists OpenSSH Gate files that should not exist on a tsnet Gate.
	Legacy []string
}

func parseTsnetProbe(out string) tsnetProbe {
	secs := doctorSections(out)
	p := tsnetProbe{
		Active: strings.TrimSpace(secs["tsnet-active"]), Enabled: strings.TrimSpace(secs["tsnet-enabled"]),
		StateDir: strings.TrimSpace(secs["tsnet-statedir"]), UnitSum: strings.TrimSpace(secs["tsnet-unit"]),
		AuthKeyPresent: strings.TrimSpace(secs["tsnet-authkey"]) == "present",
		LogURL:         strings.TrimSpace(secs["tsnet-url"]), Root: strings.TrimSpace(secs["tsnet-root"]) == "0",
	}
	p.Now, _ = strconv.ParseInt(strings.TrimSpace(secs["tsnet-now"]), 10, 64)
	for _, l := range strings.Split(secs["tsnet-show"], "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
		switch k {
		case "MainPID":
			p.MainPID, _ = strconv.Atoi(v)
		case "NRestarts":
			p.NRestarts, _ = strconv.Atoi(v)
		case "SubState":
			p.SubState = v
		}
	}
	p.Legacy = strings.Fields(secs["tsnet-legacy"])
	if b := strings.TrimSpace(secs["tsnet-status"]); b != "" {
		var st tsnetServeStatus
		if err := json.Unmarshal([]byte(b), &st); err != nil {
			p.StatusErr = err
		} else {
			p.Status = &st
		}
	}
	return p
}

// loginURL is the node's login URL: from the status file, else the log.
func (p tsnetProbe) loginURL() string {
	if p.Status != nil && p.Status.Running() {
		return ""
	}
	if p.Status != nil && p.Status.AuthURL != "" {
		return p.Status.AuthURL
	}
	return p.LogURL
}

// installTsnetGate sets up the tsnet Gate after the binary is installed:
// it retires the OpenSSH Gate pieces a previous network left (the tailnet
// drop-in, the sudoers rule), writes the auth key, the state dir, gate.json
// and the unit, starts it, and waits for the node to log in.
func (a *app) installTsnetGate(ctx context.Context, h remote.Host, recorded *GateConfig, conf *TsnetGateConfig, f tsnetInstallFlags, binaryChanged bool) error {
	u := a.ui
	authKey := ""
	if f.AuthKeyFile != "" {
		k, err := readAuthKeyFile(f.AuthKeyFile)
		if err != nil {
			u.Step(h.Name(), "Tailscale auth key").Fail(err, "")
			return &silentError{err}
		}
		authKey = k
	}

	step := u.Step(h.Name(), "tsnet node state %s", gate.TsnetStateDir)
	out, err := h.Output(ctx, remote.Cmd{Script: tsnetPrepareScript(f.Purge), Sudo: true})
	if err != nil {
		step.Fail(err, "")
		return &silentError{err}
	}
	hasState := strings.TrimSpace(out) == "state"
	if hasState {
		step.Done("existing node")
	} else {
		step.Done("new node")
	}
	// A key is used only by a node that is not logged in yet (state files
	// exist from the first start on, so ask the running node instead).
	before := parseTsnetProbe(mustOutput(ctx, h, tsnetProbeScript()))
	loggedIn := hasState && !f.Purge && before.Status != nil && before.Status.Running()
	if authKey != "" && loggedIn {
		// tsnet ignores a key once the node is logged in; do not leave it
		// on the Server for nothing.
		u.Warn("the Gate's node is already logged in, so --tailscale-auth-key-file is not used; pass --purge-tsnet-state to log it in afresh with the key")
		authKey = ""
	}
	if authKey != "" {
		step := u.Step(h.Name(), "Tailscale auth key %s", gate.TsnetAuthKeyPath)
		// Over stdin into a root 0600 file; never argv or the environment.
		if err := h.Run(ctx, remote.Cmd{Script: rootSecretFileScript(gate.TsnetAuthKeyPath), Stdin: strings.NewReader(authKey + "\n"), Sudo: true}); err != nil {
			step.Fail(err, "")
			return &silentError{err}
		}
		step.Done()
	}

	configChanged := recorded == nil || recorded.Network != gate.NetworkTsnet || recorded.Root != a.root() || recorded.Tsnet == nil || *recorded.Tsnet != *conf
	if err := a.writeGateConfig(ctx, h, GateConfig{Root: a.root(), Network: gate.NetworkTsnet, Tsnet: conf}); err != nil {
		return err
	}

	step = u.Step(h.Name(), "systemd unit %s", gate.TsnetUnit)
	unit := tsnetUnitFile()
	probe := parseTsnetProbe(mustOutput(ctx, h, tsnetProbeScript()))
	unitChanged := probe.UnitSum != fmt.Sprintf("%x", sha256.Sum256([]byte(unit)))
	if unitChanged {
		if err := h.Run(ctx, remote.Cmd{Script: rootFileInstallScript(tsnetUnitPath, "0644"), Stdin: strings.NewReader(unit), Sudo: true}); err != nil {
			step.Fail(err, "")
			return &silentError{err}
		}
	}
	restart := unitChanged || binaryChanged || configChanged || authKey != "" || f.Purge
	if err := h.Run(ctx, remote.Cmd{Script: tsnetStartScript(restart), Sudo: true}); err != nil {
		step.Fail(err, "check `systemctl status "+gate.TsnetUnit+"` and `journalctl -u "+gate.TsnetUnit+"`")
		return &silentError{err}
	}
	if restart {
		step.Done("restarted")
	} else {
		step.Done("running")
	}

	st, err := a.waitTsnetNode(ctx, h, conf, f.LoginTimeout)
	if err != nil {
		return err
	}
	// Only now that the tsnet Gate serves, retire any OpenSSH Gate pieces,
	// whatever the recorded network says: a switch interrupted before this
	// point (gate.json already says tsnet) is finished by the next run.
	// The Gate user and its authorized_keys stay, so switching back to
	// public keeps the keys.
	if err := a.allowGateSSHD(ctx, h, recorded != nil && recorded.Network == gate.NetworkTailscale); err != nil {
		return err
	}
	out, err = h.Output(ctx, remote.Cmd{Script: retireOpenSSHGateScript(sudoersPath, gateKeysPath), Sudo: true})
	if err != nil {
		u.Step(h.Name(), "Retire the OpenSSH Gate (%s, %s)", sudoersPath, gateKeysPath).Fail(err, "")
		return &silentError{err}
	}
	if strings.TrimSpace(out) == "removed" {
		u.Step(h.Name(), "Retire the OpenSSH Gate (%s, %s)", sudoersPath, gateKeysPath).Done()
	}
	u.Finished(nil, tsnetInstallMessage(h.Name(), a.dest.Servers[0], conf, st))
	return nil
}

// retireOpenSSHGateScript removes the OpenSSH Gate's sudoers rule and keys
// command if they exist, printing removed or none. Idempotent.
func retireOpenSSHGateScript(sudoers, keys string) string {
	return "set -eu\nif [ -e " + remote.Quote(sudoers) + " ] || [ -e " + remote.Quote(keys) + " ]; then rm -f " + remote.Quote(sudoers) + " " + remote.Quote(keys) + "; echo removed; else echo none; fi\n"
}

// mustOutput runs a read-only script, returning "" on failure.
func mustOutput(ctx context.Context, h remote.Host, script string) string {
	out, _ := h.Output(ctx, remote.Cmd{Script: script, Sudo: true})
	return out
}

// rootSecretFileScript writes stdin to p, root-owned 0600, atomically.
func rootSecretFileScript(p string) string {
	return "set -eu\numask 0077\nf=" + remote.Quote(p) + "\n" +
		"install -d -m 0755 -o root -g root \"$(dirname \"$f\")\"\n" +
		"t=\"$f.yoho-new\"\ntrap 'rm -f \"$t\"' EXIT\ncat > \"$t\"\nchown root:root \"$t\"\nchmod 0600 \"$t\"\nmv -f \"$t\" \"$f\"\ntrap - EXIT\n"
}

// tsnetPollInterval is how often install polls the node; tests shrink it.
var tsnetPollInterval = 2 * time.Second

// waitTsnetNode waits for the node to be up, printing its login URL once
// (like `rex server --tailscale`) while it waits for a person. Ready means
// the unit is active and the status was written by its current main
// process, which is logged in and listening on the Gate port; a status
// left by an earlier process does not count. A crash loop (restarts, a
// unit in auto-restart or failed, or a status error) fails at once with
// the journal's tail.
func (a *app) waitTsnetNode(ctx context.Context, h remote.Host, conf *TsnetGateConfig, timeout time.Duration) (*tsnetServeStatus, error) {
	u := a.ui
	step := u.Step(h.Name(), "tsnet node %s logs in", conf.Hostname)
	deadline := time.Now().Add(timeout)
	want := fmt.Sprintf(":%d", conf.port())
	printed := ""
	restarts := -1
	for {
		p := parseTsnetProbe(mustOutput(ctx, h, tsnetProbeScript()))
		current := p.Status != nil && p.MainPID > 0 && p.Status.PID == p.MainPID
		if restarts < 0 {
			restarts = p.NRestarts
		}
		if p.Active == "active" && current && p.Status.Running() && p.Status.Listening && p.Status.Listen == want {
			step.Done(strings.Join(p.Status.IPs, ", "))
			for _, w := range tsnetNodeWarnings(conf, p.Status, time.Now()) {
				u.Warn("%s", w)
			}
			return p.Status, nil
		}
		crash := ""
		switch {
		case p.Active == "failed":
			crash = gate.TsnetUnit + " failed"
		case p.SubState == "auto-restart" || p.NRestarts > restarts:
			crash = gate.TsnetUnit + " keeps restarting"
		case current && p.Status.Error != "":
			crash = gate.TsnetUnit + ": " + p.Status.Error
		}
		if crash != "" {
			tail := strings.TrimSpace(mustOutput(ctx, h, "journalctl -u "+remote.Quote(gate.TsnetUnit)+" -n 20 --no-pager -o cat 2>/dev/null || true"))
			err := errors.New(crash)
			if tail != "" {
				err = fmt.Errorf("%s; last log lines:\n%s", crash, tail)
			}
			step.Fail(err, "fix the cause, then run `yoho access install --network tsnet` again")
			return nil, &silentError{err}
		}
		if url := p.loginURL(); url != "" && url != printed && (current || p.Status == nil) {
			printed = url
			u.Warn("log the Gate's tailnet node in: open %s\n  (or rerun with --tailscale-auth-key-file KEYFILE); waiting up to %s", url, timeout.Round(time.Second))
		}
		if time.Now().After(deadline) {
			err := fmt.Errorf("the node did not log in within %s", timeout)
			if current {
				err = fmt.Errorf("the node is %s after %s", p.Status.BackendState, timeout)
			}
			step.Fail(err, "log it in with the URL above, or pass --tailscale-auth-key-file; the unit keeps running and waiting, and `yoho access install` again picks up where it is")
			return nil, &silentError{err}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(tsnetPollInterval):
		}
	}
}

// tsnetNodeWarnings: the node lacks its tag, or its key expires (tagged
// nodes normally have expiry disabled).
func tsnetNodeWarnings(conf *TsnetGateConfig, st *tsnetServeStatus, now time.Time) []string {
	var w []string
	if !slices.Contains(st.Tags, conf.Tag) {
		w = append(w, fmt.Sprintf("the Gate's node does not carry %s (tags: %s): give the auth key or the logging-in user ownership of the tag (tagOwners), or the node belongs to that user and the ACL grant cannot name it", conf.Tag, strings.Join(orNone(st.Tags), ",")))
	}
	if st.Expired {
		w = append(w, "the Gate's node key has expired: Members cannot reach it; re-authenticate it in the admin console or reinstall with --purge-tsnet-state")
	} else if st.KeyExpiry != nil {
		left := st.KeyExpiry.Sub(now)
		switch {
		case left < 14*24*time.Hour:
			w = append(w, fmt.Sprintf("the Gate's node key expires in %s (%s): disable key expiry for it in the admin console", left.Round(time.Hour), st.KeyExpiry.UTC().Format(time.RFC3339)))
		case len(st.Tags) > 0:
			w = append(w, "key expiry is not disabled for the Gate's tagged node (expires "+st.KeyExpiry.UTC().Format("2006-01-02")+"): disable it in the admin console")
		}
	}
	return w
}

func orNone(s []string) []string {
	if len(s) == 0 {
		return []string{"none"}
	}
	return s
}

// removeTsnetGate retires a tsnet Gate when the network moves away from
// it: stops and disables the unit and removes it and the auth key file.
// The node's state stays unless purge.
func (a *app) removeTsnetGate(ctx context.Context, h remote.Host, purge bool) error {
	out, err := h.Output(ctx, remote.Cmd{Script: tsnetRemoveScript(purge), Sudo: true})
	if err != nil {
		step := a.ui.Step(h.Name(), "Remove the tsnet Gate (%s)", gate.TsnetUnit)
		step.Fail(err, "")
		return &silentError{err}
	}
	switch strings.TrimSpace(out) {
	case "removed":
		msg := "kept " + gate.TsnetStateDir + " (--purge-tsnet-state removes it)"
		if purge {
			msg = "removed its state"
		}
		a.ui.Step(h.Name(), "Remove the tsnet Gate (%s)", gate.TsnetUnit).Done(msg)
	}
	return nil
}

// tsnetRemoveScript prints removed when there was a tsnet Gate to remove,
// else none. Idempotent.
func tsnetRemoveScript(purge bool) string {
	return tsnetRemoveScriptAt(gate.TsnetUnit, tsnetUnitPath, gate.TsnetAuthKeyPath, gate.TsnetStateDir, purge)
}

func tsnetRemoveScriptAt(unitName, unitPath, keyPath, stateDir string, purge bool) string {
	u, unit, key, d := remote.Quote(unitName), remote.Quote(unitPath), remote.Quote(keyPath), remote.Quote(stateDir)
	p := "0"
	if purge {
		p = "1"
	}
	return "set -eu\npurge=" + p + "\n" +
		"if [ ! -e " + unit + " ] && [ ! -e " + key + " ] && { [ \"$purge\" = 0 ] || [ ! -e " + d + " ]; }; then echo none; exit 0; fi\n" +
		"if [ -e " + unit + " ] && command -v systemctl >/dev/null 2>&1; then\n" +
		"  systemctl disable --now " + u + " >/dev/null 2>&1 || true\n" +
		"  case \"$(systemctl is-active " + u + " 2>/dev/null || true)\" in active|activating|deactivating|reloading) echo " + u + " did not stop >&2; exit 1 ;; esac\n" +
		"fi\n" +
		"rm -f " + unit + " " + key + "\n" +
		"if command -v systemctl >/dev/null 2>&1; then systemctl daemon-reload || true; fi\n" +
		"if [ \"$purge\" = 1 ]; then rm -rf " + d + "; fi\n" +
		"echo removed\n"
}

// tsnetACLSnippet is the tailnet policy a tsnet Gate needs: the tag's
// owners, and a grant from Members and CI to the Gate port on the tag.
func tsnetACLSnippet(tag string, port int) string {
	return `"tagOwners": {
  "` + tag + `": ["autogroup:admin"],
  "tag:yoho-ci": ["autogroup:admin"]
},
"grants": [
  {"src": ["alice@example.com", "tag:yoho-ci"], "dst": ["` + tag + `"], "ip": ["tcp:` + strconv.Itoa(port) + `"]}
]`
}

// tsnetInstallMessage ends `yoho access install --network tsnet`.
func tsnetInstallMessage(server, serverName string, conf *TsnetGateConfig, st *tsnetServeStatus) string {
	var b strings.Builder
	node := conf.Hostname
	if st != nil && st.Node != "" {
		node = st.Node
	}
	b.WriteString("tsnet Gate installed on " + server + ": its own tailnet node " + node + " serves the Gate on port " + strconv.Itoa(conf.port()) + ", and a Member's Tailscale identity is the credential\n")
	b.WriteString("  the tailnet policy must let Members reach it (a plain grant; no ssh rule, no sshd):\n")
	for _, l := range strings.Split(tsnetACLSnippet(conf.Tag, conf.port()), "\n") {
		b.WriteString("    " + l + "\n")
	}
	b.WriteString("  next: `yoho access secrets push`, `yoho access add alice --tailscale alice@example.com`, `yoho access add ci --tailscale-tag tag:yoho-ci`\n")
	b.WriteString("  Members set gate_network: tsnet on the Destination")
	if conf.Hostname != gate.TsnetHostname(serverName) {
		b.WriteString(" and gate_tsnet_hostname: " + conf.Hostname)
	}
	if conf.port() != gate.DefaultTsnetPort {
		b.WriteString(fmt.Sprintf(" and gate_address: %s:%d", conf.Hostname, conf.port()))
	}
	b.WriteString("; no SSH key and no known_hosts needed")
	return b.String()
}

// tsnetDoctorFindings judges a tsnet Gate from the doctor script output:
// the unit is active and enabled, the node is logged in and carries its
// tag, its key does not expire soon (or at all, for a tagged node), the
// state dir is root-owned 0700, the node listens on the Gate port, and
// the unit file is this version's.
func tsnetDoctorFindings(server string, conf GateConfig, out string, now time.Time) []doctorFinding {
	f := func(sev, msg, hint string) doctorFinding {
		return doctorFinding{Check: "gate", Severity: sev, Subject: server, Message: "tsnet Gate: " + msg, Hint: hint}
	}
	reinstall := "run `yoho access install --network tsnet`"
	if conf.Tsnet == nil || conf.Tsnet.validate() != nil {
		return []doctorFinding{f(severityError, GateConfigPath+" has no valid tsnet section", reinstall)}
	}
	tc := conf.Tsnet
	p := parseTsnetProbe(out)
	var res []doctorFinding
	switch p.Active {
	case "active":
		res = append(res, f(severityInfo, gate.TsnetUnit+" is active", ""))
	case "":
		res = append(res, f(severityError, gate.TsnetUnit+" is not installed", reinstall))
	default:
		res = append(res, f(severityError, gate.TsnetUnit+" is "+p.Active+", so Members cannot connect", "see `journalctl -u "+gate.TsnetUnit+"`, then "+reinstall))
	}
	if p.Enabled != "" && p.Enabled != "enabled" {
		res = append(res, f(severityWarning, gate.TsnetUnit+" is "+p.Enabled+": it will not start at boot", "systemctl enable "+gate.TsnetUnit))
	}
	if p.UnitSum != "" && p.UnitSum != fmt.Sprintf("%x", sha256.Sum256([]byte(tsnetUnitFile()))) {
		res = append(res, f(severityWarning, tsnetUnitPath+" differs from this yoho version's", reinstall))
	}
	switch fields := strings.Fields(p.StateDir); {
	case p.StateDir == "missing":
		res = append(res, f(severityError, gate.TsnetStateDir+" is missing", reinstall))
	case len(fields) == 2 && (fields[0] != "0" || fields[1] != "700"):
		res = append(res, f(severityError, fmt.Sprintf("%s must be root-owned with mode 0700 (uid %s, mode %s): it holds the node's private keys", gate.TsnetStateDir, fields[0], fields[1]), "chown root:root "+gate.TsnetStateDir+" && chmod 0700 "+gate.TsnetStateDir))
	}
	if p.AuthKeyPresent && p.Status != nil && p.Status.Running() {
		res = append(res, f(severityWarning, gate.TsnetAuthKeyPath+" is still on the Server although the node is up", "remove it: `sudo rm "+gate.TsnetAuthKeyPath+"` (the Gate removes it itself after its first login)"))
	}
	for _, l := range p.Legacy {
		res = append(res, f(severityError, l+" is still there: an OpenSSH Gate piece left by a switch to tsnet", reinstall+" (it removes it once the node serves), or remove it by hand"))
	}
	st := p.Status
	switch {
	case !p.Root:
		return append(res, f(severityWarning, "cannot read the node's status without root", "give the deploy user sudo (servers.<name>.sudo: true) or run doctor as root"))
	case p.StatusErr != nil:
		return append(res, f(severityError, gate.TsnetStatusPath+" is not valid: "+p.StatusErr.Error(), reinstall))
	case st == nil:
		return append(res, f(severityError, "the node has written no status ("+gate.TsnetStatusPath+")", "see `journalctl -u "+gate.TsnetUnit+"`"))
	}
	if p.Now > 0 && p.Active == "active" {
		if age := time.Unix(p.Now, 0).Sub(st.Updated); age > 5*time.Minute {
			res = append(res, f(severityWarning, fmt.Sprintf("the node's status is %s old", age.Round(time.Second)), "see `journalctl -u "+gate.TsnetUnit+"`"))
		}
	}
	if !st.Running() {
		hint := reinstall + " (it prints the login URL), or pass --tailscale-auth-key-file"
		if u := p.loginURL(); u != "" {
			hint = "log the node in at " + u + ", or " + reinstall + " with --tailscale-auth-key-file"
		}
		state := st.BackendState
		if state == "" {
			state = "not started"
		}
		res = append(res, f(severityError, "the node is "+state+", not logged in, so Members cannot connect", hint))
	} else {
		res = append(res, f(severityInfo, "node "+st.Node+" is logged in ("+strings.Join(st.IPs, ", ")+")", ""))
		for _, w := range tsnetNodeWarnings(tc, st, now) {
			sev := severityWarning
			if strings.Contains(w, "has expired") || !slices.Contains(st.Tags, tc.Tag) && strings.Contains(w, "does not carry") {
				sev = severityError
			}
			res = append(res, f(sev, strings.TrimPrefix(w, "the Gate's "), "see docs/site/access-tailscale.md"))
		}
	}
	want := fmt.Sprintf(":%d", tc.port())
	switch {
	case st.Error != "":
		res = append(res, f(severityError, st.Error, "see `journalctl -u "+gate.TsnetUnit+"`"))
	case !st.Listening || st.Listen != want:
		res = append(res, f(severityError, fmt.Sprintf("the node does not listen on %s (status: %q, listening %v)", want, st.Listen, st.Listening), "restart it: `systemctl restart "+gate.TsnetUnit+"`"))
	default:
		res = append(res, f(severityInfo, "listening on tailnet port "+strconv.Itoa(tc.port())+" only", ""))
	}
	res = append(res, f(severityInfo, "doctor cannot read the tailnet policy",
		"the policy needs a grant from your Members to tcp:"+strconv.Itoa(tc.port())+" on "+tc.Tag+"; test it with `yoho releases` from a Member's device"))
	return res
}

// gateNetworkLine names the Server's Gate network for `yoho access ls`.
func gateNetworkLine(c *GateConfig) string {
	switch {
	case c == nil:
		return "Gate network: none (no Gate installed; `yoho access install`)"
	case c.Network == gate.NetworkTsnet && c.Tsnet != nil:
		return fmt.Sprintf("Gate network: tsnet (node %s, port %d, %s); Members need a Tailscale selector, keys are unused", c.Tsnet.Hostname, c.Tsnet.port(), c.Tsnet.Tag)
	case c.Network == gate.NetworkTailscale:
		return "Gate network: tailscale (OpenSSH from the tailnet); Members need a Tailscale selector, keys are unused"
	default:
		return "Gate network: public (OpenSSH); Members need a key"
	}
}
