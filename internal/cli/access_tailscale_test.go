package cli

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/gate"
)

// TestGateKeysScript runs the AuthorizedKeysCommand as sshd would (`%u %t
// %k`): the offered key comes back restricted to the Gate, for the Gate
// user only, and anything odd yields no key.
func TestGateKeysScript(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "gate-keys")
	if err := os.WriteFile(p, []byte(gateKeysScript("yoho-gate", gateTailnetCommand())), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(p, args...)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
		return string(out)
	}
	blob := strings.Fields(ed25519Pub(t))[1]
	got := run("yoho-gate", "ssh-ed25519", blob)
	want := `restrict,command="sudo -n /usr/local/bin/yoho gate --via tailscale" ssh-ed25519 ` + blob + "\n"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if typ, _, _, err := parsePublicKey([]byte(strings.TrimPrefix(got, `restrict,command="sudo -n /usr/local/bin/yoho gate --via tailscale" `))); err != nil || typ != "ssh-ed25519" {
		t.Fatalf("echoed key does not parse: %v", err)
	}
	if got := run("yoho-gate", "sk-ssh-ed25519@openssh.com", blob); !strings.HasPrefix(got, `restrict,command="`) {
		t.Fatalf("sk key: %q", got)
	}
	for _, args := range [][]string{
		{"root", "ssh-ed25519", blob},
		{"yoho-gate", "ssh-ed25519"},
		{"yoho-gate", "ssh-ed25519", blob, "extra"},
		{"yoho-gate", `ssh-ed25519" command="sh`, blob},
		{"yoho-gate", "ssh-ed25519", blob + `" x`},
		{"yoho-gate", "ssh-ed25519", "$(id)"},
		{"yoho-gate", "", blob},
		{},
	} {
		if got := run(args...); got != "" {
			t.Errorf("%q: got %q", args, got)
		}
	}
}

func TestSSHDTailnetConfigRendering(t *testing.T) {
	c := sshdTailnetConfig("yoho-gate")
	for _, want := range []string{
		"Match User yoho-gate Address 100.64.0.0/10,fd7a:115c:a1e0::/48 LocalAddress 100.64.0.0/10,fd7a:115c:a1e0::/48\n",
		"\tForceCommand sudo -n /usr/local/bin/yoho gate --via tailscale\n",
		"\tAuthorizedKeysCommand /usr/local/lib/yoho/gate-keys %u %t %k\n",
		"\tAuthorizedKeysCommandUser nobody\n",
		"\tAuthorizedKeysFile none\n",
		"\tPermitTTY no\n", "\tDisableForwarding yes\n", "\tAllowTcpForwarding no\n", "\tAllowStreamLocalForwarding no\n",
		"\tX11Forwarding no\n", "\tAllowAgentForwarding no\n", "\tPermitTunnel no\n", "\tPermitUserRC no\n",
		"Match User yoho-gate Address *,!100.64.0.0/10,!fd7a:115c:a1e0::/48\n\tDenyUsers yoho-gate\n",
		"Match User yoho-gate LocalAddress *,!100.64.0.0/10,!fd7a:115c:a1e0::/48\n\tDenyUsers yoho-gate\n",
	} {
		if !strings.Contains(c, want) {
			t.Errorf("drop-in lacks %q:\n%s", want, c)
		}
	}
	// No global DenyUsers: every DenyUsers is inside a Match.
	inMatch := false
	for _, l := range strings.Split(c, "\n") {
		inMatch = inMatch || strings.HasPrefix(l, "Match ")
		if strings.Contains(l, "DenyUsers") && !inMatch {
			t.Fatalf("global DenyUsers: %q", l)
		}
	}
	for name, script := range map[string]string{
		"install": sshdInstallScript("yoho-gate", 0), "restore": sshdRestoreScript(), "reload": sshdReloadScript(),
		"allow": sshdAllowScript(), "keys": gateKeysScript("yoho-gate", gateTailnetCommand()), "file": rootFileInstallScript(gateKeysPath, "0755"),
		"doctor": gateDoctorScript("yoho-gate", 2222), "members": allMembersScript("/srv/yoho"), "probe": tailscaleProbeScript,
	} {
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%s: sh -n: %v %s", name, err, out)
		}
	}
	if s := sshdEffectiveScript("yoho-gate", 2222); !strings.Contains(s, "user='yoho-gate',host=yoho-check,addr=100.101.102.103,laddr=100.64.0.1,lport=2222") ||
		!strings.Contains(s, "addr=192.0.2.1,laddr=100.64.0.1") || !strings.Contains(s, "addr=100.101.102.103,laddr=198.51.100.1") || !strings.Contains(s, "user=root,") {
		t.Fatalf("effective script:\n%s", s)
	}
}

