package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/tsnode"
	"github.com/yoho-build/yoho/internal/ui"
)

func TestLoadGateConfigTsnet(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "gate.json")
		os.WriteFile(p, []byte(s), 0o644)
		return p
	}
	c, err := loadGateConfig(write(`{"root":"/srv/yoho","network":"tsnet","tsnet":{"hostname":"yoho-gate-web-1","tag":"tag:yoho-gate"}}`))
	if err != nil || c.Network != gate.NetworkTsnet || c.Tsnet.Hostname != "yoho-gate-web-1" || c.Tsnet.port() != 7022 {
		t.Fatalf("%+v %v", c, err)
	}
	for name, body := range map[string]string{
		"no tsnet section": `{"network":"tsnet"}`,
		"empty tag":        `{"network":"tsnet","tsnet":{"hostname":"yoho-gate-x","tag":""}}`,
		"bad tag":          `{"network":"tsnet","tsnet":{"hostname":"yoho-gate-x","tag":"yoho"}}`,
		"bad hostname":     `{"network":"tsnet","tsnet":{"hostname":"Yoho Gate","tag":"tag:yoho-gate"}}`,
		"bad port":         `{"network":"tsnet","tsnet":{"hostname":"yoho-gate-x","tag":"tag:yoho-gate","port":70000}}`,
		"bad control URL":  `{"network":"tsnet","tsnet":{"hostname":"yoho-gate-x","tag":"tag:yoho-gate","control_url":"ftp://x"}}`,
		"unknown network":  `{"network":"wireguard"}`,
	} {
		if _, err := loadGateConfig(write(body)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func tsnetApp(dest config.Destination) *app {
	if len(dest.Servers) == 0 {
		dest.Servers = []string{"web-1"}
	}
	return &app{g: &globals{}, ui: ui.Discard(), destName: "production", dest: dest,
		cfg: &config.Config{App: "shop", Servers: map[string]config.Server{"web-1": {SSH: "deploy@203.0.113.7"}}}}
}

func TestTsnetGateConfig(t *testing.T) {
	a := tsnetApp(config.Destination{})
	def := tsnetInstallFlags{Tag: gate.DefaultTsnetTag}
	c, err := a.tsnetGateConfig(def, nil)
	if err != nil || c.Hostname != "yoho-gate-web-1" || c.Tag != "tag:yoho-gate" || c.Port != 0 || c.ControlURL != "" {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	if _, err := a.tsnetGateConfig(tsnetInstallFlags{Tag: "", TagSet: true}, nil); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("empty tag: %v", err)
	}
	if _, err := a.tsnetGateConfig(tsnetInstallFlags{Tag: " ", TagSet: true}, nil); err == nil {
		t.Fatal("blank tag accepted")
	}
	rec := &GateConfig{Network: "tsnet", Tsnet: &TsnetGateConfig{Hostname: "gate-old", Port: 8022, Tag: "tag:old", ControlURL: "https://hs.example.com"}}
	c, err = a.tsnetGateConfig(def, rec)
	if err != nil || c.Hostname != "gate-old" || c.Port != 8022 || c.Tag != "tag:old" || c.ControlURL != "https://hs.example.com" {
		t.Fatalf("recorded: %+v %v", c, err)
	}
	c, err = a.tsnetGateConfig(tsnetInstallFlags{Hostname: "gate-new", Port: 7022, Tag: "tag:new", TagSet: true}, rec)
	if err != nil || c.Hostname != "gate-new" || c.Port != 0 || c.Tag != "tag:new" {
		t.Fatalf("flags: %+v %v", c, err)
	}
	a = tsnetApp(config.Destination{GateTsnetHostname: "edge-gate", GateTsnetTag: "tag:edge"})
	if c, _ = a.tsnetGateConfig(def, rec); c.Hostname != "edge-gate" || c.Tag != "tag:edge" {
		t.Fatalf("gate_tsnet_hostname: %+v", c)
	}
}

func TestTsnetUnitFile(t *testing.T) {
	u := tsnetUnitFile()
	for _, want := range []string{
		"ExecStart=/usr/local/bin/yoho gate serve\n",
		"KillMode=process\n",
		"Restart=always\n",
		"StateDirectory=yoho-gate-tsnet\n",
		"StateDirectoryMode=0700\n",
		"UMask=0077\n",
		"WantedBy=multi-user.target\n",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("unit lacks %q:\n%s", want, u)
		}
	}
	for _, bad := range []string{"Environment", "TS_AUTHKEY", "authkey", "User="} {
		if strings.Contains(u, bad) {
			t.Errorf("unit has %q", bad)
		}
	}
	if tsnetUnitPath != "/etc/systemd/system/yoho-gate-tsnet.service" {
		t.Fatal(tsnetUnitPath)
	}
}

// fakeSystemBin is a PATH with systemctl, install, chown and journalctl
// stand-ins that record their calls in log and need no root.
func fakeSystemBin(t *testing.T) (bin, log string) {
	t.Helper()
	bin = t.TempDir()
	log = filepath.Join(t.TempDir(), "calls")
	scripts := map[string]string{
		// is-active prints the content of $FAKE_ACTIVE_FILE, if any; show
		// prints it as ActiveState (default inactive), nothing with
		// FAKE_SHOW=empty, and fails with FAKE_SHOW=fail; stop and
		// disable fail with FAKE_STOP_FAIL.
		"systemctl": "#!/bin/sh\nact=inactive\n[ -n \"${FAKE_ACTIVE_FILE:-}\" ] && [ -f \"$FAKE_ACTIVE_FILE\" ] && act=$(cat \"$FAKE_ACTIVE_FILE\")\n" +
			"if [ \"$1\" = is-active ]; then echo \"$act\"; exit 0; fi\n" +
			"if [ \"$1\" = show ]; then case \"${FAKE_SHOW:-}\" in fail) exit 1 ;; empty) exit 0 ;; esac; echo LoadState=loaded; echo \"ActiveState=$act\"; exit 0; fi\n" +
			"echo \"systemctl $*\" >> " + remote.Quote(log) + "\n" +
			"case \"$1\" in stop|disable) if [ -n \"${FAKE_STOP_FAIL:-}\" ]; then echo 'Job for unit failed' >&2; exit 1; fi ;; reload) [ -z \"${FAKE_RELOAD_FAIL:-}\" ] || exit 1 ;; esac\nexit 0\n",
		"journalctl": "#!/bin/sh\nexit 0\n",
		"sshd":       "#!/bin/sh\nexit 0\n",
		"chown":      "#!/bin/sh\necho \"chown $*\" >> " + remote.Quote(log) + "\nexit 0\n",
		// install -d [-m MODE] [-o U] [-g G] DIR..., or install [-m MODE] SRC DST
		"install": `#!/bin/sh
mode=; dir=0
while [ $# -gt 0 ]; do
  case "$1" in
    -d) dir=1 ;;
    -m) mode=$2; shift ;;
    -o|-g) shift ;;
    *) break ;;
  esac
  shift
done
if [ "$dir" = 1 ]; then for d in "$@"; do mkdir -p "$d"; [ -z "$mode" ] || chmod "$mode" "$d"; done; exit 0; fi
cp "$1" "$2"; [ -z "$mode" ] || chmod "$mode" "$2"
`,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin, log
}

func runScript(t *testing.T, bin, script, stdin string) (string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-s")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	cmd.Stdin = strings.NewReader(script)
	if stdin != "" {
		// The script reads its own stdin for the payload: feed script then
		// payload through a here-doc free path by running sh -c.
		cmd = exec.Command("/bin/sh", "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil {
		return out.String() + errb.String(), err
	}
	return out.String(), nil
}

func TestTsnetScriptsAgainstFakes(t *testing.T) {
	bin, log := fakeSystemBin(t)
	root := t.TempDir()
	state := filepath.Join(root, "var", "lib", "yoho-gate-tsnet")
	unit := filepath.Join(root, "etc", "systemd", "system", gate.TsnetUnit)
	key := filepath.Join(root, "etc", "yoho", "gate-tsnet.authkey")
	conf := filepath.Join(root, "etc", "yoho", "gate-tsnet.json")
	sd := t.TempDir() // a running systemd

	// The state dir is made 0700, and an existing one is tightened.
	out, err := runScript(t, bin, tsnetPrepareScriptAt(state, gate.TsnetUnit, false), "")
	if err != nil || strings.TrimSpace(out) != "fresh" {
		t.Fatalf("prepare: %v %s", err, out)
	}
	os.Chmod(state, 0o755)
	os.WriteFile(filepath.Join(state, "tailscaled.state"), []byte("{}"), 0o600)
	out, err = runScript(t, bin, tsnetPrepareScriptAt(state, gate.TsnetUnit, false), "")
	if fi, _ := os.Stat(state); err != nil || strings.TrimSpace(out) != "state" || fi.Mode().Perm() != 0o700 {
		t.Fatalf("prepare again: %v %s %v", err, out, fi.Mode())
	}
	// Purge stops the unit and starts from an empty state dir.
	out, err = runScript(t, bin, tsnetPrepareScriptAt(state, gate.TsnetUnit, true), "")
	if err != nil || strings.TrimSpace(out) != "fresh" {
		t.Fatalf("purge: %v %s", err, out)
	}
	// A symlinked state dir is refused.
	link := filepath.Join(root, "link")
	os.Symlink(t.TempDir(), link)
	if _, err := runScript(t, bin, tsnetPrepareScriptAt(link, gate.TsnetUnit, false), ""); err == nil {
		t.Fatal("symlink accepted")
	}

	// The auth key arrives on stdin, never in the script.
	secret := "tskey-auth-kTEST-0123456789abcdef"
	ks := rootSecretFileScript(key)
	if strings.Contains(ks, secret) {
		t.Fatal("key in script")
	}
	if out, err := runScript(t, bin, ks, secret+"\n"); err != nil {
		t.Fatalf("key: %v %s", err, out)
	}
	if fi, err := os.Stat(key); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(key); strings.TrimSpace(string(b)) != secret {
		t.Fatalf("key content %q", b)
	}

	// Start: restart or start, always enabled.
	os.Remove(log)
	runScript(t, bin, tsnetStartScript(true), "")
	runScript(t, bin, tsnetStartScript(false), "")
	b, _ := os.ReadFile(log)
	want := "systemctl daemon-reload\nsystemctl enable yoho-gate-tsnet.service\nsystemctl restart yoho-gate-tsnet.service\n" +
		"systemctl daemon-reload\nsystemctl enable yoho-gate-tsnet.service\nsystemctl start yoho-gate-tsnet.service\n"
	if string(b) != want {
		t.Fatalf("systemctl calls:\n%s", b)
	}

	// Remove: none without a tsnet Gate; then disable, remove the unit and
	// key, keep the state unless purge.
	os.MkdirAll(filepath.Dir(unit), 0o755)
	os.RemoveAll(state)
	os.Remove(key)
	if out, _ := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, sd, false), ""); strings.TrimSpace(out) != "none" {
		t.Fatalf("remove nothing: %s", out)
	}
	os.WriteFile(unit, []byte(tsnetUnitFile()), 0o644)
	os.WriteFile(key, []byte(secret), 0o600)
	os.WriteFile(conf, []byte("{}"), 0o600)
	os.MkdirAll(state, 0o700)
	os.Remove(log)
	out, err = runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, sd, false), "")
	if err != nil || strings.TrimSpace(out) != "removed" {
		t.Fatalf("remove: %v %s", err, out)
	}
	if _, err := os.Stat(unit); err == nil {
		t.Fatal("unit kept")
	}
	if _, err := os.Stat(key); err == nil {
		t.Fatal("key kept")
	}
	if _, err := os.Stat(conf); err == nil {
		t.Fatal("node config kept")
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatal("state removed without purge")
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "systemctl disable --now yoho-gate-tsnet.service") || !strings.Contains(string(b), "daemon-reload") {
		t.Fatalf("calls: %s", b)
	}
	if out, _ := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, sd, false), ""); strings.TrimSpace(out) != "none" {
		t.Fatalf("remove again: %s", out)
	}
	if out, _ := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, sd, true), ""); strings.TrimSpace(out) != "removed" {
		t.Fatalf("purge: %s", out)
	}
	if _, err := os.Stat(state); err == nil {
		t.Fatal("purge kept the state")
	}
}

