package cli

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/remote"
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
		"\tAuthorizedKeysCommand /etc/yoho/gate-keys %u %t %k\n",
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
	if !strings.HasSuffix(c, "\nMatch all\n") {
		t.Errorf("drop-in does not end with Match all:\n%s", c)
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
		"install": sshdInstallScript("yoho-gate", "100.64.0.7"), "restore": sshdRestoreScript(), "reload": sshdReloadScript(),
		"allow": sshdAllowScript(true), "keys": gateKeysScript("yoho-gate", gateTailnetCommand()), "file": rootFileInstallScript(gateKeysPath, "0755"),
		"doctor": gateDoctorScript("yoho-gate"), "members": allMembersScript("/srv/yoho"), "probe": tailscaleProbeScript,
		"ancestors": ancestorsScript(gateKeysPath), "config": gateConfigScript("yoho-gate"),
	} {
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%s: sh -n: %v %s", name, err, out)
		}
	}
	if s := sshdEffectiveScript("yoho-gate", doctorLaddr); !strings.Contains(s, "user='yoho-gate',host=yoho-check,addr=100.101.102.103,laddr=$laddr,lport=22") ||
		!strings.Contains(s, "addr=192.0.2.1,laddr=$laddr") || !strings.Contains(s, "id -Gn 'yoho-gate'") || !strings.Contains(s, "addr=100.101.102.103,laddr=198.51.100.1") || !strings.Contains(s, "user=root,") {
		t.Fatalf("effective script:\n%s", s)
	}
	if s := sshdInstallScript("yoho-gate", "100.64.0.7"); strings.Index(s, "@@baseline") > strings.Index(s, "mv -f \"$t\" \"$f\"") {
		t.Fatal("baseline must be taken before the new drop-in is in place")
	}
}

// sshdT runs the local sshd -T on config for spec, or skips.
func sshdT(t *testing.T, config, spec string) string {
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
// denied, other users are untouched (compared with a baseline without the
// drop-in), and judgeSSHD agrees.
func TestSSHDTailnetConfigEffective(t *testing.T) {
	if _, err := os.Stat("/usr/sbin/sshd"); err != nil {
		t.Skip("no sshd")
	}
	dir := t.TempDir()
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", filepath.Join(dir, "hostkey")).CombinedOutput(); err != nil {
		t.Skipf("ssh-keygen: %v %s", err, out)
	}
	os.MkdirAll(filepath.Join(dir, "d"), 0o755)
	main := func(extra string) string {
		p := filepath.Join(dir, "main")
		os.WriteFile(p, []byte("HostKey "+filepath.Join(dir, "hostkey")+"\n"+extra+"Include "+filepath.Join(dir, "d", "*.conf")+
			"\nX11Forwarding yes\nPasswordAuthentication no\nAcceptEnv LANG LC_*\nSubsystem sftp /usr/libexec/sftp-server\n"), 0o644)
		return p
	}
	spec := func(u, addr, laddr string) string {
		return "user=" + u + ",host=yoho-check,addr=" + addr + ",laddr=" + laddr + ",lport=22"
	}
	baseline := sshdT(t, main(""), spec("root", checkTailnetPeer, checkTailnetLocal))
	os.WriteFile(filepath.Join(dir, "d", "yoho-gate.conf"), []byte(sshdTailnetConfig("yoho-gate")), 0o644)
	secs := func(conf string) map[string]string {
		return map[string]string{
			"version":     "OpenSSH_9.6p1",
			"baseline":    baseline,
			"tailnet":     sshdT(t, conf, spec("yoho-gate", checkTailnetPeer, checkTailnetLocal)),
			"public":      sshdT(t, conf, spec("yoho-gate", checkPublicPeer, checkTailnetLocal)),
			"publiclocal": sshdT(t, conf, spec("yoho-gate", checkTailnetPeer, checkPublicLocal)),
			"other":       sshdT(t, conf, spec("root", checkTailnetPeer, checkTailnetLocal)),
		}
	}
	good := secs(main(""))
	if bad := judgeSSHD("yoho-gate", nil, good); len(bad) != 0 {
		t.Fatalf("judge: %v\n%s", bad, good["tailnet"])
	}
	v6 := sshdSettings(sshdT(t, main(""), "user=yoho-gate,host=x,addr=fd7a:115c:a1e0::5,laddr=fd7a:115c:a1e0::7,lport=22"))
	if strings.Join(v6["forcecommand"], "") != gateTailnetCommand() || sshdDenies(v6, "yoho-gate") {
		t.Fatalf("IPv6 tailnet: %v", v6)
	}
	if x := sshdSettings(good["other"]); strings.Join(x["x11forwarding"], "") != "yes" || strings.Join(x["passwordauthentication"], "") != "no" {
		t.Fatalf("Match leaked into the main config: %v %v", x["x11forwarding"], x["passwordauthentication"])
	}
	// A global DenyUsers beats the tailnet Match; AcceptEnv * lets clients
	// set SSH_CONNECTION; a tailnet-less ListenAddress never sees Members.
	bad := judgeSSHD("yoho-gate", nil, secs(main("DenyUsers yoho-gate\nAcceptEnv *\nListenAddress 127.0.0.1:22\n")))
	j := strings.Join(bad, "\n")
	for _, want := range []string{"DenyUsers yoho-gate denies yoho-gate", "AcceptEnv * lets a client set SSH_CONNECTION", "does not listen on port 22 on a tailnet address"} {
		if !strings.Contains(j, want) {
			t.Errorf("judge missed %q: %v", want, bad)
		}
	}
}