// sshdT runs the local sshd -T on config for spec, or skips.
func sshdT(t *testing.T, dir, config, spec string) string {
	t.Helper()
	out, err := exec.Command("/usr/sbin/sshd", "-T", "-f", config, "-C", spec).CombinedOutput()
	if err != nil {
		t.Skipf("sshd -T unavailable here: %v: %s", err, out)
	}
	return string(out)
}

// TestSSHDTailnetConfigEffective checks the drop-in with the real sshd
// when the machine has one: included from a main config, the tailnet
// Match gives the Gate with forwarding off, every other address class is
// denied, other users are untouched, and judgeSSHD agrees.
func TestSSHDTailnetConfigEffective(t *testing.T) {
	if _, err := os.Stat("/usr/sbin/sshd"); err != nil {
		t.Skip("no sshd")
	}
	dir := t.TempDir()
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", filepath.Join(dir, "hostkey")).CombinedOutput(); err != nil {
		t.Skipf("ssh-keygen: %v %s", err, out)
	}
	os.MkdirAll(filepath.Join(dir, "d"), 0o755)
	os.WriteFile(filepath.Join(dir, "d", "yoho-gate.conf"), []byte(sshdTailnetConfig("yoho-gate")), 0o644)
	main := func(extra string) string {
		p := filepath.Join(dir, "main")
		os.WriteFile(p, []byte("HostKey "+filepath.Join(dir, "hostkey")+"\n"+extra+"Include "+filepath.Join(dir, "d", "*.conf")+"\nX11Forwarding yes\nAcceptEnv LANG LC_*\n"), 0o644)
		return p
	}
	secs := func(conf string) map[string]string {
		spec := func(u, addr, laddr string) string {
			return "user=" + u + ",host=yoho-check,addr=" + addr + ",laddr=" + laddr + ",lport=22"
		}
		return map[string]string{
			"version":     "OpenSSH_9.6p1",
			"tailnet":     sshdT(t, dir, conf, spec("yoho-gate", checkTailnetPeer, checkTailnetLocal)),
			"public":      sshdT(t, dir, conf, spec("yoho-gate", checkPublicPeer, checkTailnetLocal)),
			"publiclocal": sshdT(t, dir, conf, spec("yoho-gate", checkTailnetPeer, checkPublicLocal)),
			"other":       sshdT(t, dir, conf, spec("root", checkTailnetPeer, checkTailnetLocal)),
		}
	}
	good := secs(main(""))
	if bad := judgeSSHD("yoho-gate", 0, good); len(bad) != 0 {
		t.Fatalf("judge: %v\n%s", bad, good["tailnet"])
	}
	v6 := sshdSettings(sshdT(t, dir, main(""), "user=yoho-gate,host=x,addr=fd7a:115c:a1e0::5,laddr=fd7a:115c:a1e0::7,lport=22"))
	if strings.Join(v6["forcecommand"], "") != gateTailnetCommand() || sshdDenies(v6, "yoho-gate") {
		t.Fatalf("IPv6 tailnet: %v", v6)
	}
	if x := sshdSettings(good["other"]); strings.Join(x["x11forwarding"], "") != "yes" {
		t.Fatalf("Match leaked into the main config: %v", x["x11forwarding"])
	}
	// A global DenyUsers beats the tailnet Match; AcceptEnv * lets clients
	// set SSH_CONNECTION. judgeSSHD catches both.
	bad := judgeSSHD("yoho-gate", 0, secs(main("DenyUsers yoho-gate\nAcceptEnv *\n")))
	if j := strings.Join(bad, "\n"); !strings.Contains(j, "sshd denies yoho-gate") || !strings.Contains(j, "AcceptEnv * lets a client set SSH_CONNECTION") {
		t.Fatalf("judge missed: %v", bad)
	}
}