func probeOutput(active string, st *tsnetServeStatus, extra map[string]string) string {
	var b strings.Builder
	sec := func(name, body string) { fmt.Fprintf(&b, "@@tsnet-%s\n%s\n", name, body) }
	sec("active", active)
	sec("enabled", "enabled")
	body := ""
	if st != nil {
		j, _ := json.Marshal(st)
		body = string(j)
	}
	sec("status", body)
	for _, k := range []string{"statedir", "unit", "authkey", "url", "root", "now", "show", "legacy", "sums", "sshd-pending"} {
		v, ok := extra[k]
		if !ok {
			switch k {
			case "statedir":
				v = "0 700"
			case "unit":
				v = fmt.Sprintf("%x", sha256Sum(tsnetUnitFile()))
			case "root":
				v = "0"
			case "show":
				v = "MainPID=42\nNRestarts=0\nSubState=running"
			}
		}
		sec(k, v)
	}
	return b.String()
}

func runningStatus() *tsnetServeStatus {
	st := &tsnetServeStatus{Hostname: "yoho-gate-web-1", WantTag: "tag:yoho-gate", Listen: ":7022", Listening: true, PID: 42, Updated: time.Now().UTC()}
	st.BackendState, st.Node, st.NodeID = "Running", "yoho-gate-web-1.tail1234.ts.net", "nGate"
	st.IPs, st.Tags = []string{"100.64.0.9"}, []string{"tag:yoho-gate"}
	return st
}

