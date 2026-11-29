package cli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/remote"
)

// TestGateShellScript runs the Gate shell with a fake sudo: whatever
// command Tailscale SSH passes (-c ..., -l), it runs only `sudo -n BINARY
// gate --via tailscale`, with stdin passed through.
func TestGateShellScript(t *testing.T) {
	dir := t.TempDir()
	argsFile, stdinFile := filepath.Join(dir, "args"), filepath.Join(dir, "stdin")
	fakeSudo := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + remote.Quote(argsFile) + "\n/bin/cat > " + remote.Quote(stdinFile) + "\necho \"SSH_CONNECTION=$SSH_CONNECTION\"\n"
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(fakeSudo), 0o755); err != nil {
		t.Fatal(err)
	}
	shell := filepath.Join(dir, "gate-shell")
	if err := os.WriteFile(shell, []byte(gateShellScript(dir, "/usr/local/bin/yoho")), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-c", "yoho-gate deploy; rm -rf /"},
		{"-c", "sh -i"},
		{"-l"},
		{},
	} {
		os.Remove(argsFile)
		cmd := exec.Command(shell, args...)
		cmd.Env = []string{"PATH=/nonexistent", "SSH_CONNECTION=100.64.1.1 5 100.64.0.1 22"}
		req := `{"protocol":1,"app":"shop","destination":"production","verb":"hello"}` + "\n"
		cmd.Stdin = strings.NewReader(req)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
		got, _ := os.ReadFile(argsFile)
		if string(got) != "-n\n/usr/local/bin/yoho\ngate\n--via\ntailscale\n" {
			t.Errorf("%v: sudo args %q", args, got)
		}
		in, _ := os.ReadFile(stdinFile)
		if string(in) != req {
			t.Errorf("%v: stdin %q", args, in)
		}
		if !strings.Contains(string(out), "SSH_CONNECTION=100.64.1.1 5 100.64.0.1 22") {
			t.Errorf("%v: environment not passed: %s", args, out)
		}
	}
	if s := gateShellScript(remote.SafePath, GateBinary); !strings.HasPrefix(s, "#!/bin/sh\n") || !strings.Contains(s, "exec sudo -n '/usr/local/bin/yoho' gate --via tailscale\n") || strings.Contains(s, "$@") || strings.Contains(s, "$*") {
		t.Fatalf("gate shell:\n%s", s)
	}
}

func TestSSHDConfigRendering(t *testing.T) {
	if got := sshdDenyConfig("yoho-gate"); !strings.HasSuffix(got, "\nDenyUsers yoho-gate\n") {
		t.Fatalf("drop-in %q", got)
	}
	s := sshdDenyScript("team-gate")
	for _, want := range []string{
		"set -eu\n",
		"f='/etc/ssh/sshd_config.d/yoho-gate.conf'",
		"if ! sshd -t; then rm -f \"$f\"",
		"sshd -T -C user='team-gate',host=yoho-check,addr=192.0.2.1",
		"grep -qx 'team-gate'",
		"echo noinclude",
		"systemctl reload ssh",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("deny script lacks %q:\n%s", want, s)
		}
	}
	if a := sshdAllowScript(); !strings.Contains(a, "rm -f \"$f\"") || !strings.Contains(a, "echo none") {
		t.Fatalf("allow script:\n%s", a)
	}
	// The scripts are valid POSIX sh.
	for name, script := range map[string]string{"deny": s, "allow": sshdAllowScript(), "shell": gateShellInstallScript(), "doctor": gateDoctorScript("yoho-gate")} {
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%s: sh -n: %v %s", name, err, out)
		}
	}
}

func TestParseTailscaleStatusAndPickNetwork(t *testing.T) {
	running, err := parseTailscaleStatus([]byte(`{"Version":"1.80.0","BackendState":"Running","Self":{"DNSName":"web-1.tail1234.ts.net.","TailscaleIPs":["100.64.0.7","fd7a:115c:a1e0::7"],"Tags":["tag:yoho-server"]}}`))
	if err != nil || !running.LoggedIn() || running.Address() != "web-1.tail1234.ts.net" || running.serverTag() != "tag:yoho-server" {
		t.Fatalf("running: %+v %v", running, err)
	}
	stopped, _ := parseTailscaleStatus([]byte(`{"BackendState":"NeedsLogin","Self":{"TailscaleIPs":[]}}`))
	none, _ := parseTailscaleStatus([]byte("  \n"))
	if stopped.LoggedIn() || none != nil || none.LoggedIn() || none.serverTag() != "tag:yoho-server" {
		t.Fatalf("stopped %+v none %+v", stopped, none)
	}
	if _, err := parseTailscaleStatus([]byte("not json")); err == nil {
		t.Fatal("want error")
	}
	cases := []struct {
		flag, conf string
		st         *tailscaleSelf
		want       string
		err        bool
	}{
		{"", "", running, gate.NetworkTailscale, false},
		{"", "", stopped, gate.NetworkPublic, false},
		{"", "", nil, gate.NetworkPublic, false},
		{"", "public", running, gate.NetworkPublic, false},
		{"public", "tailscale", running, gate.NetworkPublic, false},
		{"tailscale", "", running, gate.NetworkTailscale, false},
		{"", "tailscale", running, gate.NetworkTailscale, false},
		{"tailscale", "", stopped, "", true},
		{"", "tailscale", nil, "", true},
		{"wireguard", "", running, "", true},
	}
	for _, c := range cases {
		got, why, err := pickGateNetwork(c.flag, c.conf, c.st)
		if (err != nil) != c.err || got != c.want || (err == nil && why == "") {
			t.Errorf("flag %q conf %q state %+v: got %q (%s) %v", c.flag, c.conf, c.st, got, why, err)
		}
	}
}

