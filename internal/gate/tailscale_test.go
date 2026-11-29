package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

func TestTailnetAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"100.64.0.1":         true,
		"100.101.102.103":    true,
		"100.127.255.254":    true,
		"100.63.255.255":     false,
		"100.128.0.1":        false,
		"203.0.113.9":        false,
		"10.0.0.1":           false,
		"127.0.0.1":          false,
		"fd7a:115c:a1e0::1":  true,
		"fd7a:115c:a1e1::1":  false,
		"::ffff:100.64.0.5":  true,
		"2001:db8::1":        false,
		"::ffff:203.0.113.9": false,
	} {
		if got := TailnetAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s: got %v", addr, got)
		}
	}
}

func TestConnAddrs(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	p, l, err := ConnAddrs(env(map[string]string{"SSH_CONNECTION": "100.64.1.2 51234 100.64.0.1 22"}))
	if err != nil || p.String() != "100.64.1.2" || l.String() != "100.64.0.1" {
		t.Fatalf("got %v %v %v", p, l, err)
	}
	p, l, err = ConnAddrs(env(map[string]string{"SSH_CONNECTION": "::ffff:100.64.1.2 51234 fd7a:115c:a1e0::7 22"}))
	if err != nil || p.String() != "100.64.1.2" || l.String() != "fd7a:115c:a1e0::7" {
		t.Fatalf("mapped: got %v %v %v", p, l, err)
	}
	for _, bad := range []map[string]string{nil, {"SSH_CLIENT": "100.64.1.2 1 22"}, {"SSH_CONNECTION": "not-an-ip 1 2 3"}, {"SSH_CONNECTION": "100.64.1.2 1 x 22"}, {"SSH_CONNECTION": "100.64.1.2 1"}} {
		if _, _, err := ConnAddrs(env(bad)); err == nil {
			t.Errorf("%v: want error", bad)
		}
	}
}

