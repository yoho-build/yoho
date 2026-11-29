package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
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
	a = tsnetApp(config.Destination{GateTsnetHostname: "edge-gate"})
	if c, _ = a.tsnetGateConfig(def, rec); c.Hostname != "edge-gate" {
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
		"systemctl":  "#!/bin/sh\necho \"systemctl $*\" >> " + remote.Quote(log) + "\nexit 0\n",
		"journalctl": "#!/bin/sh\nexit 0\n",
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
	if out, _ := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, state, false), ""); strings.TrimSpace(out) != "none" {
		t.Fatalf("remove nothing: %s", out)
	}
	os.WriteFile(unit, []byte(tsnetUnitFile()), 0o644)
	os.WriteFile(key, []byte(secret), 0o600)
	os.MkdirAll(state, 0o700)
	os.Remove(log)
	out, err = runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, state, false), "")
	if err != nil || strings.TrimSpace(out) != "removed" {
		t.Fatalf("remove: %v %s", err, out)
	}
	if _, err := os.Stat(unit); err == nil {
		t.Fatal("unit kept")
	}
	if _, err := os.Stat(key); err == nil {
		t.Fatal("key kept")
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatal("state removed without purge")
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "systemctl disable --now yoho-gate-tsnet.service") || !strings.Contains(string(b), "daemon-reload") {
		t.Fatalf("calls: %s", b)
	}
	if out, _ := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, state, false), ""); strings.TrimSpace(out) != "none" {
		t.Fatalf("remove again: %s", out)
	}
	if out, _ := runScript(t, bin, tsnetRemoveScriptAt(gate.TsnetUnit, unit, key, state, true), ""); strings.TrimSpace(out) != "removed" {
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
	for _, k := range []string{"statedir", "unit", "authkey", "url", "root", "now"} {
		v, ok := extra[k]
		if !ok {
			switch k {
			case "statedir":
				v = "0 700"
			case "unit":
				v = fmt.Sprintf("%x", sha256Sum(tsnetUnitFile()))
			case "root":
				v = "0"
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
	h := &tsnetFakeHost{probes: []string{
		probeOutput("active", stale, nil),
		probeOutput("activating", nil, nil),
		probeOutput("active", waiting, nil),
		probeOutput("active", waiting, nil),
		probeOutput("active", waiting, nil),
		probeOutput("active", up, nil),
	}}
	var buf bytes.Buffer
	a := tsnetApp(config.Destination{})
	a.ui = ui.New(&buf, ui.Human, false)
	conf := &TsnetGateConfig{Hostname: "yoho-gate-web-1", Tag: "tag:yoho-gate"}
	st, err := a.waitTsnetNode(context.Background(), h, conf, time.Minute, 42)
	if err != nil || st.PID != 43 || !st.Running() {
		t.Fatalf("%+v %v\n%s", st, err, buf.String())
	}
	if n := strings.Count(buf.String(), "https://login.tailscale.com/a/xyz"); n != 1 {
		t.Fatalf("URL printed %d times:\n%s", n, buf.String())
	}
	// A failed unit fails the wait with the hint to its journal.
	h = &tsnetFakeHost{probes: []string{probeOutput("failed", nil, nil)}}
	if _, err := a.waitTsnetNode(context.Background(), h, conf, time.Minute, 0); err == nil {
		t.Fatal("failed unit: want error")
	}
	// A timeout names the state.
	h = &tsnetFakeHost{probes: []string{probeOutput("active", waiting, nil)}}
	if _, err := a.waitTsnetNode(context.Background(), h, conf, 10*time.Millisecond, 0); err == nil || !strings.Contains(err.Error(), "NeedsLogin") {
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