func TestTailscaleACLSnippetAndMessage(t *testing.T) {
	var policy map[string][]map[string]any
	if err := json.Unmarshal([]byte("{"+tailscaleACLSnippet("yoho-gate", "tag:srv")+"}"), &policy); err != nil {
		t.Fatal(err)
	}
	rule := policy["ssh"][0]
	if rule["action"] != "accept" || fmt.Sprint(rule["users"]) != "[yoho-gate]" || fmt.Sprint(rule["dst"]) != "[tag:srv]" {
		t.Fatalf("rule %+v", rule)
	}
	msg := tailnetInstallMessage("primary", "yoho-gate", &tailscaleSelf{BackendState: "Running", DNSName: "web-1.ts.net."})
	for _, want := range []string{`"users": ["yoho-gate"]`, `"dst": ["tag:yoho-server"]`, "--advertise-tags=tag:yoho-server", "gate_address: web-1.ts.net", "--tailscale alice@example.com"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
}

func TestLoadGateConfigNetwork(t *testing.T) {
	p := filepath.Join(t.TempDir(), "gate.json")
	if c, err := loadGateConfig(p); err != nil || c.Network != gate.NetworkPublic {
		t.Fatalf("missing: %+v %v", c, err)
	}
	for in, want := range map[string]string{
		`{"root":"/srv/yoho"}`:                          gate.NetworkPublic,
		`{"root":"/srv/yoho","network":"public"}`:       gate.NetworkPublic,
		`{"root":"/srv/yoho","network":"tailscale"}`:    gate.NetworkTailscale,
		`{"root":"/srv/yoho","network":"wireguard"}`:    "",
		`{"root":"/srv/yoho","network":"tailscale "}`:   "",
		`{"root":"/srv/../yoho","network":"tailscale"}`: "",
	} {
		os.WriteFile(p, []byte(in), 0o644)
		c, err := loadGateConfig(p)
		if want == "" {
			if err == nil {
				t.Errorf("%s: want error", in)
			}
			continue
		}
		if err != nil || c.Network != want || c.Root != "/srv/yoho" {
			t.Errorf("%s: %+v %v", in, c, err)
		}
	}
}

func TestSelectorConflict(t *testing.T) {
	m := &gate.Members{Members: map[string]gate.Member{
		"alice": {Verbs: []string{"deploy"}, Tailscale: "alice@example.com"},
		"ci":    {Verbs: []string{"deploy"}, TailscaleTag: "tag:yoho-ci"},
	}}
	if err := selectorConflict(m, "alice", gate.Member{Tailscale: "alice@example.com"}); err != nil {
		t.Fatalf("same Member: %v", err)
	}
	if err := selectorConflict(m, "bob", gate.Member{Tailscale: "ALICE@example.com"}); err == nil || !strings.Contains(err.Error(), "alice already has") {
		t.Fatalf("login: %v", err)
	}
	if err := selectorConflict(m, "ci2", gate.Member{TailscaleTag: "tag:yoho-ci"}); err == nil {
		t.Fatal("tag: want conflict")
	}
	if err := selectorConflict(m, "bob", gate.Member{Tailscale: "bob@example.com", TailscaleTag: "tag:bob"}); err != nil {
		t.Fatal(err)
	}
}

func TestGateTarget(t *testing.T) {
	cfg := &config.Config{Servers: map[string]config.Server{"primary": {SSH: "deb@203.0.113.10:2222"}, "v6": {SSH: "deb@[2001:db8::1]:2222"}}}
	for _, c := range []struct {
		dest config.Destination
		want string
	}{
		{config.Destination{Servers: []string{"primary"}}, "yoho-gate@203.0.113.10:2222"},
		{config.Destination{Servers: []string{"primary"}, GateNetwork: "tailscale"}, "yoho-gate@203.0.113.10"},
		{config.Destination{Servers: []string{"primary"}, GateNetwork: "tailscale", GateAddress: "web-1.tail1234.ts.net"}, "yoho-gate@web-1.tail1234.ts.net"},
		{config.Destination{Servers: []string{"primary"}, GateUser: "team", GateAddress: "gate.example.com:22"}, "team@gate.example.com:22"},
		{config.Destination{Servers: []string{"v6"}, GateNetwork: "tailscale"}, "yoho-gate@[2001:db8::1]"},
	} {
		a := &app{cfg: cfg, dest: c.dest}
		if got, err := a.gateTarget(); err != nil || got != c.want {
			t.Errorf("%+v: got %q %v", c.dest, got, err)
		}
	}
}

func TestGateDoctorFindings(t *testing.T) {
	shellSum := fmt.Sprintf("%x", sha256.Sum256([]byte(gateShellScript(remote.SafePath, GateBinary))))
	healthy := "@@gate.json\n{\"root\":\"/srv/yoho\",\"network\":\"tailscale\"}\n@@shell\n" + gateShellPath + "\n@@gate-shell\n0 755\n" + shellSum + "\n" +
		"@@tailscale\n{\"BackendState\":\"Running\",\"Self\":{\"DNSName\":\"web-1.ts.net.\"}}\n@@sshd\ndenyusers yoho-gate\n"
	sev := func(fs []doctorFinding) map[string]string {
		m := map[string]string{}
		for _, f := range fs {
			m[f.Message] = f.Severity
		}
		return m
	}
	if fs := gateDoctorFindings("primary", "yoho-gate", "@@absent\n"); len(fs) != 0 {
		t.Fatalf("absent: %+v", fs)
	}
	if fs := gateDoctorFindings("primary", "yoho-gate", ""); len(fs) != 0 {
		t.Fatalf("empty: %+v", fs)
	}
	if fs := gateDoctorFindings("primary", "yoho-gate", "@@gate.json\n{\"root\":\"/srv/yoho\"}\n"); len(fs) != 1 || fs[0].Severity != severityInfo || !strings.Contains(fs[0].Message, "public") {
		t.Fatalf("public: %+v", fs)
	}
	fs := gateDoctorFindings("primary", "yoho-gate", healthy)
	for msg, s := range sev(fs) {
		if s != severityInfo {
			t.Errorf("healthy: %s %s", s, msg)
		}
	}
	if m := sev(fs); m["tailnet Gate: OpenSSH refuses yoho-gate"] != severityInfo || m["tailnet Gate: tailscale is logged in as web-1.ts.net"] != severityInfo {
		t.Fatalf("healthy findings: %+v", fs)
	}
	broken := "@@gate.json\n{\"network\":\"tailscale\"}\n@@shell\n/bin/sh\n@@gate-shell\n1000 777\nabc\n" +
		"@@tailscale\n{\"BackendState\":\"Stopped\"}\n@@sshd\nnone\n"
	m := sev(gateDoctorFindings("primary", "yoho-gate", broken))
	for _, want := range []string{
		"tailnet Gate: tailscale is Stopped, so the Gate refuses every Member",
		"tailnet Gate: the login shell of yoho-gate is /bin/sh, not " + gateShellPath,
		"tailnet Gate: " + gateShellPath + " must be owned by root and not writable by group or others (uid 1000, mode 777)",
		"tailnet Gate: OpenSSH still accepts yoho-gate, so restricted keys bypass the tailnet",
	} {
		if m[want] != severityError {
			t.Errorf("broken: missing error %q in %+v", want, m)
		}
	}
	stale := strings.Replace(healthy, shellSum, "0000", 1)
	stale = strings.Replace(stale, "@@tailscale\n{\"BackendState\":\"Running\",\"Self\":{\"DNSName\":\"web-1.ts.net.\"}}\n", "@@tailscale\n", 1)
	stale = strings.Replace(stale, "denyusers yoho-gate", "noroot", 1)
	m = sev(gateDoctorFindings("primary", "yoho-gate", stale))
	if m["tailnet Gate: "+gateShellPath+" differs from this yoho version's"] != severityWarning ||
		m["tailnet Gate: tailscale is not installed or tailscaled is not running, so the Gate refuses every Member"] != severityError ||
		m["tailnet Gate: cannot check that OpenSSH refuses yoho-gate without root"] != severityWarning {
		t.Fatalf("stale: %+v", m)
	}
	if !denyUsersHas("DenyUsers root\ndenyusers bob yoho-gate", "yoho-gate") || denyUsersHas("denyusers yoho-gate-2", "yoho-gate") {
		t.Fatal("denyUsersHas")
	}
}