func TestJudgeSSHD(t *testing.T) {
	tailnet := "forcecommand " + gateTailnetCommand() + "\nauthorizedkeyscommand " + gateKeysPath + " %u %t %k\nauthorizedkeyscommanduser nobody\nauthorizedkeysfile none\n" +
		"authenticationmethods publickey\npermittty no\ndisableforwarding yes\nallowtcpforwarding no\nallowstreamlocalforwarding no\nx11forwarding no\n" +
		"allowagentforwarding no\npermittunnel no\npermituserrc no\nacceptenv LANG\nacceptenv LC_*\nport 22\n"
	ok := map[string]string{"version": "OpenSSH_8.9p1 Ubuntu", "tailnet": tailnet, "public": "denyusers yoho-gate", "publiclocal": "DenyUsers yoho-gate", "other": "forcecommand none"}
	if bad := judgeSSHD("yoho-gate", 0, ok); len(bad) != 0 {
		t.Fatalf("ok: %v", bad)
	}
	cp := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range ok {
			m[a] = b
		}
		m[k] = v
		return m
	}
	for name, c := range map[string]struct {
		secs map[string]string
		port int
		want string
	}{
		"old":       {cp("version", "OpenSSH_7.2p2"), 0, "too old"},
		"forward":   {cp("tailnet", strings.Replace(tailnet, "allowagentforwarding no", "allowagentforwarding yes", 1)), 0, "allowagentforwarding"},
		"no match":  {cp("tailnet", "forcecommand none\nx11forwarding yes\n"), 0, "forcecommand"},
		"public":    {cp("public", "denyusers root"), 0, "peers outside the tailnet"},
		"local":     {cp("publiclocal", ""), 0, "non-tailnet local addresses"},
		"leak":      {cp("other", "forcecommand "+gateTailnetCommand()), 0, "applies to other users"},
		"acceptenv": {cp("tailnet", tailnet+"acceptenv SSH_*\n"), 0, "SSH_*"},
		"port":      {ok, 2222, "does not listen on port 2222"},
		"empty":     {cp("tailnet", ""), 0, "printed nothing"},
	} {
		if j := strings.Join(judgeSSHD("yoho-gate", c.port, c.secs), "\n"); !strings.Contains(j, c.want) {
			t.Errorf("%s: want %q in %q", name, c.want, j)
		}
	}
	if bad := judgeSSHD("yoho-gate", 2222, cp("tailnet", tailnet+"port 2222\n")); len(bad) != 0 {
		t.Fatalf("port 2222: %v", bad)
	}
	if bad := judgeSSHD("yoho-gate", 2222, cp("tailnet", tailnet+"listenaddress 100.64.0.7:2222\n")); len(bad) != 0 {
		t.Fatalf("listenaddress 2222: %v", bad)
	}
	for in, want := range map[string][2]int{"OpenSSH_10.5p1, LibreSSL": {10, 5}, "OpenSSH_7.4p1 Debian": {7, 4}} {
		if a, b, ok := openSSHVersion(in); !ok || a != want[0] || b != want[1] {
			t.Errorf("%s: %d.%d %v", in, a, b, ok)
		}
	}
}