func TestTsnetDoctorFindings(t *testing.T) {
	conf := GateConfig{Network: "tsnet", Tsnet: &TsnetGateConfig{Hostname: "yoho-gate-web-1", Tag: "tag:yoho-gate"}}
	now := time.Now()
	sev := func(fs []doctorFinding, s string) []string {
		var out []string
		for _, f := range fs {
			if f.Severity == s {
				out = append(out, f.Message)
			}
		}
		return out
	}
	ok := tsnetDoctorFindings("web-1", conf, probeOutput("active", runningStatus(), nil), now)
	if e, w := sev(ok, severityError), sev(ok, severityWarning); len(e)+len(w) != 0 {
		t.Fatalf("healthy: errors %v warnings %v", e, w)
	}
	expiring := runningStatus()
	soon := now.Add(3 * 24 * time.Hour)
	expiring.KeyExpiry = &soon
	later := now.Add(90 * 24 * time.Hour)
	tagged := runningStatus()
	tagged.KeyExpiry = &later
	untagged := runningStatus()
	untagged.Tags = nil
	expired := runningStatus()
	expired.Expired = true
	login := runningStatus()
	login.BackendState, login.AuthURL = "NeedsLogin", "https://login.tailscale.com/a/abc123"
	notListening := runningStatus()
	notListening.Listening, notListening.Listen = false, ""
	cases := []struct {
		name    string
		out     string
		sev     string
		contain string
	}{
		{"unit inactive", probeOutput("inactive", runningStatus(), nil), severityError, "is inactive"},
		{"unit missing", probeOutput("", nil, nil), severityError, "is not installed"},
		{"state dir mode", probeOutput("active", runningStatus(), map[string]string{"statedir": "0 755"}), severityError, "must be root-owned with mode 0700"},
		{"state dir owner", probeOutput("active", runningStatus(), map[string]string{"statedir": "1000 700"}), severityError, "must be root-owned"},
		{"state dir missing", probeOutput("active", runningStatus(), map[string]string{"statedir": "missing"}), severityError, "is missing"},
		{"old unit", probeOutput("active", runningStatus(), map[string]string{"unit": "abc"}), severityWarning, "differs from this yoho version's"},
		{"key soon", probeOutput("active", expiring, nil), severityWarning, "key expires in"},
		{"key expiry on tagged node", probeOutput("active", tagged, nil), severityWarning, "key expiry is not disabled"},
		{"no tag", probeOutput("active", untagged, nil), severityError, "does not carry tag:yoho-gate"},
		{"expired", probeOutput("active", expired, nil), severityError, "has expired"},
		{"not logged in", probeOutput("active", login, nil), severityError, "NeedsLogin"},
		{"not listening", probeOutput("active", notListening, nil), severityError, "does not listen on :7022"},
		{"key file left", probeOutput("active", runningStatus(), map[string]string{"authkey": "present"}), severityWarning, "still on the Server"},
		{"legacy sudoers", probeOutput("active", runningStatus(), map[string]string{"legacy": "/etc/sudoers.d/yoho-gate\n/etc/ssh/sshd_config.d/yoho-gate.conf"}), severityError, "/etc/sudoers.d/yoho-gate is still there"},
		{"no root", probeOutput("active", nil, map[string]string{"root": "1000"}), severityWarning, "without root"},
		{"no status", probeOutput("active", nil, nil), severityError, "has written no status"},
		{"stale status", probeOutput("active", runningStatus(), map[string]string{"now": fmt.Sprint(now.Add(time.Hour).Unix())}), severityWarning, "old"},
	}
	for _, c := range cases {
		fs := tsnetDoctorFindings("web-1", conf, c.out, now)
		found := false
		for _, m := range sev(fs, c.sev) {
			if strings.Contains(m, c.contain) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no %s containing %q in %+v", c.name, c.sev, c.contain, fs)
		}
	}
	// The login URL is the hint of a node waiting for a login.
	fs := tsnetDoctorFindings("web-1", conf, probeOutput("active", login, nil), now)
	hinted := false
	for _, f := range fs {
		hinted = hinted || strings.Contains(f.Hint, "https://login.tailscale.com/a/abc123")
	}
	if !hinted {
		t.Fatalf("login hint: %+v", fs)
	}
	// Through gateDoctorFindings with gate.json.
	j, _ := json.Marshal(conf)
	all := gateDoctorFindings("web-1", "yoho-gate", "@@gate.json\n"+string(j)+"\n"+probeOutput("active", runningStatus(), nil))
	if len(sev(all, severityError)) != 0 || !strings.Contains(fmt.Sprint(all), "tsnet Gate: node yoho-gate-web-1.tail1234.ts.net is logged in") {
		t.Fatalf("gateDoctorFindings: %+v", all)
	}
	// The doctor script probes the unit only for a tsnet gate.json.
	if s := gateDoctorScript("yoho-gate"); !strings.Contains(s, `"network"[[:space:]]*:[[:space:]]*"tsnet"`) || !strings.Contains(s, "@@tsnet-status") {
		t.Fatal("doctor script lacks the tsnet probe")
	}
}

// tsnetFakeHost answers the tsnet probe with a sequence of outputs.
type tsnetFakeHost struct {
	mu      sync.Mutex
	probes  []string
	scripts []string
}

func (h *tsnetFakeHost) Name() string { return "web-1" }
func (h *tsnetFakeHost) Run(ctx context.Context, c remote.Cmd) error {
	_, err := h.Output(ctx, c)
	return err
}
func (h *tsnetFakeHost) Output(_ context.Context, c remote.Cmd) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.scripts = append(h.scripts, c.Script)
	if strings.Contains(c.Script, "@@tsnet-status") && len(h.probes) > 0 {
		out := h.probes[0]
		if len(h.probes) > 1 {
			h.probes = h.probes[1:]
		}
		return out, nil
	}
	return "", nil
}
func (h *tsnetFakeHost) WriteFile(context.Context, string, []byte, os.FileMode, bool) error {
	return nil
}
func (h *tsnetFakeHost) ReadFile(context.Context, string, bool) ([]byte, error) {
	return nil, os.ErrNotExist
}
func (h *tsnetFakeHost) Close() error { return nil }