func okTailnetDump() string {
	return "forcecommand " + gateTailnetCommand() + "\nauthorizedkeyscommand " + gateKeysPath + " %u %t %k\nauthorizedkeyscommanduser nobody\nauthorizedkeysfile none\n" +
		"authenticationmethods publickey\npermittty no\ndisableforwarding yes\nallowtcpforwarding no\nallowstreamlocalforwarding no\nx11forwarding no\n" +
		"allowagentforwarding no\npermittunnel no\npermituserrc no\nacceptenv LANG\nacceptenv LC_*\nport 22\nlistenaddress [::]:22\nlistenaddress 0.0.0.0:22\n"
}

func TestJudgeSSHD(t *testing.T) {
	tailnet := okTailnetDump()
	ok := map[string]string{"version": "OpenSSH_8.9p1 Ubuntu", "tailnet": tailnet, "public": "denyusers yoho-gate", "publiclocal": "DenyUsers yoho-gate",
		"other": "forcecommand none\npasswordauthentication no\nx11forwarding yes", "baseline": "ForceCommand none\nPasswordAuthentication no\nX11Forwarding yes"}
	if bad := judgeSSHD("yoho-gate", nil, ok); len(bad) != 0 {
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
	noListen := strings.NewReplacer("listenaddress [::]:22\n", "", "listenaddress 0.0.0.0:22\n", "listenaddress 203.0.113.10:22\n").Replace(tailnet)
	for name, c := range map[string]struct {
		secs map[string]string
		want string
	}{
		"old":       {cp("version", "OpenSSH_7.2p2"), "too old"},
		"forward":   {cp("tailnet", strings.Replace(tailnet, "allowagentforwarding no", "allowagentforwarding yes", 1)), "allowagentforwarding"},
		"no match":  {cp("tailnet", "forcecommand none\nx11forwarding yes\n"), "forcecommand"},
		"public":    {cp("public", "denyusers root"), "peers outside the tailnet"},
		"local":     {cp("publiclocal", ""), "non-tailnet local addresses"},
		"other":     {cp("other", "forcecommand "+gateTailnetCommand()), "applies to other users"},
		"leak":      {cp("other", "forcecommand none\npasswordauthentication yes\nx11forwarding yes"), "changed passwordauthentication for other users"},
		"acceptenv": {cp("tailnet", tailnet+"acceptenv SSH_*\n"), "SSH_*"},
		"listen":    {cp("tailnet", noListen), "does not listen on port 22"},
		"empty":     {cp("tailnet", ""), "printed nothing"},
	} {
		if j := strings.Join(judgeSSHD("yoho-gate", nil, c.secs), "\n"); !strings.Contains(j, c.want) {
			t.Errorf("%s: want %q in %q", name, c.want, j)
		}
	}
	// Doctor has no baseline: no leak comparison then.
	nb := cp("other", "forcecommand none\npasswordauthentication yes")
	delete(nb, "baseline")
	if bad := judgeSSHD("yoho-gate", nil, nb); len(bad) != 0 {
		t.Fatalf("no baseline: %v", bad)
	}
	for in, want := range map[string][2]int{"OpenSSH_10.5p1, LibreSSL": {10, 5}, "OpenSSH_7.4p1 Debian": {7, 4}} {
		if a, b, ok := openSSHVersion(in); !ok || a != want[0] || b != want[1] {
			t.Errorf("%s: %d.%d %v", in, a, b, ok)
		}
	}
	for la, want := range map[string]bool{
		"0.0.0.0:22": true, "[::]:22": true, "100.64.0.7:22": true, "[fd7a:115c:a1e0::7]:22": true, "[::]:22 rdomain x": true,
		"0.0.0.0:2222": false, "127.0.0.1:22": false, "203.0.113.1:22": false, "[2001:db8::1]:22": false,
	} {
		if got := listensOnTailnet(map[string][]string{"listenaddress": {la}}, nil); got != want {
			t.Errorf("listen %s: %v", la, got)
		}
	}
}

func TestListenAndAdmit(t *testing.T) {
	v4, v6 := netip.MustParseAddr("100.64.0.7"), netip.MustParseAddr("fd7a:115c:a1e0::7")
	listen := func(ips []netip.Addr, las ...string) bool {
		return listensOnTailnet(map[string][]string{"listenaddress": las}, ips)
	}
	for name, c := range map[string]struct {
		ips  []netip.Addr
		las  []string
		want bool
	}{
		"own v4":                 {[]netip.Addr{v4, v6}, []string{"100.64.0.7:22"}, true},
		"own v6":                 {[]netip.Addr{v4, v6}, []string{"[fd7a:115c:a1e0::7]:22"}, true},
		"other tailnet address":  {[]netip.Addr{v4, v6}, []string{"100.64.0.99:22", "[fd7a:115c:a1e0::99]:22"}, false},
		"v4 wildcard":            {[]netip.Addr{v4, v6}, []string{"0.0.0.0:22"}, true},
		"v6 wildcard, v4 only":   {[]netip.Addr{v4}, []string{"[::]:22"}, false},
		"v6 wildcard, v6 node":   {[]netip.Addr{v4, v6}, []string{"[::]:22"}, true},
		"AddressFamily inet":     {[]netip.Addr{v6}, []string{"0.0.0.0:22"}, false},
		"wrong port":             {[]netip.Addr{v4}, []string{"0.0.0.0:2222", "100.64.0.7:2222"}, false},
		"loopback":               {[]netip.Addr{v4}, []string{"127.0.0.1:22"}, false},
		"no ips, tailnet range":  {nil, []string{"100.64.0.99:22"}, true},
		"no ips, public address": {nil, []string{"203.0.113.1:22"}, false},
	} {
		if got := listen(c.ips, c.las...); got != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}

	set := func(kv ...string) map[string][]string {
		m := map[string][]string{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = append(m[kv[i]], kv[i+1])
		}
		return m
	}
	groups := []string{"yoho-gate", "users"}
	for name, c := range map[string]struct {
		s         map[string][]string
		bad, warn string
	}{
		"nothing set":             {set(), "", ""},
		"AllowUsers admits":       {set("allowusers", "deploy yoho-gate"), "", ""},
		"AllowUsers pattern":      {set("allowusers", "deploy"), "AllowUsers (deploy) does not admit yoho-gate", ""},
		"AllowUsers wildcard":     {set("allowusers", "yoho-*"), "", ""},
		"AllowUsers address only": {set("allowusers", "yoho-gate@100.64.0.0/10"), "", "AllowUsers admits yoho-gate only from some addresses (yoho-gate@100.64.0.0/10)"},
		"AllowUsers host, other":  {set("allowusers", "deploy@10.0.0.0/8"), "AllowUsers (deploy@10.0.0.0/8) does not admit yoho-gate", ""},
		"AllowUsers plain beats":  {set("allowusers", "yoho-gate@10.0.0.1 yoho-gate"), "", ""},
		"AllowUsers lines":        {set("allowusers", "deploy", "allowusers", "yoho-gate"), "", ""},
		"AllowGroups admits":      {set("allowgroups", "users"), "", ""},
		"AllowGroups keeps out":   {set("allowgroups", "sshusers"), "AllowGroups (sshusers) admits none of yoho-gate's groups (yoho-gate users)", ""},
		"DenyGroups":              {set("denygroups", "users"), "DenyGroups users denies yoho-gate", ""},
		"DenyUsers pattern":       {set("denyusers", "yoho-*"), "DenyUsers yoho-* denies yoho-gate (a global DenyUsers beats the tailnet Match)", ""},
		"DenyUsers address":       {set("denyusers", "yoho-gate@100.100.0.0/16"), "", "DenyUsers yoho-gate@100.100.0.0/16 denies yoho-gate from some addresses"},
		"DenyUsers someone else":  {set("denyusers", "root"), "", ""},
	} {
		bad, warn := sshdAdmits(c.s, "yoho-gate", groups)
		if bad != c.bad || warn != c.warn {
			t.Errorf("%s: got %q, %q", name, bad, warn)
		}
	}
	// Address-scoped admission is a warning (doctor and install), not a failure.
	scoped := map[string]string{"tailnet": okTailnetDump() + "allowusers yoho-gate@100.64.0.0/10\n", "groups": "yoho-gate"}
	if w := sshdUnverified("yoho-gate", scoped); !strings.HasPrefix(w, "unverified: AllowUsers admits yoho-gate only from some addresses") {
		t.Fatalf("unverified: %q", w)
	}
	if bad := judgeSSHD("yoho-gate", nil, scoped); slices.ContainsFunc(bad, func(b string) bool { return strings.Contains(b, "AllowUsers") }) {
		t.Fatalf("address-scoped AllowUsers must not fail install: %v", bad)
	}
	// judgeSSHD fails install on it, with the Gate user's groups.
	secs := map[string]string{"tailnet": okTailnetDump() + "allowusers deploy\n", "groups": "yoho-gate", "public": "denyusers yoho-gate", "publiclocal": "denyusers yoho-gate"}
	if j := strings.Join(judgeSSHD("yoho-gate", []netip.Addr{netip.MustParseAddr("100.64.0.7")}, secs), "\n"); !strings.Contains(j, "AllowUsers (deploy) does not admit yoho-gate") {
		t.Fatalf("judge: %s", j)
	}
}

func TestJudgeAncestors(t *testing.T) {
	if bad := judgeAncestors("0 755 /etc/yoho/gate-keys\n0 755 /etc/yoho\n0 755 /etc\n0 755 /\n"); len(bad) != 0 {
		t.Fatalf("ok: %v", bad)
	}
	j := strings.Join(judgeAncestors("0 755 /usr/local/lib/yoho/gate-keys\n0 2775 /usr/local\n1000 755 /usr\n0 755 /\n"), "\n")
	if !strings.Contains(j, "/usr/local must be owned by root and not writable by group or others (uid 0, mode 2775)") || !strings.Contains(j, "/usr must be owned by root") {
		t.Fatalf("bad ancestors: %s", j)
	}
	if bad := judgeAncestors("missing - /etc/yoho/gate-keys\n0 755 /\n"); len(bad) != 1 || !strings.Contains(bad[0], "missing") {
		t.Fatalf("missing: %v", bad)
	}
	if bad := judgeAncestors(""); len(bad) == 0 {
		t.Fatal("empty: want a problem")
	}
	if !strings.HasPrefix(gateKeysPath, "/etc/yoho/") {
		t.Fatalf("keys command must live under /etc/yoho, not %s", gateKeysPath)
	}
}

// sshdScriptEnv runs one of the drop-in scripts against f in a temp dir,
// with fake sshd and systemctl whose exit codes come from SSHD_T and
// RELOAD.
func sshdScriptEnv(t *testing.T, script string, sshdT, reload int) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "sshd"), []byte(fmt.Sprintf("#!/bin/sh\nexit %d\n", sshdT)), 0o755)
	os.WriteFile(filepath.Join(bin, "systemctl"), []byte(fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %s/reloads\nexit %d\n", dir, reload)), 0o755)
	os.WriteFile(filepath.Join(bin, "service"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	f := filepath.Join(dir, "yoho-gate.conf")
	cmd := exec.Command("sh", "-c", strings.ReplaceAll(script, gateSSHDConfig, f))
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	return dir, string(out), err
}

func TestSSHDReloadAndRestore(t *testing.T) {
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	stage := func(t *testing.T, script string, prev *string, reload int) (string, string, error) {
		// Stage what sshdInstallScript leaves: the new drop-in plus the
		// backup of the previous one (or a marker that there was none).
		pre := "f=" + remote.Quote(gateSSHDConfig) + "\necho new > \"$f\"\n"
		if prev != nil {
			pre += "echo " + *prev + " > \"$f.yoho-old\"\n"
		} else {
			pre += ": > \"$f.yoho-none\"\n"
		}
		return sshdScriptEnv(t, pre+script, 0, reload)
	}
	old := "old"
	// Reload succeeds: the new drop-in stays, the backup goes.
	dir, out, err := stage(t, sshdReloadScript(), &old, 0)
	if err != nil || strings.TrimSpace(out) != "reloaded" || read(filepath.Join(dir, "yoho-gate.conf")) != "new\n" {
		t.Fatalf("reload ok: %v %q", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "yoho-gate.conf.yoho-old")); err == nil {
		t.Fatal("backup kept after a successful reload")
	}
	// Reload fails: the previous drop-in is back, matching the daemon.
	dir, out, err = stage(t, sshdReloadScript(), &old, 1)
	if err != nil || strings.TrimSpace(out) != "noreload" || read(filepath.Join(dir, "yoho-gate.conf")) != "old\n" {
		t.Fatalf("reload failed: %v %q %q", err, out, read(filepath.Join(dir, "yoho-gate.conf")))
	}
	// Reload fails on a first install: the new drop-in is removed.
	dir, _, _ = stage(t, sshdReloadScript(), nil, 1)
	if _, err := os.Stat(filepath.Join(dir, "yoho-gate.conf")); err == nil {
		t.Fatal("new drop-in kept after a failed first reload")
	}
	// A failed check restores too.
	dir, _, err = stage(t, sshdRestoreScript(), &old, 0)
	if err != nil || read(filepath.Join(dir, "yoho-gate.conf")) != "old\n" {
		t.Fatalf("restore: %v", err)
	}

	// Back to public: removed only when sshd -t and the reload succeed.
	pre := "echo new > " + remote.Quote(gateSSHDConfig) + "\n"
	dir, out, err = sshdScriptEnv(t, pre+sshdAllowScript(false), 0, 0)
	if err != nil || strings.TrimSpace(out) != "removed" {
		t.Fatalf("allow: %v %q", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "yoho-gate.conf")); err == nil {
		t.Fatal("drop-in not removed")
	}
	if !strings.Contains(read(filepath.Join(dir, "reloads")), "reload ssh") {
		t.Fatal("no reload")
	}
	for name, codes := range map[string][2]int{"sshd -t fails": {1, 0}, "reload fails": {0, 1}} {
		dir, out, err := sshdScriptEnv(t, pre+sshdAllowScript(false), codes[0], codes[1])
		if err == nil || read(filepath.Join(dir, "yoho-gate.conf")) != "new\n" {
			t.Errorf("%s: err %v out %q: the drop-in must stay", name, err, out)
		}
	}
	if _, out, err := sshdScriptEnv(t, sshdAllowScript(false), 0, 0); err != nil || strings.TrimSpace(out) != "none" {
		t.Fatalf("allow without drop-in: %v %q", err, out)
	}
	// A network switch reloads even with nothing to remove.
	dir, out, err = sshdScriptEnv(t, sshdAllowScript(true), 0, 0)
	if err != nil || strings.TrimSpace(out) != "reloaded" || !strings.Contains(read(filepath.Join(dir, "reloads")), "reload ssh") {
		t.Fatalf("forced reload: %v %q", err, out)
	}
	if _, _, err := sshdScriptEnv(t, sshdAllowScript(true), 0, 1); err == nil {
		t.Fatal("forced reload failure must fail the switch")
	}
	// An earlier attempt renamed the drop-in but did not reload: the retry
	// finishes it (reload) instead of reporting nothing to do...
	pending := "echo new > " + remote.Quote(gateSSHDConfig+".yoho-old") + "\n"
	dir, out, err = sshdScriptEnv(t, pending+sshdAllowScript(false), 0, 0)
	if err != nil || strings.TrimSpace(out) != "removed" || !strings.Contains(read(filepath.Join(dir, "reloads")), "reload ssh") {
		t.Fatalf("pending: %v %q", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "yoho-gate.conf.yoho-old")); err == nil {
		t.Fatal("pending backup kept after the reload")
	}
	// ...or rolls back when the reload fails again.
	dir, _, err = sshdScriptEnv(t, pending+sshdAllowScript(false), 0, 1)
	if err == nil || read(filepath.Join(dir, "yoho-gate.conf")) != "new\n" {
		t.Fatalf("pending, reload fails: %v %q", err, read(filepath.Join(dir, "yoho-gate.conf")))
	}
}

func TestPickGateNetwork(t *testing.T) {
	running, err := parseTailscaleStatus([]byte(`{"BackendState":"Running","Self":{"DNSName":"web-1.tail1234.ts.net.","TailscaleIPs":["100.64.0.7"],"Tags":["tag:yoho-server"]}}`), []byte(`{"RunSSH":false}`))
	if err != nil || !running.LoggedIn() || !running.sshOff() || running.Address() != "web-1.tail1234.ts.net" || running.serverTag() != "tag:yoho-server" {
		t.Fatalf("running: %+v %v", running, err)
	}
	hijacked, _ := parseTailscaleStatus([]byte(`{"BackendState":"Running","Self":{}}`), []byte(`{"ControlURL":"x","RunSSH":true}`))
	unknown, _ := parseTailscaleStatus([]byte(`{"BackendState":"Running","Self":{}}`), []byte("Access denied: prefs read access denied"))
	stopped, _ := parseTailscaleStatus([]byte(`{"BackendState":"NeedsLogin"}`), []byte(`{"RunSSH":false}`))
	none, _ := parseTailscaleStatus([]byte("  \n"), []byte(""))
	if !hijacked.RunSSH || unknown.RunSSHKnown || unknown.sshOff() || stopped.LoggedIn() || none != nil || none.serverTag() != "tag:yoho-server" {
		t.Fatalf("hijacked %+v unknown %+v stopped %+v none %+v", hijacked, unknown, stopped, none)
	}
	pub, ts := &GateConfig{Root: "/srv/yoho"}, &GateConfig{Network: "tailscale"}
	legacy, err := parseGateConfig("@@legacy\n")
	if err != nil || legacy == nil || legacy.Network != "public" {
		t.Fatalf("legacy: %+v %v", legacy, err)
	}
	if c, err := parseGateConfig(""); err != nil || c != nil {
		t.Fatalf("first install: %+v %v", c, err)
	}
	if c, err := parseGateConfig("@@gate.json\n{\"root\":\"/srv/yoho\",\"network\":\"tailscale\"}\n"); err != nil || c.Network != "tailscale" {
		t.Fatalf("gate.json: %+v %v", c, err)
	}
	if _, err := parseGateConfig("@@gate.json\n{nope\n"); err == nil {
		t.Fatal("bad gate.json: want error")
	}
	cases := []struct {
		name       string
		flag, conf string
		recorded   *GateConfig
		st         *tailscaleSelf
		want       string
		sw, err    bool
	}{
		{"first install on a tailnet", "", "", nil, running, "tailscale", false, false},
		{"first install, Tailscale SSH on", "", "", nil, hijacked, "public", false, false},
		{"first install, Tailscale SSH unknown", "", "", nil, unknown, "public", false, false},
		{"first install, not logged in", "", "", nil, stopped, "public", false, false},
		{"first install, no tailscale", "", "", nil, nil, "public", false, false},
		{"existing public Gate keeps public", "", "", pub, running, "public", false, false},
		{"Gate older than gate.json keeps public", "", "", legacy, running, "public", false, false},
		{"existing tailnet Gate keeps tailscale", "", "", ts, running, "tailscale", false, false},
		{"existing tailnet Gate, Tailscale SSH now on", "", "", ts, hijacked, "", false, true},
		{"existing tailnet Gate, Tailscale SSH unknown", "", "", ts, unknown, "", false, true},
		{"explicit switch to tailscale", "tailscale", "", pub, running, "tailscale", true, false},
		{"gate_network switches", "", "tailscale", legacy, running, "tailscale", true, false},
		{"flag beats gate_network", "public", "tailscale", ts, running, "public", true, false},
		{"explicit tailscale, not logged in", "tailscale", "", nil, stopped, "", false, true},
		{"explicit tailscale, Tailscale SSH on", "tailscale", "", nil, hijacked, "", false, true},
		{"explicit tailscale, Tailscale SSH unknown", "tailscale", "", nil, unknown, "", false, true},
		{"unknown", "wireguard", "", nil, running, "", false, true},
	}
	for _, c := range cases {
		// Without systemd: ADR 0022's detection, unchanged.
		got, err := pickGateNetwork(gateNetworkInputs{Flag: c.flag, Configured: c.conf, Recorded: c.recorded, Tailscale: c.st})
		if (err != nil) != c.err || err == nil && (got.Network != c.want || got.Switch != c.sw || got.Why == "") {
			t.Errorf("%s: got %+v %v", c.name, got, err)
		}
		var he *hintError
		if err != nil && !errors.As(err, &he) {
			t.Errorf("%s: no hint: %v", c.name, err)
		}
	}
	tsnet := &GateConfig{Network: "tsnet", Tsnet: &TsnetGateConfig{Hostname: "yoho-gate-web", Tag: "tag:yoho-gate"}}
	sysCases := []struct {
		name string
		in   gateNetworkInputs
		want string
		sw   bool
		err  string
	}{
		{"first install defaults to tsnet", gateNetworkInputs{Tailscale: running, Systemd: true}, "tsnet", false, ""},
		{"first install without tailscale defaults to tsnet", gateNetworkInputs{Systemd: true}, "tsnet", false, ""},
		{"first install without systemd detects", gateNetworkInputs{Tailscale: running}, "tailscale", false, ""},
		{"retry keeps the marker's network", gateNetworkInputs{Pending: true, PendingNetwork: "public", Systemd: true}, "public", false, ""},
		{"retry of a tsnet first install", gateNetworkInputs{Pending: true, PendingNetwork: "tsnet", Systemd: true}, "tsnet", false, ""},
		{"retry with an older marker detects", gateNetworkInputs{Pending: true, Tailscale: running, Systemd: true}, "tailscale", false, ""},
		{"existing public Gate keeps public", gateNetworkInputs{Recorded: pub, Systemd: true}, "public", false, ""},
		{"Gate older than gate.json keeps public", gateNetworkInputs{Recorded: legacy, Systemd: true}, "public", false, ""},
		{"existing tailnet Gate keeps tailscale", gateNetworkInputs{Recorded: ts, Tailscale: running, Systemd: true}, "tailscale", false, ""},
		{"existing tsnet Gate keeps tsnet", gateNetworkInputs{Recorded: tsnet, Systemd: true}, "tsnet", false, ""},
		{"explicit switch to tsnet", gateNetworkInputs{Flag: "tsnet", Recorded: pub, Systemd: true}, "tsnet", true, ""},
		{"gate_network tsnet switches a tailnet Gate", gateNetworkInputs{Configured: "tsnet", Recorded: ts, Systemd: true}, "tsnet", true, ""},
		{"opt out of tsnet", gateNetworkInputs{Flag: "public", Recorded: tsnet, Systemd: true}, "public", true, ""},
		{"opt out on a first install", gateNetworkInputs{Flag: "public", Systemd: true}, "public", false, ""},
		{"tsnet needs systemd", gateNetworkInputs{Flag: "tsnet"}, "", false, "does not run systemd"},
		{"recorded tsnet without systemd", gateNetworkInputs{Recorded: tsnet}, "", false, "does not run systemd"},
	}
	for _, c := range sysCases {
		got, err := pickGateNetwork(c.in)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: got %+v %v", c.name, got, err)
			}
			continue
		}
		if err != nil || got.Network != c.want || got.Switch != c.sw || got.Why == "" {
			t.Errorf("%s: got %+v %v", c.name, got, err)
		}
	}
	for _, st := range []*tailscaleSelf{hijacked, unknown} {
		if _, err := pickGateNetwork(gateNetworkInputs{Flag: "tailscale", Tailscale: st}); err == nil || !strings.Contains(err.(*hintError).hint, "tailscale set --ssh=false") {
			t.Fatalf("hijack hint: %v", err)
		}
	}
}

func TestAddMemberKeepsVerbs(t *testing.T) {
	m := &gate.Members{Members: map[string]gate.Member{
		"bob": {Verbs: []string{"ps"}},
		"ci":  {Verbs: []string{"deploy"}, TailscaleTag: "tag:yoho-ci"},
	}}
	all, _ := gate.ParseVerbs("all")
	login := "bob@example.com"
	// The migration hint: adding a selector must not escalate bob.
	mem, err := addMember(m, "bob", all, false, &login, nil)
	if err != nil || strings.Join(mem.Verbs, ",") != "ps" || m.Members["bob"].Tailscale != login {
		t.Fatalf("selector only: %+v %v", m.Members["bob"], err)
	}
	// --verbs given: replaced.
	if mem, _ := addMember(m, "bob", []string{"logs"}, true, nil, nil); strings.Join(mem.Verbs, ",") != "logs" || mem.Tailscale != login {
		t.Fatalf("verbs: %+v", mem)
	}
	// A new Member gets the default.
	if mem, _ := addMember(m, "carol", all, false, nil, nil); len(mem.Verbs) != len(all) {
		t.Fatalf("new: %+v", mem)
	}
	// An empty selector clears it.
	empty := ""
	if mem, _ := addMember(m, "bob", nil, false, &empty, nil); mem.Tailscale != "" || strings.Join(mem.Verbs, ",") != "logs" {
		t.Fatalf("clear: %+v", mem)
	}
	// A taken selector is refused and nothing is stored.
	tag := "tag:yoho-ci"
	if _, err := addMember(m, "bob", nil, false, nil, &tag); err == nil || m.Members["bob"].TailscaleTag != "" {
		t.Fatalf("conflict: %v %+v", err, m.Members["bob"])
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
	if err := json.Unmarshal([]byte("{"+tailscaleACLSnippet("tag:srv")+"}"), &policy); err != nil {
		t.Fatal(err)
	}
	g := policy["grants"][0]
	if fmt.Sprint(g["dst"]) != "[tag:srv]" || fmt.Sprint(g["ip"]) != "[tcp:22]" {
		t.Fatalf("grant %+v", g)
	}
	msg := tailnetInstallMessage("primary", &tailscaleSelf{BackendState: "Running", DNSName: "web-1.ts.net."})
	for _, want := range []string{`"ip": ["tcp:22"]`, `"dst": ["tag:yoho-server"]`, "--advertise-tags=tag:yoho-server", "gate_address: web-1.ts.net", "--tailscale alice@example.com", "any SSH key works", "tailscale set --ssh=false"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, `"users"`) || strings.Contains(msg, `"ssh"`) {
		t.Errorf("message still names an ssh rule:\n%s", msg)
	}
}

func TestTailnetIdentity(t *testing.T) {
	cfg := t.TempDir()
	made := 0
	keygen := func(p string) error { made++; return os.WriteFile(p, []byte("key"), 0o600) }
	// Always Yoho's own key, made once.
	p, err := tailnetIdentity(cfg, nil, keygen)
	if err != nil || p != filepath.Join(cfg, "yoho", tailnetKeyName) || made != 1 {
		t.Fatalf("first: %q %v %d", p, err, made)
	}
	if p2, _ := tailnetIdentity(cfg, nil, keygen); p2 != p || made != 1 {
		t.Fatalf("reuse: %q %d", p2, made)
	}
	// No config dir: never fall back to the working directory.
	for name, c := range map[string]struct {
		dir string
		err error
	}{"error": {"", errors.New("$HOME is not defined")}, "empty": {"", nil}, "relative": {"cfg", nil}} {
		wd, _ := os.Getwd()
		if p, err := tailnetIdentity(c.dir, c.err, keygen); err == nil || p != "" {
			t.Errorf("%s: %q %v", name, p, err)
		}
		if _, err := os.Stat(filepath.Join(wd, "yoho")); err == nil {
			t.Fatalf("%s: wrote into the working directory", name)
		}
	}
	if _, err := tailnetIdentity(t.TempDir(), nil, func(string) error { return errors.New("no ssh-keygen") }); err == nil {
		t.Fatal("keygen failure: want error")
	}
}

func TestGateDoctorFindings(t *testing.T) {
	keysSum := fmt.Sprintf("%x", sha256.Sum256([]byte(gateKeysScript("yoho-gate", gateTailnetCommand()))))
	healthy := "@@gate.json\n{\"root\":\"/srv/yoho\",\"network\":\"tailscale\"}\n@@keys\n" + keysSum + "\n" +
		"@@ancestors\n0 755 /etc/yoho/gate-keys\n0 755 /etc/yoho\n0 755 /etc\n0 755 /\n" +
		"@@status\n{\"BackendState\":\"Running\",\"Self\":{\"DNSName\":\"web-1.ts.net.\"}}\n@@prefs\n{\"RunSSH\":false}\n" +
		"@@sshd\nok\n@@version\nOpenSSH_9.6p1\n@@tailnet\n" + okTailnetDump() + "@@public\ndenyusers yoho-gate\n@@publiclocal\ndenyusers yoho-gate\n@@other\nforcecommand none\n"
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
	// A public Gate on a Server with Tailscale SSH on or unknown: warning.
	for name, prefs := range map[string]string{"on": `{"RunSSH":true}`, "unknown": ""} {
		out := "@@gate.json\n{\"root\":\"/srv/yoho\"}\n@@status\n{\"BackendState\":\"Running\",\"Self\":{}}\n@@prefs\n" + prefs + "\n"
		m := sev(gateDoctorFindings("primary", "yoho-gate", out))
		if m["Gate: "+publicTailscaleSSHWarning] != severityWarning {
			t.Errorf("public, Tailscale SSH %s: %+v", name, m)
		}
	}
	if fs := gateDoctorFindings("primary", "yoho-gate", "@@gate.json\n{}\n@@status\n{\"BackendState\":\"Running\",\"Self\":{}}\n@@prefs\n{\"RunSSH\":false}\n"); len(fs) != 1 {
		t.Errorf("public, Tailscale SSH off: %+v", fs)
	}
	if !strings.Contains(publicTailscaleSSHWarning, "autogroup:nonroot") {
		t.Fatal("the warning must name autogroup:nonroot")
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
		"0 755 /etc/yoho\n", "0 2775 /etc/yoho\n",
		"@@public\ndenyusers yoho-gate", "@@public\n",
		"x11forwarding no", "x11forwarding yes",
		"listenaddress 0.0.0.0:22\n", "",
		"listenaddress [::]:22\n", "listenaddress 127.0.0.1:22\n",
	).Replace(healthy)
	m = sev(gateDoctorFindings("primary", "yoho-gate", broken))
	for _, want := range []string{
		"tailnet Gate: Tailscale SSH is on: it answers tailnet port 22 for the Gate user with a shell, so the Gate refuses every Member",
		"tailnet Gate: /etc/yoho must be owned by root and not writable by group or others (uid 0, mode 2775); sshd ignores the AuthorizedKeysCommand",
		"tailnet Gate: sshd does not deny yoho-gate to peers outside the tailnet",
		`tailnet Gate: tailnet peers: x11forwarding is "yes", want "no"`,
		"tailnet Gate: sshd does not listen on port 22 on a tailnet address or its family's wildcard (ListenAddress: 127.0.0.1:22)",
	} {
		if m[want] != severityError {
			t.Errorf("broken: missing error %q in %+v", want, m)
		}
	}
	unknown := strings.Replace(healthy, "@@prefs\n{\"RunSSH\":false}\n", "@@prefs\n", 1)
	if sev(gateDoctorFindings("primary", "yoho-gate", unknown))["tailnet Gate: cannot confirm that Tailscale SSH is off, so the Gate refuses every Member"] != severityError {
		t.Fatal("unknown RunSSH not an error")
	}
	stale := strings.NewReplacer(keysSum, "0000", "@@status\n{\"BackendState\":\"Running\",\"Self\":{\"DNSName\":\"web-1.ts.net.\"}}\n", "@@status\n", "@@sshd\nok\n", "@@sshd\nnoroot\n").Replace(healthy)
	m = sev(gateDoctorFindings("primary", "yoho-gate", stale))
	if m["tailnet Gate: "+gateKeysPath+" differs from this yoho version's"] != severityWarning ||
		m["tailnet Gate: tailscale is not installed or tailscaled is not running, so the Gate refuses every Member"] != severityError ||
		m["tailnet Gate: cannot check sshd's effective configuration without root"] != severityWarning {
		t.Fatalf("stale: %+v", m)
	}
	// Without root, an unknown RunSSH is a warning like the sshd checks.
	noroot := strings.NewReplacer("@@prefs\n{\"RunSSH\":false}\n", "@@prefs\n", "@@sshd\nok\n", "@@sshd\nnoroot\n").Replace(healthy)
	m = sev(gateDoctorFindings("primary", "yoho-gate", noroot))
	if m["tailnet Gate: cannot check whether Tailscale SSH is off without sudo"] != severityWarning {
		t.Fatalf("noroot RunSSH: %+v", m)
	}
	// A Gate older than gate.json is public and still gets the warning.
	legacy := "@@legacy\n@@status\n{\"BackendState\":\"Running\",\"Self\":{}}\n@@prefs\n{\"RunSSH\":true}\n"
	m = sev(gateDoctorFindings("primary", "yoho-gate", legacy))
	if m["Gate: "+publicTailscaleSSHWarning] != severityWarning || m["Gate: public network (Members use restricted OpenSSH keys)"] != severityInfo {
		t.Fatalf("legacy: %+v", m)
	}
	// Address-scoped AllowUsers: a doctor warning, not an error.
	scoped := strings.Replace(healthy, "@@public\n", "allowusers yoho-gate@100.64.0.0/10\n@@public\n", 1)
	for msg, s := range sev(gateDoctorFindings("primary", "yoho-gate", scoped)) {
		if s == severityError || strings.HasPrefix(msg, "tailnet Gate: unverified") != (s == severityWarning) {
			t.Errorf("scoped: %s %s", s, msg)
		}
	}
}

// TestGateInstallState: the install lock serializes runs, and a first
// install's pending marker keeps a retry from looking like a legacy Gate.
func TestGateInstallState(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "etc", "gate.lock.d")
	run := func(script, stdin string) (string, error) {
		c := exec.Command("/bin/sh", "-c", script)
		c.Stdin = strings.NewReader(stdin)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if out, err := run(gateLockScript(lock, 0), "run one"); err != nil {
		t.Fatalf("first lock: %v %s", err, out)
	}
	out, err := run(gateLockScript(lock, 1), "run two")
	if err == nil || !strings.Contains(out, "run one") || !strings.Contains(out, "rm -rf") {
		t.Fatalf("second lock: %v %s", err, out)
	}
	os.RemoveAll(lock)
	if _, err := run(gateLockScript(lock, 0), "run three"); err != nil {
		t.Fatal("lock after release")
	}

	conf, pending, sudoers := filepath.Join(dir, "gate.json"), filepath.Join(dir, "gate.pending"), filepath.Join(dir, "sudoers")
	state := func() string {
		out, _ := run(gateConfigScriptAt(conf, pending, sudoers, "no-such-user-yoho"), "")
		return strings.TrimSpace(out)
	}
	if got := state(); got != "" {
		t.Fatalf("fresh: %q", got)
	}
	os.WriteFile(sudoers, nil, 0o600)
	if got := state(); got != "@@legacy" {
		t.Fatalf("legacy: %q", got)
	}
	os.WriteFile(pending, nil, 0o600)
	if got := state(); got != "@@pending" {
		t.Fatalf("pending first install taken for legacy: %q", got)
	}
	if st, err := parseGateState(state()); err != nil || st.Recorded != nil || !st.Pending || st.PendingNetwork != "" {
		t.Fatalf("older marker: %+v %v", st, err)
	}
	os.WriteFile(pending, []byte("tsnet\n"), 0o600)
	if st, err := parseGateState(state()); err != nil || st.Recorded != nil || !st.Pending || st.PendingNetwork != "tsnet" {
		t.Fatalf("tsnet marker: %+v %v", st, err)
	}
	os.WriteFile(pending, []byte("bogus\n"), 0o600)
	if st, _ := parseGateState(state()); !st.Pending || st.PendingNetwork != "" {
		t.Fatalf("bogus marker: %+v", st)
	}
	os.WriteFile(conf, []byte(`{"network":"tailscale"}`), 0o600)
	if c, err := parseGateConfig(state()); err != nil || c == nil || c.Network != gate.NetworkTailscale {
		t.Fatalf("gate.json: %+v %v", c, err)
	}
}

func TestTailnetKeyArgsAndBaseline(t *testing.T) {
	if got := strings.Join(tailnetKeyArgs("/k"), " "); got != "-i /k -o IdentitiesOnly=yes" {
		t.Fatalf("key args: %q", got)
	}
	// The baseline and the after-probe for root use the same connection.
	s := sshdInstallScript("yoho-gate", "100.64.0.7")
	if !strings.Contains(s, "laddr='100.64.0.7'\necho '@@baseline'; "+sshdSpec("root", checkTailnetPeer, "$laddr")) ||
		!strings.Contains(s, "echo '@@other'; "+sshdSpec("root", checkTailnetPeer, "$laddr")) {
		t.Fatalf("baseline and other differ:\n%s", s)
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