func TestPickGateNetwork(t *testing.T) {
	running, err := parseTailscaleStatus([]byte(`{"BackendState":"Running","Self":{"DNSName":"web-1.tail1234.ts.net.","TailscaleIPs":["100.64.0.7"],"Tags":["tag:yoho-server"]}}`), []byte(`{"RunSSH":false}`))
	if err != nil || !running.LoggedIn() || running.RunSSH || running.Address() != "web-1.tail1234.ts.net" || running.serverTag() != "tag:yoho-server" {
		t.Fatalf("running: %+v %v", running, err)
	}
	hijacked, _ := parseTailscaleStatus([]byte(`{"BackendState":"Running","Self":{}}`), []byte(`{"ControlURL":"x","RunSSH":true}`))
	stopped, _ := parseTailscaleStatus([]byte(`{"BackendState":"NeedsLogin"}`), nil)
	none, _ := parseTailscaleStatus([]byte("  \n"), []byte(""))
	if !hijacked.RunSSH || stopped.LoggedIn() || none != nil || none.serverTag() != "tag:yoho-server" {
		t.Fatalf("hijacked %+v stopped %+v none %+v", hijacked, stopped, none)
	}
	if _, err := parseTailscaleStatus([]byte("{}"), []byte("nope")); err == nil {
		t.Fatal("bad prefs: want error")
	}
	pub, ts := &GateConfig{Root: "/srv/yoho"}, &GateConfig{Network: "tailscale"}
	cases := []struct {
		name       string
		flag, conf string
		recorded   *GateConfig
		st         *tailscaleSelf
		port       int
		want       string
		sw, err    bool
	}{
		{"first install on a tailnet", "", "", nil, running, 0, "tailscale", false, false},
		{"first install, Tailscale SSH on", "", "", nil, hijacked, 0, "public", false, false},
		{"first install, not logged in", "", "", nil, stopped, 0, "public", false, false},
		{"first install, no tailscale", "", "", nil, nil, 0, "public", false, false},
		{"existing public Gate keeps public", "", "", pub, running, 0, "public", false, false},
		{"existing tailnet Gate keeps tailscale", "", "", ts, running, 0, "tailscale", false, false},
		{"existing tailnet Gate, Tailscale SSH now on", "", "", ts, hijacked, 0, "", false, true},
		{"explicit switch to tailscale", "tailscale", "", pub, running, 0, "tailscale", true, false},
		{"gate_network switches", "", "tailscale", pub, running, 0, "tailscale", true, false},
		{"flag beats gate_network", "public", "tailscale", ts, running, 0, "public", true, false},
		{"explicit tailscale, not logged in", "tailscale", "", nil, stopped, 0, "", false, true},
		{"explicit tailscale, Tailscale SSH on", "tailscale", "", nil, hijacked, 0, "", false, true},
		{"explicit tailscale, Tailscale SSH on, other port", "tailscale", "", nil, hijacked, 2222, "tailscale", false, false},
		{"explicit tailscale, port 22 given", "tailscale", "", nil, hijacked, 22, "", false, true},
		{"unknown", "wireguard", "", nil, running, 0, "", false, true},
	}
	for _, c := range cases {
		got, err := pickGateNetwork(c.flag, c.conf, c.recorded, c.st, c.port)
		if (err != nil) != c.err || err == nil && (got.Network != c.want || got.Switch != c.sw || got.Why == "") {
			t.Errorf("%s: got %+v %v", c.name, got, err)
		}
		var he *hintError
		if err != nil && !errors.As(err, &he) {
			t.Errorf("%s: no hint: %v", c.name, err)
		}
	}
	if _, err := pickGateNetwork("tailscale", "", nil, hijacked, 0); err == nil || !strings.Contains(err.(*hintError).hint, "tailscale set --ssh=false") {
		t.Fatalf("hijack hint: %v", err)
	}
}