func TestWaitTsnetNodePrintsLoginURLOnce(t *testing.T) {
	old := tsnetPollInterval
	tsnetPollInterval = time.Millisecond
	t.Cleanup(func() { tsnetPollInterval = old })
	waiting := runningStatus()
	waiting.PID = 43
	waiting.BackendState, waiting.AuthURL, waiting.Node = "NeedsLogin", "https://login.tailscale.com/a/xyz", ""
	stale := runningStatus() // the replaced process's status
	up := runningStatus()
	up.PID = 43
	main43 := map[string]string{"show": "MainPID=43\nNRestarts=0\nSubState=running"}
	h := &tsnetFakeHost{probes: []string{
		probeOutput("active", stale, main43), // written by the replaced process
		probeOutput("activating", nil, main43),
		probeOutput("active", waiting, main43),
		probeOutput("active", waiting, main43),
		probeOutput("active", waiting, main43),
		probeOutput("active", up, main43),
	}}
	var buf bytes.Buffer
	a := tsnetApp(config.Destination{})
	a.ui = ui.New(&buf, ui.Human, false)
	conf := &TsnetGateConfig{Hostname: "yoho-gate-web-1", Tag: "tag:yoho-gate"}
	st, err := a.waitTsnetNode(context.Background(), h, conf, time.Minute)
	if err != nil || st.PID != 43 || !st.Running() {
		t.Fatalf("%+v %v\n%s", st, err, buf.String())
	}
	if n := strings.Count(buf.String(), "https://login.tailscale.com/a/xyz"); n != 1 {
		t.Fatalf("URL printed %d times:\n%s", n, buf.String())
	}
	// A stale Running status from an earlier process is never ready.
	h = &tsnetFakeHost{probes: []string{probeOutput("active", stale, main43)}}
	if _, err := a.waitTsnetNode(context.Background(), h, conf, 10*time.Millisecond); err == nil {
		t.Fatal("stale status taken as ready")
	}
	// Up but not listening on the Gate port is not ready.
	deaf := runningStatus()
	deaf.Listening = false
	h = &tsnetFakeHost{probes: []string{probeOutput("active", deaf, nil)}}
	if _, err := a.waitTsnetNode(context.Background(), h, conf, 10*time.Millisecond); err == nil {
		t.Fatal("not listening taken as ready")
	}
	// A failed unit, a restart loop, or a status error fail at once.
	broken := runningStatus()
	broken.BackendState, broken.Error = "NoState", "listen :7022: address in use"
	for name, probes := range map[string][]string{
		"failed":       {probeOutput("failed", nil, nil)},
		"auto-restart": {probeOutput("activating", nil, map[string]string{"show": "MainPID=0\nNRestarts=3\nSubState=auto-restart"})},
		"restarts":     {probeOutput("activating", nil, nil), probeOutput("activating", nil, map[string]string{"show": "MainPID=44\nNRestarts=1\nSubState=start"})},
		"status error": {probeOutput("active", broken, nil)},
	} {
		h = &tsnetFakeHost{probes: probes}
		start := time.Now()
		if _, err := a.waitTsnetNode(context.Background(), h, conf, time.Minute); err == nil || time.Since(start) > 5*time.Second {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A timeout names the state.
	h = &tsnetFakeHost{probes: []string{probeOutput("active", waiting, main43)}}
	if _, err := a.waitTsnetNode(context.Background(), h, conf, 10*time.Millisecond); err == nil || !strings.Contains(err.Error(), "NeedsLogin") {
		t.Fatalf("timeout: %v", err)
	}
}

func TestTsnetNodeWarningsAndMessage(t *testing.T) {
	conf := &TsnetGateConfig{Hostname: "yoho-gate-web-1", Tag: "tag:yoho-gate"}
	if w := tsnetNodeWarnings(conf, runningStatus(), time.Now()); len(w) != 0 {
		t.Fatalf("healthy: %v", w)
	}
	msg := tsnetInstallMessage("web-1", "web-1", conf, runningStatus())
	for _, want := range []string{`"tag:yoho-gate": ["autogroup:admin"]`, `"dst": ["tag:yoho-gate"], "ip": ["tcp:7022"]`, "gate_network: tsnet", "no SSH key"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "gate_tsnet_hostname") {
		t.Errorf("default hostname named:\n%s", msg)
	}
	custom := &TsnetGateConfig{Hostname: "edge", Tag: "tag:edge", Port: 8022}
	msg = tsnetInstallMessage("web-1", "web-1", custom, nil)
	if !strings.Contains(msg, "gate_tsnet_hostname: edge") || !strings.Contains(msg, "gate_address: edge:8022") || !strings.Contains(msg, `"tcp:8022"`) {
		t.Fatalf("custom:\n%s", msg)
	}
	if !strings.Contains(msg, "gate_tsnet_tag: tag:edge") {
		t.Fatalf("custom tag not named:\n%s", msg)
	}
	if strings.Contains(tsnetInstallMessage("web-1", "web-1", conf, runningStatus()), "gate_tsnet_tag") {
		t.Fatal("default tag named")
	}
	// The control server named the node differently: Members dial that.
	renamed := runningStatus()
	renamed.Node = "yoho-gate-web-1-1.tail1234.ts.net"
	if msg = tsnetInstallMessage("web-1", "web-1", conf, renamed); !strings.Contains(msg, "gate_address: yoho-gate-web-1-1.tail1234.ts.net") || strings.Contains(msg, ":7022 ") {
		t.Fatalf("renamed node:\n%s", msg)
	}
	if msg = tsnetInstallMessage("web-1", "web-1", custom, renamed); !strings.Contains(msg, "gate_address: yoho-gate-web-1-1.tail1234.ts.net:8022") {
		t.Fatalf("renamed node, custom port:\n%s", msg)
	}
	if strings.Contains(tsnetInstallMessage("web-1", "web-1", conf, runningStatus()), "gate_address") {
		t.Fatal("gate_address for a node named as requested")
	}
	if !strings.Contains(gateNetworkLine(&GateConfig{Network: "tsnet", Tsnet: conf}), "tsnet (node yoho-gate-web-1, port 7022, tag:yoho-gate)") ||
		!strings.Contains(gateNetworkLine(nil), "none") || !strings.Contains(gateNetworkLine(&GateConfig{}), "public") {
		t.Fatal("gateNetworkLine")
	}
}

func TestStrandedMembersTsnet(t *testing.T) {
	m := map[string]*gate.Members{"shop/production": {Members: map[string]gate.Member{
		"alice": {Verbs: []string{"deploy"}, Tailscale: "alice@example.com"},
		"bob":   {Verbs: []string{"ps"}},
	}}}
	if got := strandedMembers(gate.NetworkTsnet, m, map[string]bool{"bob": true}); strings.Join(got, ",") != "shop/production: bob" {
		t.Fatalf("got %v", got)
	}
}

func TestTsnetGateAddr(t *testing.T) {
	for _, c := range []struct {
		dest config.Destination
		want string
	}{
		{config.Destination{}, "yoho-gate-web-1:7022"},
		{config.Destination{GateTsnetHostname: "edge"}, "edge:7022"},
		{config.Destination{GateAddress: "edge.tail1234.ts.net"}, "edge.tail1234.ts.net:7022"},
		{config.Destination{GateAddress: "100.64.0.9:8022"}, "100.64.0.9:8022"},
		{config.Destination{GateAddress: "fd7a:115c:a1e0::9"}, "[fd7a:115c:a1e0::9]:7022"},
	} {
		if got := tsnetApp(c.dest).tsnetGateAddr(); got != c.want {
			t.Errorf("%+v: got %s, want %s", c.dest, got, c.want)
		}
	}
}

// TestGateViaTsnetRefusesArgvIdentity: `yoho gate --via tsnet` takes its
// identity only from descriptor 3; flags that could name one are refused.
func TestGateViaTsnetRefusesArgvIdentity(t *testing.T) {
	for _, args := range [][]string{
		{"--via", "tsnet", "--member", "alice"},
		{"--via", "tsnet", "--tailscale-identity", `{"login":"alice@example.com"}`},
		{"--via", "tsnet", "--key", "SHA256:x"},
		{"--via", "tsnet", "--rollout", "shop/production"},
	} {
		c := gateCmd(&globals{})
		c.SetArgs(args)
		c.SetOut(&bytes.Buffer{})
		c.SetErr(&bytes.Buffer{})
		c.SilenceUsage, c.SilenceErrors = true, true
		err := c.Execute()
		if err == nil || !strings.Contains(err.Error(), "--via tsnet takes no") {
			t.Errorf("%v: %v", args, err)
		}
	}
	var serve *cobra.Command
	for _, sub := range gateCmd(&globals{}).Commands() {
		if sub.Name() == "serve" {
			serve = sub
		}
	}
	if serve == nil || !serve.Hidden {
		t.Fatal("gate serve missing")
	}
}

func sha256Sum(s string) [32]byte { return sha256.Sum256([]byte(s)) }

func TestPickGatePeer(t *testing.T) {
	gatePeer := tsnode.Peer{HostName: "yoho-gate-web-1", DNSName: "yoho-gate-web-1.tail1234.ts.net", NodeID: "nG", IPs: []string{"fd7a:115c:a1e0::9", "100.64.0.9"}, Tags: []string{"tag:yoho-gate"}}
	impostor := tsnode.Peer{HostName: "yoho-gate-web-1", DNSName: "yoho-gate-web-1-1.tail1234.ts.net", NodeID: "nI", IPs: []string{"100.64.0.66"}}
	sameName := tsnode.Peer{HostName: "laptop", DNSName: "yoho-gate-web-1.other.ts.net", NodeID: "nL", IPs: []string{"100.64.0.77"}}
	peers := []tsnode.Peer{impostor, gatePeer, sameName}
	for _, host := range []string{"yoho-gate-web-1", "yoho-gate-web-1.tail1234.ts.net", "YOHO-GATE-WEB-1.tail1234.ts.net.", "100.64.0.9", "[fd7a:115c:a1e0::9]"} {
		p, err := pickGatePeer(peers, host, "tag:yoho-gate")
		if err != nil || p.NodeID != "nG" {
			t.Errorf("%s: %+v %v", host, p, err)
		}
	}
	for name, c := range map[string]struct {
		peers []tsnode.Peer
		host  string
		tag   string
		want  string
	}{
		"untagged impostor only": {[]tsnode.Peer{impostor}, "yoho-gate-web-1-1", "tag:yoho-gate", "does not carry tag:yoho-gate"},
		"wrong tag":              {peers, "yoho-gate-web-1", "tag:edge", "does not carry tag:edge"},
		"no such node":           {peers, "yoho-gate-db", "tag:yoho-gate", "no node named yoho-gate-db"},
		"address of another":     {peers, "100.64.0.66", "tag:yoho-gate", "does not carry"},
		"two tagged nodes":       {[]tsnode.Peer{gatePeer, {DNSName: "yoho-gate-web-1.x.ts.net", IPs: []string{"100.64.0.10"}, Tags: []string{"tag:yoho-gate"}}}, "yoho-gate-web-1", "tag:yoho-gate", "several tailnet nodes"},
	} {
		if _, err := pickGatePeer(c.peers, c.host, c.tag); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// fakeTailnet is a tailnetPath whose dials connect to a local pipe and
// whose WhoIs answers from a table.
type fakeTailnet struct {
	peers  []tsnode.Peer
	whois  map[string]*tsnode.Identity // by IP
	remote string                      // the conn's remote address; default the dialed one
	dialed []string
	sent   *sentBytes
}

type sentBytes struct {
	mu sync.Mutex
	n  int
}

func (s *sentBytes) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n += len(p)
	return len(p), nil
}

func (s *sentBytes) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

func (f *fakeTailnet) Peers(context.Context) ([]tsnode.Peer, error) { return f.peers, nil }
func (f *fakeTailnet) Dial(_ context.Context, addr string) (net.Conn, error) {
	f.dialed = append(f.dialed, addr)
	c, s := net.Pipe()
	go func() { io.Copy(f.sent, s) }()
	r := addr
	if f.remote != "" {
		r = f.remote
	}
	return &remoteConn{Conn: c, remote: r}, nil
}
func (f *fakeTailnet) WhoIs(_ context.Context, addr string) (*tsnode.Identity, error) {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return nil, err
	}
	if id := f.whois[ap.Addr().String()]; id != nil {
		return id, nil
	}
	return nil, errors.New("no node")
}

type remoteConn struct {
	net.Conn
	remote string
}

func (c *remoteConn) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.MustParseAddrPort(c.remote))
}