func TestParseWhois(t *testing.T) {
	id, err := ParseWhois([]byte(`{"Node":{"ID":123,"StableID":"nAbc","Name":"laptop.tail1234.ts.net.","Tags":null},"UserProfile":{"ID":7,"LoginName":"alice@example.com","DisplayName":"Alice"}}`))
	if err != nil || id.Login != "alice@example.com" || id.Node != "laptop.tail1234.ts.net" || id.NodeID != "nAbc" || len(id.Tags) != 0 {
		t.Fatalf("user node: %+v %v", id, err)
	}
	id, err = ParseWhois([]byte(`{"Node":{"ID":9,"Name":"gh-runner.tail1234.ts.net.","Tags":["tag:yoho-ci"]},"UserProfile":{"LoginName":"tagged-devices"}}`))
	if err != nil || id.Login != "" || id.NodeID != "9" || len(id.Tags) != 1 || id.Tags[0] != "tag:yoho-ci" {
		t.Fatalf("tagged node: %+v %v", id, err)
	}
	for name, in := range map[string]string{
		"not json": "nope",
		"no node":  `{"UserProfile":{"LoginName":"alice@example.com"}}`,
		"nobody":   `{"Node":{"ID":1,"Name":"x"}}`,
	} {
		if _, err := ParseWhois([]byte(in)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestSelectorValidation(t *testing.T) {
	for _, ok := range []string{"alice@example.com", "octocat@github", "a.b+c@sub.example.org"} {
		if err := ValidTailscaleLogin(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, ok := range []string{"alice", "alice@", "Alice.B"} {
		if err := ValidTailscaleLogin(ok); err != nil {
			t.Errorf("headscale %s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "alice @example.com", "-x@y z", "a@b;id", "o'brien@x", `a"b`, "a\nb", "@example.com"} {
		if ValidTailscaleLogin(bad) == nil {
			t.Errorf("%q: want error", bad)
		}
	}
	if ValidTailscaleTag("tag:yoho-ci") != nil || ValidTailscaleTag("yoho-ci") == nil || ValidTailscaleTag("tag:") == nil || ValidTailscaleTag("tag:a b") == nil {
		t.Fatal("tag validation")
	}
	if _, err := ParseMembers([]byte("members:\n  ci: {verbs: [deploy], tailscale_tag: ci}\n")); err == nil {
		t.Fatal("ParseMembers accepted a bad tag")
	}
	if _, err := ParseMembers([]byte("members:\n  alice: {verbs: [deploy], tailscale: \"a b\"}\n")); err == nil {
		t.Fatal("ParseMembers accepted a bad login")
	}
}

func TestMembersMarshalKeepsSelectors(t *testing.T) {
	m := &Members{Members: map[string]Member{
		"alice": {Verbs: []string{"logs", "deploy", "logs"}, Tailscale: "alice@example.com"},
		"ci":    {Verbs: []string{"deploy"}, TailscaleTag: "tag:yoho-ci"},
		"bob":   {Verbs: []string{"ps"}},
	}}
	b, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "tailscale"); n != 2 {
		t.Fatalf("empty selectors rendered:\n%s", b)
	}
	got, err := ParseMembers(b)
	if err != nil {
		t.Fatal(err)
	}
	if a := got.Members["alice"]; a.Tailscale != "alice@example.com" || strings.Join(a.Verbs, ",") != "deploy,logs" {
		t.Fatalf("alice: %+v", a)
	}
	if c := got.Members["ci"]; c.TailscaleTag != "tag:yoho-ci" || strings.Join(c.Selectors(), ",") != "tag:yoho-ci" {
		t.Fatalf("ci: %+v", c)
	}
	if len(got.Members["bob"].Selectors()) != 0 {
		t.Fatalf("bob: %+v", got.Members["bob"])
	}
}

func TestMatchTailscale(t *testing.T) {
	m := &Members{Members: map[string]Member{
		"alice": {Verbs: []string{"deploy"}, Tailscale: "alice@example.com"},
		"ci":    {Verbs: []string{"deploy"}, TailscaleTag: "tag:yoho-ci"},
		"ci2":   {Verbs: []string{"deploy"}, TailscaleTag: "tag:other"},
		"bob":   {Verbs: []string{"ps"}},
	}}
	cases := []struct {
		name string
		id   TailscaleIdentity
		want string
		err  string
	}{
		{"user", TailscaleIdentity{Login: "alice@example.com", Node: "laptop"}, "alice", ""},
		{"user case-insensitive", TailscaleIdentity{Login: "Alice@Example.com"}, "alice", ""},
		{"tag", TailscaleIdentity{Node: "runner", Tags: []string{"tag:yoho-ci"}}, "ci", ""},
		{"tagged node ignores login", TailscaleIdentity{Login: "alice@example.com", Tags: []string{"tag:unknown"}}, "", "is not a Member"},
		{"none", TailscaleIdentity{Login: "mallory@example.com"}, "", "is not a Member"},
		{"ambiguous", TailscaleIdentity{Tags: []string{"tag:yoho-ci", "tag:other"}}, "", "matches several Members (ci, ci2)"},
	}
	for _, tc := range cases {
		got, err := m.MatchTailscale(&tc.id)
		if tc.err != "" {
			var ge *remote.GateError
			if !errors.As(err, &ge) || ge.Code != "denied" || !strings.Contains(ge.Message, tc.err) {
				t.Errorf("%s: got %q, %v", tc.name, got, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v", tc.name, got, err)
		}
	}
}

const tsMembers = "members:\n" +
	"  alice: {verbs: [deploy, logs, releases, ps], tailscale: alice@example.com}\n" +
	"  ci: {verbs: [deploy], tailscale_tag: tag:yoho-ci}\n" +
	"  ci-copy: {verbs: [ps], tailscale_tag: tag:dup}\n" +
	"  ci-dup: {verbs: [ps], tailscale_tag: tag:dup}\n"

// serveTailscale runs one request through Serve as the Gate shell would.
func serveTailscale(t *testing.T, o Options, verb string) (int, remote.GateFrame) {
	t.Helper()
	line, err := remote.EncodeGateRequest("shop", "production", verb, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	o.In, o.Out, o.Version = bytes.NewReader(line), &out, "test"
	if o.HostFor == nil {
		o.HostFor = func(string) (remote.Host, error) { return &fakeHost{}, nil }
	}
	code := Serve(context.Background(), o)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var f remote.GateFrame
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &f); err != nil {
		t.Fatalf("frame %q: %v", out.String(), err)
	}
	return code, f
}

func tsEnv(addr string) func(string) string {
	return func(k string) string {
		if k == "SSH_CONNECTION" {
			return addr + " 51234 100.64.0.1 22"
		}
		return ""
	}
}

func TestServeTailscale(t *testing.T) {
	setup(t, tsMembers)
	os.MkdirAll(release.AppDir("shop", "production"), 0o700)
	whoisCalls := 0
	identities := map[string]*TailscaleIdentity{
		"100.64.1.1": {Login: "alice@example.com", Node: "laptop.tail.ts.net", NodeID: "nA"},
		"100.64.1.2": {Login: "tagged-devices", Node: "runner.tail.ts.net", NodeID: "nB", Tags: []string{"tag:yoho-ci"}},
		"100.64.1.3": {Login: "mallory@example.com", Node: "evil", NodeID: "nC"},
		"100.64.1.4": {Node: "dup", NodeID: "nD", Tags: []string{"tag:dup"}},
	}
	whois := func(_ context.Context, a netip.Addr) (*TailscaleIdentity, error) {
		whoisCalls++
		if id, ok := identities[a.String()]; ok {
			return id, nil
		}
		return nil, errors.New("no match for IP")
	}
	base := Options{Network: NetworkTailscale, Via: ViaTailscale, Whois: whois, Self: okSelf}

	// A tailnet user selected by login.
	o := base
	o.Getenv = tsEnv("100.64.1.1")
	code, f := serveTailscale(t, o, VerbHello)
	if code != 0 || f.Error != nil {
		t.Fatalf("alice: code %d %+v", code, f.Error)
	}
	var hello HelloResult
	json.Unmarshal(f.Result, &hello)
	if hello.Member != "alice" || len(hello.Apps) != 1 || hello.Apps[0].App != "shop" {
		t.Fatalf("hello %+v", hello)
	}
	e := lastAudit(t)
	if e.Member != "alice" || e.Via != "tailscale" || e.Key != "" || e.Client != "100.64.1.1" || e.Tailscale == nil ||
		e.Tailscale.Login != "alice@example.com" || e.Tailscale.Node != "laptop.tail.ts.net" || e.Tailscale.NodeID != "nA" || e.Exit != 0 {
		t.Fatalf("audit %+v %+v", e, e.Tailscale)
	}
	// The raw line keeps the existing fields and adds the tailscale ones.
	b, _ := os.ReadFile(AuditPath("shop", "production"))
	if !strings.Contains(string(b), `"via":"tailscale","tailscale":{"login":"alice@example.com","node":"laptop.tail.ts.net","node_id":"nA"}`) {
		t.Fatalf("audit line: %s", b)
	}

	// A CI node selected by tag; its verbs still apply.
	o.Getenv = tsEnv("100.64.1.2")
	if code, f = serveTailscale(t, o, VerbHello); code != 0 {
		t.Fatalf("ci: %+v", f.Error)
	}
	if e = lastAudit(t); e.Member != "ci" || strings.Join(e.Tailscale.Tags, ",") != "tag:yoho-ci" {
		t.Fatalf("ci audit %+v", e)
	}
	if code, f = serveTailscale(t, o, VerbPS); code != ExitDenied || !strings.Contains(f.Error.Message, "ci may not ps") {
		t.Fatalf("ci ps: code %d %+v", code, f.Error)
	}

	refused := func(name, addr, want string, wantWhois bool) {
		t.Helper()
		before := whoisCalls
		o := base
		o.Getenv = tsEnv(addr)
		code, f := serveTailscale(t, o, VerbHello)
		if code != ExitDenied || f.Error == nil || f.Error.Code != "denied" || !strings.Contains(f.Error.Message, want) {
			t.Errorf("%s: code %d %+v", name, code, f.Error)
		}
		if called := whoisCalls > before; called != wantWhois {
			t.Errorf("%s: whois called %v", name, called)
		}
		if e := lastAudit(t); e.Exit != ExitDenied || e.Member != "" || e.Via != "" && e.Tailscale == nil {
			t.Errorf("%s: audit %+v", name, e)
		}
	}
	// A spoofed or public source address never reaches whois.
	refused("public address", "203.0.113.9", "did not come from the tailnet", false)
	refused("private address", "10.0.0.5", "did not come from the tailnet", false)
	// tailscaled cannot vouch for it: fail closed.
	refused("whois failure", "100.64.9.9", "cannot identify 100.64.9.9", true)
	refused("unknown identity", "100.64.1.3", "is not a Member here", true)
	refused("ambiguous identity", "100.64.1.4", "matches several Members", true)
	if e := lastAudit(t); e.Tailscale == nil || e.Tailscale.NodeID != "nD" {
		t.Fatalf("refused identity not audited: %+v", e)
	}

	// A tailnet peer whose connection did not arrive on the Server's own
	// tailnet address (e.g. a CGNAT neighbour on the public interface).
	o = base
	o.Getenv = func(k string) string {
		if k == "SSH_CONNECTION" {
			return "100.64.1.1 51234 203.0.113.10 22"
		}
		return ""
	}
	before := whoisCalls
	if code, f = serveTailscale(t, o, VerbHello); code != ExitDenied || !strings.Contains(f.Error.Message, "did not arrive on the Server's tailnet address") || whoisCalls != before {
		t.Fatalf("local guard: %d %+v", code, f.Error)
	}
	// Another tailnet address that is not this Server's.
	o.Getenv = func(k string) string {
		if k == "SSH_CONNECTION" {
			return "100.64.1.1 51234 100.64.0.99 22"
		}
		return ""
	}
	if code, f = serveTailscale(t, o, VerbHello); code != ExitDenied || !strings.Contains(f.Error.Message, "did not arrive") {
		t.Fatalf("other tailnet local: %d %+v", code, f.Error)
	}
	// tailscaled cannot describe the Server: fail closed.
	o = base
	o.Getenv = tsEnv("100.64.1.1")
	o.Self = func(context.Context) (*ServerNode, error) { return nil, errors.New("tailscaled down") }
	before = whoisCalls
	if code, f = serveTailscale(t, o, VerbHello); code != ExitDenied || !strings.Contains(f.Error.Message, "cannot read the Server's tailnet node") || whoisCalls != before {
		t.Fatalf("self failure: %d %+v", code, f.Error)
	}
	// Tailscale SSH on, or unknown: the Gate refuses to serve at all.
	for name, node := range map[string]*ServerNode{
		"on":      {IPs: okNode().IPs, NodeID: "nSelf", RunSSH: true, RunSSHKnown: true},
		"unknown": {IPs: okNode().IPs, NodeID: "nSelf"},
	} {
		o.Self = func(context.Context) (*ServerNode, error) { return node, nil }
		if code, f = serveTailscale(t, o, VerbHello); code != ExitDenied || !strings.Contains(f.Error.Message, "Tailscale SSH") || !strings.Contains(f.Error.Hint, "tailscale set --ssh=false") {
			t.Fatalf("RunSSH %s: %d %+v", name, code, f.Error)
		}
	}
	// A local user connecting to the Server's own tailnet address.
	o = base
	o.Getenv = func(k string) string {
		if k == "SSH_CONNECTION" {
			return "100.64.0.1 51234 100.64.0.1 22"
		}
		return ""
	}
	before = whoisCalls
	if code, f = serveTailscale(t, o, VerbHello); code != ExitDenied || !strings.Contains(f.Error.Message, "came from the Server itself") || whoisCalls != before {
		t.Fatalf("self connection: %d %+v", code, f.Error)
	}
	o.Getenv = func(k string) string {
		if k == "SSH_CONNECTION" {
			return "fd7a:115c:a1e0::1 51234 100.64.0.1 22"
		}
		return ""
	}
	if code, f = serveTailscale(t, o, VerbHello); code != ExitDenied || !strings.Contains(f.Error.Message, "came from the Server itself") {
		t.Fatalf("self connection v6: %d %+v", code, f.Error)
	}
	// whois names the Server's own node (an address the status missed).
	o = base
	o.Getenv = tsEnv("100.64.1.5")
	identities["100.64.1.5"] = &TailscaleIdentity{Login: "alice@example.com", Node: "srv", NodeID: "nSelf"}
	if code, f = serveTailscale(t, o, VerbHello); code != ExitDenied || !strings.Contains(f.Error.Message, "the Server's own node") {
		t.Fatalf("self node: %d %+v", code, f.Error)
	}

	// No client address at all.
	o = base
	o.Getenv = func(string) string { return "" }
	if code, f = serveTailscale(t, o, VerbHello); code != ExitDenied || !strings.Contains(f.Error.Message, "no client address") {
		t.Fatalf("no address: %d %+v", code, f.Error)
	}
}

func TestServeTailscaleWhoisTimeout(t *testing.T) {
	setup(t, tsMembers)
	o := Options{Network: NetworkTailscale, Via: ViaTailscale, Getenv: tsEnv("100.64.1.1"), WhoisTimeout: 20 * time.Millisecond,
		Self: okSelf,
		Whois: func(ctx context.Context, _ netip.Addr) (*TailscaleIdentity, error) {
			<-ctx.Done()
			return nil, errors.New("tailscale whois timed out")
		}}
	code, f := serveTailscale(t, o, VerbHello)
	if code != ExitDenied || !strings.Contains(f.Error.Message, "timed out") {
		t.Fatalf("code %d %+v", code, f.Error)
	}
}

func TestServeNetworkMismatch(t *testing.T) {
	setup(t, tsMembers)
	os.MkdirAll(release.AppDir("shop", "production"), 0o700)
	whois := func(context.Context, netip.Addr) (*TailscaleIdentity, error) {
		return &TailscaleIdentity{Login: "alice@example.com"}, nil
	}
	// The tailnet ForceCommand on a public Gate.
	code, f := serveTailscale(t, Options{Network: NetworkPublic, Via: ViaTailscale, Whois: whois, Getenv: tsEnv("100.64.1.1")}, VerbHello)
	if code != ExitDenied || !strings.Contains(f.Error.Message, "is not a tailnet Gate") {
		t.Fatalf("public: %d %+v", code, f.Error)
	}
	// A forced-command key on a tailnet Gate.
	code, f = serveTailscale(t, Options{Network: NetworkTailscale, Member: "alice", Key: "SHA256:k", Getenv: tsEnv("203.0.113.9")}, VerbHello)
	if code != ExitDenied || !strings.Contains(f.Error.Message, "only from the tailnet") {
		t.Fatalf("key on tailnet: %d %+v", code, f.Error)
	}
	// An unknown --via.
	code, f = serveTailscale(t, Options{Network: NetworkTailscale, Via: "wireguard", Getenv: tsEnv("100.64.1.1")}, VerbHello)
	if code == 0 || f.Error.Code != "invalid" {
		t.Fatalf("unknown via: %d %+v", code, f.Error)
	}
	// The rollout worker of a tailnet Member keeps its identity in audit.
	o := Options{Network: NetworkTailscale, Member: "alice", RolloutWorker: true, Getenv: tsEnv("100.64.1.1"), Self: okSelf,
		Tailscale: &TailscaleIdentity{Login: "alice@example.com", NodeID: "nA"}}
	if code, f = serveTailscale(t, o, VerbHello); code != 0 {
		t.Fatalf("worker: %d %+v", code, f.Error)
	}
	if e := lastAudit(t); e.Via != "tailscale" || e.Tailscale.NodeID != "nA" {
		t.Fatalf("worker audit %+v", e)
	}
	// A rollout worker also refuses while Tailscale SSH is on.
	o.Self = func(context.Context) (*ServerNode, error) {
		return &ServerNode{IPs: okNode().IPs, RunSSH: true, RunSSHKnown: true}, nil
	}
	if code, f = serveTailscale(t, o, VerbHello); code != ExitDenied {
		t.Fatalf("worker with Tailscale SSH: %d %+v", code, f.Error)
	}
}

func okNode() *ServerNode {
	return &ServerNode{IPs: []netip.Addr{netip.MustParseAddr("100.64.0.1"), netip.MustParseAddr("fd7a:115c:a1e0::1")}, NodeID: "nSelf", RunSSHKnown: true}
}

func okSelf(context.Context) (*ServerNode, error) { return okNode(), nil }

func TestParseServerNode(t *testing.T) {
	status := []byte(`{"BackendState":"Running","Self":{"ID":"nSelf","TailscaleIPs":["100.64.0.1","fd7a:115c:a1e0::1"]}}`)
	n, err := ParseServerNode(status, []byte(`{"ControlURL":"x","RunSSH":false}`))
	if err != nil || n.NodeID != "nSelf" || len(n.IPs) != 2 || n.RunSSH || !n.RunSSHKnown {
		t.Fatalf("%+v %v", n, err)
	}
	if n, _ := ParseServerNode(status, []byte(`{"RunSSH":true}`)); !n.RunSSH || !n.RunSSHKnown {
		t.Fatalf("on: %+v", n)
	}
	for _, prefs := range []string{"", "Access denied: prefs read access denied", `{"ControlURL":"x"}`} {
		if n, err := ParseServerNode(status, []byte(prefs)); err != nil || n.RunSSHKnown {
			t.Errorf("prefs %q: %+v %v", prefs, n, err)
		}
	}
	for _, bad := range []string{"nope", `{"BackendState":"Stopped"}`, `{"BackendState":"Running","Self":{"TailscaleIPs":[]}}`, `{"BackendState":"Running","Self":{"TailscaleIPs":["x"]}}`} {
		if _, err := ParseServerNode([]byte(bad), nil); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
}

// TestServeTailscaleOneSnapshot: identity and verbs come from the same
// members.yml read, even if the file changes during the request.
func TestServeTailscaleOneSnapshot(t *testing.T) {
	setup(t, tsMembers)
	os.MkdirAll(release.AppDir("shop", "production"), 0o700)
	o := Options{Network: NetworkTailscale, Via: ViaTailscale, Self: okSelf, Getenv: tsEnv("100.64.1.1"),
		Whois: func(context.Context, netip.Addr) (*TailscaleIdentity, error) {
			return &TailscaleIdentity{Login: "alice@example.com", NodeID: "nA"}, nil
		},
		HostFor: func(string) (remote.Host, error) {
			// The operator rewrites members.yml mid-request.
			os.WriteFile(MembersPath("shop", "production"), []byte("members:\n  mallory: {verbs: [ps], tailscale: alice@example.com}\n"), 0o600)
			return &fakeHost{}, nil
		}}
	code, f := serveTailscale(t, o, VerbHello)
	if code != 0 {
		t.Fatalf("%d %+v", code, f.Error)
	}
	var hello HelloResult
	json.Unmarshal(f.Result, &hello)
	if hello.Member != "alice" || strings.Join(hello.Verbs, ",") != "deploy,logs,releases,ps" {
		t.Fatalf("hello mixed snapshots: %+v", hello)
	}
}

func TestServeTailscaleTraversal(t *testing.T) {
	setup(t, tsMembers)
	whois := func(context.Context, netip.Addr) (*TailscaleIdentity, error) {
		return &TailscaleIdentity{Login: "alice@example.com"}, nil
	}
	var out bytes.Buffer
	in := `{"protocol":1,"app":"../../etc","destination":"production","verb":"hello"}` + "\n"
	code := Serve(context.Background(), Options{Network: NetworkTailscale, Via: ViaTailscale, Whois: whois, Getenv: tsEnv("100.64.1.1"),
		Self: okSelf,
		In:   strings.NewReader(in), Out: &out, HostFor: func(string) (remote.Host, error) { return &fakeHost{}, nil }})
	if code == 0 || !strings.Contains(out.String(), "invalid App name") {
		t.Fatalf("code %d out %s", code, out.String())
	}
	if _, err := os.Stat(filepath.Join(release.Root, "gate-audit.log")); err != nil {
		t.Fatalf("server audit: %v", err)
	}
}

// TestServeRefusesTailscaleSSHSessions: a request whose process ancestry
// includes tailscaled came through Tailscale SSH (a shell), not OpenSSH,
// and is refused on public and tailnet Gates alike.
func TestServeRefusesTailscaleSSHSessions(t *testing.T) {
	setup(t, "")
	os.MkdirAll(release.AppDir("shop", "production"), 0o700)
	viaTS := func() ([]string, error) { return []string{"sudo", "sh", "tailscaled", "tailscaled", "systemd"}, nil }
	viaSSHD := func() ([]string, error) { return []string{"sudo", "sh", "sshd-session", "sshd", "systemd"}, nil }
	public := Options{Member: "alice", Key: "SHA256:k", Getenv: tsEnv("203.0.113.9")}
	o := public
	o.Ancestors = viaTS
	if code, f := serveTailscale(t, o, VerbHello); code != ExitDenied || !strings.Contains(f.Error.Message, "came through Tailscale SSH") || !strings.Contains(f.Error.Hint, "autogroup:nonroot") {
		t.Fatalf("public via Tailscale SSH: %d %+v", code, f.Error)
	}
	o.Ancestors = viaSSHD
	if code, f := serveTailscale(t, o, VerbHello); code != 0 {
		t.Fatalf("public via sshd: %d %+v", code, f.Error)
	}
	// Unreadable ancestry is not a refusal.
	o.Ancestors = func() ([]string, error) { return nil, errors.New("no /proc") }
	if code, f := serveTailscale(t, o, VerbHello); code != 0 {
		t.Fatalf("unreadable ancestry: %d %+v", code, f.Error)
	}
	if _, err := ProcAncestors(); err != nil {
		t.Fatalf("ProcAncestors: %v", err)
	}
}