func TestStrandedMembers(t *testing.T) {
	out := "@@/srv/yoho/apps/shop/production/access/members.yml\n" +
		"members:\n  alice: {verbs: [deploy], tailscale: alice@example.com}\n  bob: {verbs: [ps]}\n  ci: {verbs: [deploy], tailscale_tag: tag:yoho-ci}\n\n" +
		"@@/srv/yoho/apps/blog/staging/access/members.yml\nmembers:\n  carol: {verbs: [logs]}\n\n" +
		"@@/srv/yoho/apps/bad/x/access/members.yml\nmembers: [\n"
	m := parseAllMembers(out)
	if len(m) != 2 || m["shop/production"] == nil || m["blog/staging"] == nil {
		t.Fatalf("parsed %v", m)
	}
	keyed := map[string]bool{"bob": true, "alice": true}
	if got := strings.Join(strandedMembers(gate.NetworkTailscale, m, keyed), ", "); got != "blog/staging: carol, shop/production: bob" {
		t.Fatalf("to tailscale: %s", got)
	}
	if got := strings.Join(strandedMembers(gate.NetworkPublic, m, keyed), ", "); got != "blog/staging: carol, shop/production: ci" {
		t.Fatalf("to public: %s", got)
	}
}

func TestTailscaleACLSnippetAndMessage(t *testing.T) {
	var policy map[string][]map[string]any
	if err := json.Unmarshal([]byte("{"+tailscaleACLSnippet("tag:srv", 0)+"}"), &policy); err != nil {
		t.Fatal(err)
	}
	g := policy["grants"][0]
	if fmt.Sprint(g["dst"]) != "[tag:srv]" || fmt.Sprint(g["ip"]) != "[tcp:22]" {
		t.Fatalf("grant %+v", g)
	}
	if !strings.Contains(tailscaleACLSnippet("tag:srv", 2222), `"tcp:2222"`) {
		t.Fatal("port")
	}
	msg := tailnetInstallMessage("primary", &tailscaleSelf{BackendState: "Running", DNSName: "web-1.ts.net."}, 2222)
	for _, want := range []string{`"ip": ["tcp:2222"]`, `"dst": ["tag:yoho-server"]`, "--advertise-tags=tag:yoho-server", "gate_address: web-1.ts.net:2222", "--tailscale alice@example.com", "any SSH key works"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, `"users"`) || strings.Contains(msg, `"ssh"`) {
		t.Errorf("message still names an ssh rule:\n%s", msg)
	}
}

func TestTailnetIdentity(t *testing.T) {
	home, cfg := t.TempDir(), t.TempDir()
	made := 0
	keygen := func(p string) error { made++; return os.WriteFile(p, []byte("key"), 0o600) }
	if p, err := tailnetIdentity(home, cfg, true, keygen); err != nil || p != "" || made != 0 {
		t.Fatalf("agent: %q %v", p, err)
	}
	p, err := tailnetIdentity(home, cfg, false, keygen)
	if err != nil || p != filepath.Join(cfg, "yoho", tailnetKeyName) || made != 1 {
		t.Fatalf("no key: %q %v %d", p, err, made)
	}
	if p2, _ := tailnetIdentity(home, cfg, false, keygen); p2 != p || made != 1 {
		t.Fatalf("reuse: %q %d", p2, made)
	}
	os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519"), []byte("k"), 0o600)
	if p, err := tailnetIdentity(home, cfg, false, keygen); err != nil || p != "" {
		t.Fatalf("default key: %q %v", p, err)
	}
	if _, err := tailnetIdentity(t.TempDir(), cfg+"/x", false, func(string) error { return errors.New("no ssh-keygen") }); err == nil {
		t.Fatal("keygen failure: want error")
	}
}