// The CLI's connection is bound to the Gate peer it picked: WhoIs before
// the dial and on the connected address must name that node with the
// Gate tag, or the dial fails closed before any request byte.
func TestDialTsnetGateBindsThePeer(t *testing.T) {
	gatePeer := tsnode.Peer{HostName: "yoho-gate-web-1", DNSName: "yoho-gate-web-1.ts.net", NodeID: "nG", IPs: []string{"fd7a:115c:a1e0::9", "100.64.0.9"}, Tags: []string{"tag:yoho-gate"}}
	gateID := &tsnode.Identity{Node: "yoho-gate-web-1.ts.net", NodeID: "nG", Tags: []string{"tag:yoho-gate"}}
	ok := func() *fakeTailnet {
		return &fakeTailnet{peers: []tsnode.Peer{gatePeer}, sent: new(sentBytes),
			whois: map[string]*tsnode.Identity{"100.64.0.9": gateID, "fd7a:115c:a1e0::9": gateID}}
	}
	f := ok()
	conn, err := dialTsnetGate(context.Background(), f, "yoho-gate-web-1:7022", "tag:yoho-gate")
	if err != nil || f.dialed[0] != "100.64.0.9:7022" {
		t.Fatalf("by name: %v %v", f.dialed, err)
	}
	conn.Close()
	// An IP literal in gate_address is dialed as given: IPv6 stays IPv6.
	f = ok()
	if conn, err = dialTsnetGate(context.Background(), f, "[fd7a:115c:a1e0::9]:7022", "tag:yoho-gate"); err != nil || f.dialed[0] != "[fd7a:115c:a1e0::9]:7022" {
		t.Fatalf("v6 literal: %v %v", f.dialed, err)
	}
	conn.Close()

	for name, c := range map[string]struct {
		mod    func(*fakeTailnet)
		want   string
		dialed bool
	}{
		"WhoIs names another node": {func(f *fakeTailnet) {
			f.whois["100.64.0.9"] = &tsnode.Identity{Node: "evil", NodeID: "nE", Tags: []string{"tag:yoho-gate"}}
		}, "belongs to tailnet node evil", false},
		"WhoIs lacks the tag": {func(f *fakeTailnet) {
			f.whois["100.64.0.9"] = &tsnode.Identity{Node: "yoho-gate-web-1.ts.net", NodeID: "nG"}
		}, "does not carry tag:yoho-gate", false},
		"WhoIs fails": {func(f *fakeTailnet) { delete(f.whois, "100.64.0.9") }, "cannot confirm", false},
		"no node ID":  {func(f *fakeTailnet) { f.peers[0].NodeID = "" }, "has no node ID", false},
		"conn from elsewhere": {func(f *fakeTailnet) {
			f.remote = "100.64.0.66:7022"
			f.whois["100.64.0.66"] = &tsnode.Identity{Node: "other", NodeID: "nO", Tags: []string{"tag:yoho-gate"}}
		}, "came back from 100.64.0.66:7022", true},
	} {
		f := ok()
		f.peers = []tsnode.Peer{gatePeer}
		c.mod(f)
		_, err := dialTsnetGate(context.Background(), f, "yoho-gate-web-1:7022", "tag:yoho-gate")
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "refused") {
			t.Errorf("%s: %v", name, err)
		}
		if (len(f.dialed) > 0) != c.dialed {
			t.Errorf("%s: dialed %v", name, f.dialed)
		}
		time.Sleep(10 * time.Millisecond)
		if f.sent.Len() != 0 {
			t.Errorf("%s: sent %d bytes", name, f.sent.Len())
		}
	}
}

func TestMemberHostname(t *testing.T) {
	for in, want := range map[string]string{
		"Mikes-MacBook-Pro.local": "yoho-member-mikes-macbook-pro-local",
		"":                        "yoho-member",
		"---":                     "yoho-member",
		strings.Repeat("a", 80):   "yoho-member-" + strings.Repeat("a", 51),
	} {
		got := memberHostname(in)
		if got != want || gate.ValidTsnetHostname(got) != nil {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestTsnetClientConfig(t *testing.T) {
	for _, k := range []string{"TS_AUTHKEY", "YOHO_TSNET_TAGS", "TS_CONTROL_URL"} {
		t.Setenv(k, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	a := tsnetApp(config.Destination{})
	s := a.tsnetClientConfig()
	if s.Err != nil || s.Ephemeral || s.ControlURL != "" || !strings.HasPrefix(s.Hostname, "yoho-member") || !strings.HasSuffix(s.StateDir, filepath.Join("yoho", "tsnet")) {
		t.Fatalf("plain: %+v", s)
	}
	// The control server reaches the node's config: gate_tsnet_control_url,
	// with TS_CONTROL_URL taking precedence (a headscale key never goes to
	// Tailscale's control plane).
	a = tsnetApp(config.Destination{GateTsnetControlURL: "https://hs.example.com"})
	if c := tsnodeConfig(a.tsnetClientConfig(), "/state"); c.ControlURL != "https://hs.example.com" || c.Dir != "/state" {
		t.Fatalf("yoho file control URL: %+v", c)
	}
	t.Setenv("TS_CONTROL_URL", "https://hs2.example.com")
	if c := tsnodeConfig(a.tsnetClientConfig(), "/state"); c.ControlURL != "https://hs2.example.com" {
		t.Fatalf("TS_CONTROL_URL: %+v", c)
	}
	t.Setenv("TS_CONTROL_URL", "ftp://x")
	if s := a.tsnetClientConfig(); s.Err == nil {
		t.Fatal("bad control URL accepted")
	}
	t.Setenv("TS_CONTROL_URL", "")
	t.Setenv("YOHO_TSNET_TAGS", "tag:yoho-ci")
	if s := a.tsnetClientConfig(); s.Tags[0] != "tag:yoho-ci" {
		t.Fatal("YOHO_TSNET_TAGS")
	}
	t.Setenv("YOHO_TSNET_TAGS", "")
	t.Setenv("TS_AUTHKEY", "tskey-client-x")
	if s := a.tsnetClientConfig(); !s.Ephemeral || s.Hostname != "yoho-ci" || s.Tags[0] != "tag:yoho-ci" {
		t.Fatalf("CI: %+v", s)
	}
	if c := tsnodeConfig(a.tsnetClientConfig(), "/tmp/x"); !c.Ephemeral || !c.Memory || c.AuthKey != "tskey-client-x" {
		t.Fatalf("CI node: %+v", c)
	}
	// Without a config dir only a node that keeps state fails, and only
	// when it starts.
	t.Setenv("TS_AUTHKEY", "")
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	if s := a.tsnetClientConfig(); s.Err != nil || s.StateErr == nil {
		t.Fatalf("no config dir: %+v", s)
	}
}

// Switching away or purging never deletes the unit's files while it still
// runs.
func TestTsnetRemoveRefusesARunningUnit(t *testing.T) {
	bin, _ := fakeSystemBin(t)
	root := t.TempDir()
	unit, key, state := filepath.Join(root, "unit"), filepath.Join(root, "key"), filepath.Join(root, "state")
	conf, sd := filepath.Join(root, "gate-tsnet.json"), t.TempDir()
	os.WriteFile(unit, []byte("x"), 0o644)
	os.WriteFile(key, []byte("x"), 0o600)
	os.MkdirAll(state, 0o700)
	active := filepath.Join(root, "active")
	os.WriteFile(active, []byte("active\n"), 0o644)
	t.Setenv("FAKE_ACTIVE_FILE", active)
	if out, err := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, sd, true), ""); err == nil || !strings.Contains(out, "did not stop") {
		t.Fatalf("remove: %v %s", err, out)
	}
	if _, err := runScript(t, bin, tsnetPrepareScriptAt(state, gate.TsnetUnit, true), ""); err == nil {
		t.Fatal("purge of a running node's state")
	}
	for _, p := range []string{unit, key, state} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s deleted while the unit runs", p)
		}
	}
	// The stop command's error is reported, not discarded.
	t.Setenv("FAKE_STOP_FAIL", "1")
	if out, err := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, sd, true), ""); err == nil || !strings.Contains(out, "Job for unit failed") || !strings.Contains(out, "ActiveState=active") {
		t.Fatalf("stop error: %v %s", err, out)
	}
	t.Setenv("FAKE_STOP_FAIL", "")
	// systemd must confirm the stop: a failed or empty answer is not one.
	os.WriteFile(active, []byte("inactive\n"), 0o644)
	for _, show := range []string{"fail", "empty"} {
		t.Setenv("FAKE_SHOW", show)
		if out, err := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, sd, true), ""); err == nil || !strings.Contains(out, "did not stop") {
			t.Fatalf("show %s: remove %v %s", show, err, out)
		}
		if _, err := runScript(t, bin, tsnetPrepareScriptAt(state, gate.TsnetUnit, true), ""); err == nil {
			t.Fatalf("show %s: purge", show)
		}
		if _, err := os.Stat(state); err != nil {
			t.Fatalf("show %s: state deleted", show)
		}
	}
	t.Setenv("FAKE_SHOW", "")
	if out, err := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, sd, true), ""); err != nil || strings.TrimSpace(out) != "removed" {
		t.Fatalf("stopped: %v %s", err, out)
	}
	// No unit file, but systemd still runs the unit: not "none".
	os.WriteFile(active, []byte("active\n"), 0o644)
	if out, err := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, sd, false), ""); err == nil || !strings.Contains(out, "did not stop") {
		t.Fatalf("loaded without a file: %v %s", err, out)
	}
	os.WriteFile(active, []byte("failed\n"), 0o644)
	if out, err := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, sd, false), ""); err != nil || strings.TrimSpace(out) != "none" {
		t.Fatalf("failed unit, no files: %v %s", err, out)
	}
	// Retiring the OpenSSH Gate is idempotent.
	sud, keys := filepath.Join(root, "sudoers"), filepath.Join(root, "gate-keys")
	os.WriteFile(sud, []byte("x"), 0o440)
	if out, _ := runScript(t, bin, retireOpenSSHGateScript(sud, keys), ""); strings.TrimSpace(out) != "removed" {
		t.Fatalf("retire: %s", out)
	}
	if out, _ := runScript(t, bin, retireOpenSSHGateScript(sud, keys), ""); strings.TrimSpace(out) != "none" {
		t.Fatalf("retire again: %s", out)
	}
}

// scriptHost answers scripts by substring.
type scriptHost struct {
	tsnetFakeHost
	answers map[string]string
	fail    map[string]bool
	ran     []string
}

func (h *scriptHost) Output(_ context.Context, c remote.Cmd) (string, error) {
	h.ran = append(h.ran, c.Script)
	for k, v := range h.answers {
		if strings.Contains(c.Script, k) {
			return v, nil
		}
	}
	for k := range h.fail {
		if strings.Contains(c.Script, k) {
			return "", fmt.Errorf("exit 1")
		}
	}
	return "", nil
}
func (h *scriptHost) Run(ctx context.Context, c remote.Cmd) error {
	_, err := h.Output(ctx, c)
	return err
}
func (h *scriptHost) ReadFile(context.Context, string, bool) ([]byte, error) {
	h.ran = append(h.ran, "readfile")
	return nil, os.ErrNotExist
}