func TestGateDoctorFindings(t *testing.T) {
	keysSum := fmt.Sprintf("%x", sha256.Sum256([]byte(gateKeysScript("yoho-gate", gateTailnetCommand()))))
	tailnet := "forcecommand " + gateTailnetCommand() + "\nauthorizedkeyscommand " + gateKeysPath + " %u %t %k\nauthorizedkeyscommanduser nobody\nauthorizedkeysfile none\n" +
		"authenticationmethods publickey\npermittty no\ndisableforwarding yes\nallowtcpforwarding no\nallowstreamlocalforwarding no\nx11forwarding no\n" +
		"allowagentforwarding no\npermittunnel no\npermituserrc no\n"
	healthy := "@@gate.json\n{\"root\":\"/srv/yoho\",\"network\":\"tailscale\"}\n@@keys\n0 755\n0 755\n" + keysSum + "\n" +
		"@@status\n{\"BackendState\":\"Running\",\"Self\":{\"DNSName\":\"web-1.ts.net.\"}}\n@@prefs\n{\"RunSSH\":false}\n" +
		"@@sshd\nok\n@@version\nOpenSSH_9.6p1\n@@tailnet\n" + tailnet + "@@public\ndenyusers yoho-gate\n@@publiclocal\ndenyusers yoho-gate\n@@other\nforcecommand none\n"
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
	m := sev(fs)
	if m["tailnet Gate: OpenSSH serves yoho-gate only to tailnet peers, with forwarding off"] != severityInfo || m["tailnet Gate: tailscale is logged in as web-1.ts.net"] != severityInfo {
		t.Fatalf("healthy findings: %+v", m)
	}
	broken := strings.NewReplacer(
		"{\"RunSSH\":false}", "{\"RunSSH\":true}",
		"@@keys\n0 755\n0 755\n", "@@keys\n1000 777\n0 755\n",
		"@@public\ndenyusers yoho-gate", "@@public\n",
		"x11forwarding no", "x11forwarding yes",
	).Replace(healthy)
	m = sev(gateDoctorFindings("primary", "yoho-gate", broken))
	for _, want := range []string{
		"tailnet Gate: Tailscale SSH is on, so tailscaled answers tailnet port 22 and OpenSSH never sees Members",
		"tailnet Gate: " + gateKeysPath + " and its directory must be owned by root and not writable by group or others (uid 1000 mode 777, directory uid 0 mode 755); sshd refuses it otherwise",
		"tailnet Gate: sshd does not deny yoho-gate to peers outside the tailnet",
		`tailnet Gate: tailnet peers: x11forwarding is "yes", want "no"`,
	} {
		if m[want] != severityError {
			t.Errorf("broken: missing error %q in %+v", want, m)
		}
	}
	// Tailscale SSH on with a separate Gate port is fine.
	other := strings.NewReplacer("{\"RunSSH\":false}", "{\"RunSSH\":true}", "\"network\":\"tailscale\"", "\"network\":\"tailscale\",\"port\":2222", "permituserrc no\n", "permituserrc no\nport 22\nport 2222\n").Replace(healthy)
	for msg, s := range sev(gateDoctorFindings("primary", "yoho-gate", other)) {
		if s != severityInfo {
			t.Errorf("port 2222: %s %s", s, msg)
		}
	}
	stale := strings.NewReplacer(keysSum, "0000", "@@status\n{\"BackendState\":\"Running\",\"Self\":{\"DNSName\":\"web-1.ts.net.\"}}\n", "@@status\n", "@@sshd\nok\n", "@@sshd\nnoroot\n").Replace(healthy)
	m = sev(gateDoctorFindings("primary", "yoho-gate", stale))
	if m["tailnet Gate: "+gateKeysPath+" differs from this yoho version's"] != severityWarning ||
		m["tailnet Gate: tailscale is not installed or tailscaled is not running, so the Gate refuses every Member"] != severityError ||
		m["tailnet Gate: cannot check sshd's effective configuration without root"] != severityWarning {
		t.Fatalf("stale: %+v", m)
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
		{config.Destination{Servers: []string{"primary"}, GateNetwork: "tailscale"}, "yoho-gate@203.0.113.10:2222"},
		{config.Destination{Servers: []string{"primary"}, GateNetwork: "tailscale", GateAddress: "web-1.tail1234.ts.net"}, "yoho-gate@web-1.tail1234.ts.net"},
		{config.Destination{Servers: []string{"primary"}, GateUser: "team", GateAddress: "gate.example.com:22"}, "team@gate.example.com:22"},
		{config.Destination{Servers: []string{"v6"}, GateNetwork: "tailscale"}, "yoho-gate@[2001:db8::1]:2222"},
	} {
		a := &app{cfg: cfg, dest: c.dest}
		if got, err := a.gateTarget(); err != nil || got != c.want {
			t.Errorf("%+v: got %q %v", c.dest, got, err)
		}
	}
}