func TestCheckTsnetBinaryAndKeys(t *testing.T) {
	h := &scriptHost{answers: map[string]string{"gate serve --check": tsnetCheckOK}}
	if err := checkTsnetBinary(context.Background(), h, "/usr/local/bin/yoho.yoho-new"); err != nil {
		t.Fatal(err)
	}
	h = &scriptHost{answers: map[string]string{"gate serve --check": "Error: this yoho was built without tsnet"}}
	if err := checkTsnetBinary(context.Background(), h, "/usr/local/bin/yoho"); err == nil || !strings.Contains(err.Error(), "cannot serve a tsnet Gate") {
		t.Fatalf("notsnet binary: %v", err)
	}
	// A fresh tsnet Gate has no Gate user: zero keys, no error.
	a := tsnetApp(config.Destination{})
	h = &scriptHost{fail: map[string]bool{"id -u": true}}
	keys, err := a.gateKeysFor(context.Background(), h, &GateConfig{Network: "tsnet"})
	if err != nil || keys != nil {
		t.Fatalf("tsnet keys: %v %v", keys, err)
	}
	for _, r := range h.ran {
		if r == "readfile" || strings.Contains(r, "getent") {
			t.Fatalf("read keys of a missing user: %v", h.ran)
		}
	}
}

func TestPickGateNetworkWithoutTsnetBuild(t *testing.T) {
	c, err := pickGateNetwork(gateNetworkInputs{Systemd: true, NoTsnet: true})
	if err != nil || c.Network != "public" || !strings.Contains(c.Why, "without tsnet") {
		t.Fatalf("%+v %v", c, err)
	}
}

// installHost plays a Server for installTsnetGate: every probe returns
// probe, the retire scripts answer from retire and sshd, and the scripts
// run are recorded in order.
type installHost struct {
	tsnetFakeHost
	probe, retire, sshd string
	ran                 []string
}

func (h *installHost) Output(_ context.Context, c remote.Cmd) (string, error) {
	h.ran = append(h.ran, c.Script)
	switch {
	case strings.Contains(c.Script, "@@tsnet-status"):
		return h.probe, nil
	case strings.Contains(c.Script, "tailscaled.state"):
		return "state\n", nil
	case strings.Contains(c.Script, sshdReloadPendingPath) && strings.Contains(c.Script, "reload_sshd"):
		return h.sshd, nil
	case strings.Contains(c.Script, retireOpenSSHGateScript(sudoersPath, gateKeysPath)):
		return h.retire, nil
	}
	return "", nil
}
func (h *installHost) Run(ctx context.Context, c remote.Cmd) error {
	_, err := h.Output(ctx, c)
	return err
}

func (h *installHost) index(sub string) int {
	for i, s := range h.ran {
		if strings.Contains(s, sub) {
			return i
		}
	}
	return -1
}

// Once the node serves, the sudoers rule and keys command are removed
// first and whatever sshd does; an sshd that cannot be reloaded is a
// warning, not a failed install.
func TestInstallTsnetRetiresSudoersBeforeSSHD(t *testing.T) {
	old := tsnetPollInterval
	tsnetPollInterval = time.Millisecond
	t.Cleanup(func() { tsnetPollInterval = old })
	conf := &TsnetGateConfig{Hostname: "yoho-gate-web-1", Tag: "tag:yoho-gate"}
	a := tsnetApp(config.Destination{})
	sc, _ := json.Marshal(tsnetServeConfig{Root: a.root(), TsnetGateConfig: *conf})
	c1 := fmt.Sprintf("%x", sha256.Sum256(sc))
	up := runningStatus()
	up.BinarySHA256, up.ConfigSHA256 = "b1", c1
	sums := map[string]string{"sums": "b1  " + GateBinary + "\n" + c1 + "  " + gate.TsnetConfigPath}
	var buf bytes.Buffer
	a.ui = ui.New(&buf, ui.Human, false)
	recorded := &GateConfig{Root: a.root(), Network: "tsnet", Tsnet: conf}
	h := &installHost{probe: probeOutput("active", up, sums), retire: "removed\n", sshd: "noreload\n"}
	if err := a.installTsnetGate(context.Background(), h, recorded, conf, tsnetInstallFlags{LoginTimeout: time.Minute}, false); err != nil {
		t.Fatalf("%v\n%s", err, buf.String())
	}
	retireMark := retireOpenSSHGateScript(sudoersPath, gateKeysPath)
	gateJSON := "f=" + remote.Quote(GateConfigPath)
	sud, sshd, sw := h.index(retireMark), h.index("reload_sshd"), h.index(gateJSON)
	if sud < 0 || sshd < 0 || sud > sshd {
		t.Fatalf("sudoers at %d, sshd at %d", sud, sshd)
	}
	// gate.json says tsnet only once the node serves, before the retiring.
	if sw < 0 || sw > sud || h.index("@@tsnet-status") > sw {
		t.Fatalf("gate.json switched at %d (retire %d)", sw, sud)
	}
	if h.index("f="+remote.Quote(gate.TsnetConfigPath)) >= 0 {
		t.Fatal("rewrote an unchanged node config")
	}
	if !strings.Contains(buf.String(), "sshd could not be reloaded") || !strings.Contains(buf.String(), "yoho doctor") {
		t.Fatalf("no reload warning:\n%s", buf.String())
	}
	// Nothing changed and the running process matches the files: no restart.
	if h.index("[ 1 = 1 ]; then systemctl restart") >= 0 {
		t.Fatal("restarted a current unit")
	}

	// An interrupted reinstall left a new binary that the running process
	// did not start from: this run restarts it.
	stale := runningStatus()
	stale.BinarySHA256, stale.ConfigSHA256 = "b0", c1
	h = &installHost{probe: probeOutput("active", stale, sums), retire: "none\n", sshd: "none\n"}
	buf.Reset()
	a.installTsnetGate(context.Background(), h, recorded, conf, tsnetInstallFlags{LoginTimeout: 10 * time.Millisecond}, false)
	if h.index("[ 1 = 1 ]; then systemctl restart") < 0 || !strings.Contains(buf.String(), "not "+GateBinary+" as installed") {
		t.Fatalf("stale binary not restarted:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), "Retire the OpenSSH Gate") {
		t.Fatalf("a retire step with nothing to retire:\n%s", buf.String())
	}

	// A node without its tag is not ready: no success, and the OpenSSH
	// Gate stays.
	untagged := runningStatus()
	untagged.Tags = nil
	untagged.BinarySHA256, untagged.ConfigSHA256 = "b1", c1
	h = &installHost{probe: probeOutput("active", untagged, sums), retire: "removed\n", sshd: "removed\n"}
	buf.Reset()
	err := a.installTsnetGate(context.Background(), h, recorded, conf, tsnetInstallFlags{LoginTimeout: 20 * time.Millisecond}, false)
	if err == nil || h.index(retireMark) >= 0 || h.index("reload_sshd") >= 0 || h.index(gateJSON) >= 0 || strings.Contains(buf.String(), "tsnet Gate installed") {
		t.Fatalf("untagged node: %v\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "tagOwners") || !strings.Contains(buf.String(), "does not carry tag:yoho-gate") || !strings.Contains(buf.String(), "was not switched to tsnet") {
		t.Fatalf("tag hint:\n%s", buf.String())
	}
}

func TestTsnetStaleReason(t *testing.T) {
	up := runningStatus()
	up.BinarySHA256, up.ConfigSHA256 = "b1", "c1"
	sums := "b1  " + GateBinary + "\nc1  " + gate.TsnetConfigPath
	for name, c := range map[string]struct {
		active string
		st     func(*tsnetServeStatus)
		extra  map[string]string
		want   string
	}{
		"current":       {"active", nil, nil, ""},
		"daemon-reload": {"active", nil, map[string]string{"show": "MainPID=42\nNeedDaemonReload=yes"}, "unit file"},
		"binary":        {"active", func(s *tsnetServeStatus) { s.BinarySHA256 = "b0" }, nil, "as installed"},
		"config":        {"active", func(s *tsnetServeStatus) { s.ConfigSHA256 = "c0" }, nil, "another"},
		"old serve":     {"active", func(s *tsnetServeStatus) { s.BinarySHA256 = "" }, nil, "predates"},
		"key waits":     {"active", func(s *tsnetServeStatus) { s.BackendState = "NeedsLogin" }, map[string]string{"authkey": "present"}, "auth key"},
		"not running":   {"inactive", func(s *tsnetServeStatus) { s.BinarySHA256 = "b0" }, nil, ""},
		"other process": {"active", func(s *tsnetServeStatus) { s.PID, s.BinarySHA256 = 7, "b0" }, nil, ""},
	} {
		st := *up
		if c.st != nil {
			c.st(&st)
		}
		extra := map[string]string{"sums": sums}
		for k, v := range c.extra {
			extra[k] = v
		}
		got := parseTsnetProbe(probeOutput(c.active, &st, extra)).staleReason()
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestTsnetRetireSSHDScript(t *testing.T) {
	bin, _ := fakeSystemBin(t)
	root := t.TempDir()
	f, m := filepath.Join(root, "yoho-gate.conf"), filepath.Join(root, "yoho", "pending")
	if out, err := runScript(t, bin, tsnetRetireSSHDScript(f, m, false), ""); err != nil || strings.TrimSpace(out) != "none" {
		t.Fatalf("none: %v %s", err, out)
	}
	// The marker is written before the drop-in goes: a script that cannot
	// write it leaves the drop-in in place.
	os.WriteFile(f, []byte("Match User yoho-gate\n"), 0o644)
	blocked := filepath.Join(root, "blocked")
	os.WriteFile(blocked, nil, 0o644)
	if _, err := runScript(t, bin, tsnetRetireSSHDScript(f, filepath.Join(blocked, "pending"), false), ""); err == nil {
		t.Fatal("marker under a file accepted")
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatal("drop-in removed before the marker was written")
	}
	t.Setenv("FAKE_RELOAD_FAIL", "1")
	if out, err := runScript(t, bin, tsnetRetireSSHDScript(f, m, false), ""); err != nil || strings.TrimSpace(out) != "noreload" {
		t.Fatalf("noreload: %v %s", err, out)
	}
	if _, err := os.Stat(f); err == nil {
		t.Fatal("drop-in restored after a failed reload")
	}
	if _, err := os.Stat(m); err != nil {
		t.Fatal("no pending marker")
	}
	// The next run retries the reload and clears the marker.
	t.Setenv("FAKE_RELOAD_FAIL", "")
	if out, err := runScript(t, bin, tsnetRetireSSHDScript(f, m, false), ""); err != nil || strings.TrimSpace(out) != "removed" {
		t.Fatalf("retry: %v %s", err, out)
	}
	if _, err := os.Stat(m); err == nil {
		t.Fatal("marker kept")
	}
	// Doctor flags a pending reload.
	conf := GateConfig{Network: "tsnet", Tsnet: &TsnetGateConfig{Hostname: "yoho-gate-web-1", Tag: "tag:yoho-gate"}}
	found := false
	for _, fd := range tsnetDoctorFindings("web-1", conf, probeOutput("active", runningStatus(), map[string]string{"sshd-pending": "present"}), time.Now()) {
		if fd.Severity == severityWarning && strings.Contains(fd.Message, "sshd was not reloaded") {
			found = true
		}
	}
	if !found {
		t.Fatal("doctor does not flag a pending sshd reload")
	}
}

// A Server with systemctl but no running systemd (a container): removing
// a tsnet Gate that was never there is a no-op, so public and tailscale
// installs work; tsnet files there fail with a hint, nothing deleted.
func TestTsnetRemoveWithoutSystemd(t *testing.T) {
	bin, log := fakeSystemBin(t)
	root := t.TempDir()
	unit, key, conf, state := filepath.Join(root, "unit"), filepath.Join(root, "key"), filepath.Join(root, "gate-tsnet.json"), filepath.Join(root, "state")
	noSystemd := filepath.Join(root, "no-systemd")
	if out, err := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, noSystemd, false), ""); err != nil || strings.TrimSpace(out) != "none" {
		t.Fatalf("no files: %v %s", err, out)
	}
	if b, _ := os.ReadFile(log); len(b) != 0 {
		t.Fatalf("systemctl called without systemd: %s", b)
	}
	for _, p := range []string{conf, state} {
		if p == state {
			os.MkdirAll(state, 0o700)
		} else {
			os.WriteFile(p, []byte("{}"), 0o600)
		}
		out, err := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, conf, state, noSystemd, true), "")
		if err == nil || !strings.Contains(out, "systemd is not running") || !strings.Contains(out, "by hand") {
			t.Fatalf("%s without systemd: %v %s", p, err, out)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s deleted", p)
		}
		os.RemoveAll(p)
	}
}

// A changed node config goes to gate-tsnet.json (never gate.json first).
func TestInstallTsnetWritesItsOwnConfig(t *testing.T) {
	old := tsnetPollInterval
	tsnetPollInterval = time.Millisecond
	t.Cleanup(func() { tsnetPollInterval = old })
	conf := &TsnetGateConfig{Hostname: "yoho-gate-web-1", Tag: "tag:yoho-gate"}
	a := tsnetApp(config.Destination{})
	untagged := runningStatus()
	untagged.Tags = nil
	h := &installHost{probe: probeOutput("active", untagged, nil)}
	a.installTsnetGate(context.Background(), h, nil, conf, tsnetInstallFlags{LoginTimeout: 10 * time.Millisecond}, false)
	w := h.index("f=" + remote.Quote(gate.TsnetConfigPath))
	if w < 0 || h.index("f="+remote.Quote(GateConfigPath)) >= 0 || h.index("[ 1 = 1 ]; then systemctl restart") < w {
		t.Fatalf("node config at %d; scripts:\n%s", w, strings.Join(h.ran, "\n---\n"))
	}
}

func TestSelfNodeIDNeedsTheTag(t *testing.T) {
	st := &runningStatus().Status
	if id, err := selfNodeID(st, "tag:yoho-gate"); err != nil || id != "nGate" {
		t.Fatalf("%s %v", id, err)
	}
	if _, err := selfNodeID(st, "tag:edge"); err == nil || !strings.Contains(err.Error(), "does not carry tag:edge") {
		t.Fatalf("wrong tag: %v", err)
	}
	st.BackendState = "NeedsLogin"
	if _, err := selfNodeID(st, "tag:yoho-gate"); err == nil {
		t.Fatal("not logged in")
	}
}
