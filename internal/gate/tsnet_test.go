package gate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// handoffChildArg makes the test binary act as `yoho gate --via tsnet`
// (see TestMain): os.Args = [bin, handoffChildArg, root, parentPID, ...].
const handoffChildArg = "yoho-gate-handoff-child"

func TestMain(m *testing.M) {
	if len(os.Args) >= 4 && os.Args[1] == handoffChildArg {
		os.Exit(handoffChild(os.Args[2], os.Args[3], os.Args[4:]))
	}
	os.Exit(m.Run())
}

// handoffChild does what `yoho gate --via tsnet` does: read the identity
// from descriptor 3, then Serve. Its extra arguments and environment are
// ignored, like the real Gate's. The parent check is the real one where
// /proc exists (same uid as the parent instead of root); elsewhere it
// checks the parent pid the test passed.
func handoffChild(root, ppid string, _ []string) int {
	release.Root = root
	HandoffParentCheck = func() error {
		if _, err := os.Stat("/proc/self/exe"); err == nil {
			return checkHandoffParent(os.Getppid(), os.Geteuid())
		}
		if strconv.Itoa(os.Getppid()) != ppid {
			return errors.New("not started by the test")
		}
		return nil
	}
	h, err := ReadHandoff(os.NewFile(HandoffFD, "handoff"))
	if err != nil {
		remote.NewFrameWriter(os.Stdout).Fail(gateError(denied("handoff: "+err.Error(), "")))
		return ExitDenied
	}
	return Serve(context.Background(), Options{
		Version: "test", In: os.Stdin, Out: os.Stdout, Network: NetworkTsnet, Via: ViaTsnet,
		Tailscale: &h.Identity, Client: h.Client,
		HostFor: func(string) (remote.Host, error) { return &fakeHost{}, nil },
	})
}

func TestTsnetHostname(t *testing.T) {
	for in, want := range map[string]string{
		"web-1":                       "yoho-gate-web-1",
		"Web_1.Prod":                  "yoho-gate-web-1-prod",
		"--x--":                       "yoho-gate-x",
		"":                            "yoho-gate",
		"ünïcode":                     "yoho-gate-n-code",
		"a" + strings.Repeat("b", 80): "yoho-gate-a" + strings.Repeat("b", 52),
	} {
		got := TsnetHostname(in)
		if got != want || ValidTsnetHostname(got) != nil {
			t.Errorf("%q: got %q (valid %v), want %q", in, got, ValidTsnetHostname(got), want)
		}
	}
	for _, bad := range []string{"", "-x", "x-", "UPPER", "a.b", "a b", strings.Repeat("a", 64)} {
		if ValidTsnetHostname(bad) == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

// serveTsnet runs one request through Serve as `yoho gate --via tsnet`
// does after reading the handoff.
func serveTsnet(t *testing.T, id *TailscaleIdentity, verb string) (int, remote.GateFrame) {
	t.Helper()
	o := Options{Network: NetworkTsnet, Via: ViaTsnet, Tailscale: id, Client: "100.64.1.9"}
	o.Getenv = func(string) string { return "" }
	return serveTailscale(t, o, verb)
}

func TestServeTsnet(t *testing.T) {
	setup(t, tsMembers)
	os.MkdirAll(release.AppDir("shop", "production"), 0o700)

	code, f := serveTsnet(t, &TailscaleIdentity{Login: "Alice@Example.com", Node: "laptop.tail.ts.net", NodeID: "nA"}, VerbHello)
	if code != 0 || f.Error != nil {
		t.Fatalf("alice: %d %+v", code, f.Error)
	}
	var hello HelloResult
	json.Unmarshal(f.Result, &hello)
	if hello.Member != "alice" {
		t.Fatalf("hello %+v", hello)
	}
	e := lastAudit(t)
	if e.Member != "alice" || e.Via != "tsnet" || e.Client != "100.64.1.9" || e.Key != "" || e.Tailscale == nil || e.Tailscale.NodeID != "nA" || e.Tailscale.Node != "laptop.tail.ts.net" {
		t.Fatalf("audit %+v %+v", e, e.Tailscale)
	}
	b, _ := os.ReadFile(AuditPath("shop", "production"))
	if !strings.Contains(string(b), `"client":"100.64.1.9","via":"tsnet","tailscale":{"login":"Alice@Example.com","node":"laptop.tail.ts.net","node_id":"nA"}`) {
		t.Fatalf("audit line: %s", b)
	}

	// A tagged CI node, by tag; its verbs still apply.
	ci := &TailscaleIdentity{Node: "runner", NodeID: "nB", Tags: []string{"tag:yoho-ci"}}
	if code, f = serveTsnet(t, ci, VerbHello); code != 0 {
		t.Fatalf("ci: %+v", f.Error)
	}
	if e = lastAudit(t); e.Member != "ci" || e.Via != "tsnet" || strings.Join(e.Tailscale.Tags, ",") != "tag:yoho-ci" {
		t.Fatalf("ci audit %+v", e)
	}
	if code, f = serveTsnet(t, ci, VerbPS); code != ExitDenied || !strings.Contains(f.Error.Message, "ci may not ps") {
		t.Fatalf("ci ps: %d %+v", code, f.Error)
	}

	for name, tc := range map[string]struct {
		id   *TailscaleIdentity
		want string
	}{
		"untagged login that matches no Member": {&TailscaleIdentity{Login: "mallory@example.com", NodeID: "nC"}, "is not a Member here"},
		"tagged node ignores its login":         {&TailscaleIdentity{Login: "alice@example.com", NodeID: "nE", Tags: []string{"tag:other"}}, "is not a Member here"},
		"ambiguous tag":                         {&TailscaleIdentity{NodeID: "nD", Tags: []string{"tag:dup"}}, "matches several Members"},
		"no identity handed over":               {nil, "no tailnet identity"},
	} {
		code, f := serveTsnet(t, tc.id, VerbHello)
		if code != ExitDenied || f.Error == nil || f.Error.Code != "denied" || !strings.Contains(f.Error.Message, tc.want) {
			t.Errorf("%s: %d %+v", name, code, f.Error)
			continue
		}
		e := lastAudit(t)
		if e.Exit != ExitDenied || e.Member != "" {
			t.Errorf("%s: audit %+v", name, e)
		}
		if tc.id != nil && (e.Via != "tsnet" || e.Tailscale == nil || e.Tailscale.NodeID != tc.id.NodeID) {
			t.Errorf("%s: refused identity not audited: %+v", name, e)
		}
	}
}

func TestCheckNetworkTsnet(t *testing.T) {
	id := &TailscaleIdentity{Login: "alice@example.com", NodeID: "nA"}
	for name, tc := range map[string]struct {
		o    Options
		want string
	}{
		"tsnet run on a public Gate":     {Options{Network: NetworkPublic, Via: ViaTsnet, Tailscale: id}, "not a tsnet Gate"},
		"tsnet run on a tailnet Gate":    {Options{Network: NetworkTailscale, Via: ViaTsnet, Tailscale: id}, "not a tsnet Gate"},
		"forced command on a tsnet Gate": {Options{Network: NetworkTsnet, Member: "alice"}, "only through its own tailnet node"},
		"sshd tailnet run on tsnet Gate": {Options{Network: NetworkTsnet, Via: ViaTailscale}, "not a tailnet Gate"},
	} {
		if err := checkNetwork(tc.o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := checkNetwork(Options{Network: NetworkTsnet, RolloutWorker: true, Member: "alice"}); err != nil {
		t.Fatalf("rollout worker: %v", err)
	}
	if err := checkNetwork(Options{Network: NetworkTsnet, Via: ViaTsnet}); err != nil {
		t.Fatalf("tsnet: %v", err)
	}
}

func TestRolloutWorkerTakesIdentityFromState(t *testing.T) {
	setup(t, tsMembers)
	os.MkdirAll(release.AppDir("shop", "production"), 0o700)
	os.MkdirAll(rolloutDir("shop", "production"), 0o700)
	line, _ := remote.EncodeGateRequest("shop", "production", VerbHello, nil)
	os.WriteFile(rolloutRequestPath("shop", "production"), line, 0o600)
	id := &TailscaleIdentity{Node: "runner", NodeID: "nB", Tags: []string{"tag:yoho-ci"}}
	if err := writeRolloutState("shop", "production", &rolloutState{ID: "r1", Verb: VerbHello, Member: "ci", Tailscale: id, Client: "100.64.1.2", Status: rolloutStatusRunning}); err != nil {
		t.Fatal(err)
	}
	// Forged arguments name another Member and identity; the state wins.
	o := Options{Network: NetworkTsnet, Member: "alice", Tailscale: &TailscaleIdentity{Login: "alice@example.com"}, Version: "test",
		HostFor: func(string) (remote.Host, error) { return &fakeHost{}, nil }, Getenv: func(string) string { return "" }}
	if code := RunWorker(context.Background(), o, "shop", "production"); code != 0 {
		b, _ := os.ReadFile(rolloutLogPath("shop", "production"))
		t.Fatalf("worker exit %d: %s", code, b)
	}
	e := lastAudit(t)
	if e.Member != "ci" || e.Via != "tsnet" || e.Client != "100.64.1.2" || e.Tailscale == nil || e.Tailscale.NodeID != "nB" {
		t.Fatalf("audit %+v %+v", e, e.Tailscale)
	}
}

func TestReadHandoff(t *testing.T) {
	old := HandoffParentCheck
	t.Cleanup(func() { HandoffParentCheck = old })
	HandoffParentCheck = func() error { return nil }
	pipe := func(s string) *os.File {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		go func() { io.WriteString(w, s); w.Close() }()
		t.Cleanup(func() { r.Close() })
		return r
	}
	h, err := ReadHandoff(pipe(`{"version":1,"client":"100.64.1.2","identity":{"login":"alice@example.com","node":"laptop","node_id":"nA"}}`))
	if err != nil || h.Identity.Login != "alice@example.com" || h.Client != "100.64.1.2" || h.Identity.NodeID != "nA" {
		t.Fatalf("%+v %v", h, err)
	}
	for name, in := range map[string]string{
		"not json":      "nope",
		"wrong version": `{"version":2,"identity":{"login":"a"}}`,
		"no identity":   `{"version":1,"identity":{}}`,
		"unknown field": `{"version":1,"member":"alice","identity":{"login":"a"}}`,
		"bad client":    `{"version":1,"client":"x","identity":{"login":"a"}}`,
		"too large":     `{"version":1,"identity":{"login":"` + strings.Repeat("a", maxHandoff) + `"}}`,
	} {
		if _, err := ReadHandoff(pipe(in)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	// A regular file (or anything not a pipe) is refused before reading.
	f, _ := os.CreateTemp(t.TempDir(), "handoff")
	f.WriteString(`{"version":1,"identity":{"login":"alice@example.com"}}`)
	f.Seek(0, 0)
	if _, err := ReadHandoff(f); err == nil || !strings.Contains(err.Error(), "not a pipe") {
		t.Fatalf("file: %v", err)
	}
	if _, err := ReadHandoff(nil); err == nil {
		t.Fatal("nil: want error")
	}
	// The parent check runs before anything is read.
	HandoffParentCheck = func() error { return errors.New("parent is sh") }
	if _, err := ReadHandoff(pipe(`{"version":1,"identity":{"login":"alice@example.com"}}`)); err == nil || !strings.Contains(err.Error(), "parent is sh") {
		t.Fatalf("parent: %v", err)
	}
	// A pipe nobody writes or closes times out.
	HandoffParentCheck = func() error { return nil }
	oldTimeout := handoffTimeout
	handoffTimeout = 50 * time.Millisecond
	t.Cleanup(func() { handoffTimeout = oldTimeout })
	r, w, _ := os.Pipe()
	defer w.Close()
	defer r.Close()
	if _, err := ReadHandoff(r); err == nil || !strings.Contains(err.Error(), "no identity handoff within") {
		t.Fatalf("stalled: %v", err)
	}
}

func TestVerifyHandoffParentRefusesNonRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}
	if err := verifyHandoffParent(); err == nil || !strings.Contains(err.Error(), "must run as root") {
		t.Fatalf("got %v", err)
	}
}

// gateClient sends one request on conn and returns the final frame.
func gateClient(t *testing.T, conn net.Conn, verb string) remote.GateFrame {
	t.Helper()
	line, _ := remote.EncodeGateRequest("shop", "production", verb, nil)
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := conn.Write(line); err != nil {
		t.Fatal(err)
	}
	var last remote.GateFrame
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		var f remote.GateFrame
		if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
			t.Fatalf("frame %q: %v", sc.Text(), err)
		}
		last = f
		if f.Result != nil || f.Error != nil {
			break
		}
	}
	return last
}

// TestForkGateHandoff runs the Gate as a child process the way ForkGate
// does: connection on stdin and stdout, identity on descriptor 3, a fixed
// environment. Neither the child's arguments nor the environment can
// carry an identity.
func TestForkGateHandoff(t *testing.T) {
	setup(t, tsMembers)
	os.MkdirAll(release.AppDir("shop", "production"), 0o700)
	t.Setenv("YOHO_TAILSCALE_LOGIN", "alice@example.com") // not passed to the child
	run := func(id TailscaleIdentity, extra ...string) remote.GateFrame {
		t.Helper()
		srv, cli := net.Pipe()
		args := append([]string{handoffChildArg, release.Root, strconv.Itoa(os.Getpid())}, extra...)
		var stderr bytes.Buffer
		errc := make(chan error, 1)
		go func() {
			errc <- RunGateProcess(os.Args[0], args, srv, &TsnetHandoff{Version: handoffVersion, Client: "100.64.1.2", Identity: id}, &stderr)
		}()
		f := gateClient(t, cli, VerbHello)
		cli.Close()
		if err := <-errc; err != nil {
			t.Fatalf("RunGateProcess: %v (%s)", err, stderr.String())
		}
		return f
	}
	f := run(TailscaleIdentity{Node: "runner", NodeID: "nB", Tags: []string{"tag:yoho-ci"}}, "--member", "alice", "--tailscale-identity", `{"login":"alice@example.com"}`)
	if f.Error != nil {
		t.Fatalf("ci: %+v", f.Error)
	}
	var hello HelloResult
	json.Unmarshal(f.Result, &hello)
	if hello.Member != "ci" {
		t.Fatalf("forged argv chose the Member: %+v", hello)
	}
	if e := lastAudit(t); e.Member != "ci" || e.Via != "tsnet" || e.Client != "100.64.1.2" {
		t.Fatalf("audit %+v", e)
	}
	f = run(TailscaleIdentity{Login: "mallory@example.com", NodeID: "nC"})
	if f.Error == nil || !strings.Contains(f.Error.Message, "is not a Member here") {
		t.Fatalf("mallory: %+v", f)
	}
}

// TestHandoffRefusedFromAnotherParent: a local user who starts the Gate
// with their own pipe on descriptor 3 (here through sh) is refused by the
// parent check. Needs /proc (Linux).
func TestHandoffRefusedFromAnotherParent(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc")
	}
	setup(t, tsMembers)
	os.MkdirAll(release.AppDir("shop", "production"), 0o700)
	r, w, _ := os.Pipe()
	go func() {
		fmt.Fprint(w, `{"version":1,"identity":{"login":"alice@example.com","node_id":"nA"}}`)
		w.Close()
	}()
	line, _ := remote.EncodeGateRequest("shop", "production", VerbHello, nil)
	// `; :` keeps sh as the parent instead of exec'ing the child.
	cmd := exec.Command("/bin/sh", "-c", `"$0" "$@"; :`, os.Args[0], handoffChildArg, release.Root, strconv.Itoa(os.Getpid()))
	cmd.Stdin = bytes.NewReader(line)
	cmd.ExtraFiles = []*os.File{r}
	out, _ := cmd.Output()
	if !strings.Contains(string(out), "not started by `yoho gate serve`") {
		t.Fatalf("got %s", out)
	}
	if _, err := os.Stat(AuditPath("shop", "production")); err == nil {
		if e := lastAudit(t); e.Member != "" {
			t.Fatalf("served: %+v", e)
		}
	}
}

// fakePeer is a TsnetPeer whose answers the test sets.
type fakePeer struct {
	mu      sync.Mutex
	self    string
	selfErr error
	whois   func(remoteAddr string) (*TailscaleIdentity, error)
}

func (p *fakePeer) WhoIs(_ context.Context, remoteAddr string) (*TailscaleIdentity, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.whois(remoteAddr)
}

func (p *fakePeer) setWhois(f func(string) (*TailscaleIdentity, error)) {
	p.mu.Lock()
	p.whois = f
	p.mu.Unlock()
}

func (p *fakePeer) SelfNodeID(context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.self, p.selfErr
}

func lastServerAudit(t *testing.T) AuditEntry {
	t.Helper()
	b, err := os.ReadFile(ServerAuditPath())
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var e AuditEntry
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestTsnetServer(t *testing.T) {
	setup(t, tsMembers)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	peer := &fakePeer{self: "nSelf"}
	handled := make(chan *TsnetHandoff, 4)
	unblock := make(chan struct{})
	srv := &TsnetServer{Peer: peer, Listener: ln, MaxConns: 1, Handle: func(_ context.Context, conn net.Conn, h *TsnetHandoff) {
		handled <- h
		<-unblock
		remote.NewFrameWriter(conn).Result(map[string]string{"member": "ok"})
		conn.Close()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	dial := func() net.Conn {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	refused := func(name, want string) {
		t.Helper()
		// The previous refusal may still hold the one slot for a moment
		// after its client read the answer: "busy" is retried.
		var f remote.GateFrame
		for range 100 {
			c := dial()
			f = gateClient(t, c, VerbHello)
			c.Close()
			if f.Error == nil || !strings.Contains(f.Error.Message, "busy") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if f.Error == nil || f.Error.Code != "denied" || !strings.Contains(f.Error.Message, want) {
			t.Errorf("%s: %+v", name, f)
		}
		if e := lastServerAudit(t); e.Via != "tsnet" || e.Exit != ExitDenied || e.Client != "127.0.0.1" || !strings.Contains(e.Error, want) {
			t.Errorf("%s: audit %+v", name, e)
		}
	}
	peer.setWhois(func(string) (*TailscaleIdentity, error) { return nil, errors.New("no peer") })
	refused("whois fails", "cannot identify 127.0.0.1: no peer")
	peer.setWhois(func(string) (*TailscaleIdentity, error) {
		return &TailscaleIdentity{Login: "alice@example.com", NodeID: "nSelf"}, nil
	})
	refused("own node", "came from the Gate's own node")
	peer.setWhois(func(string) (*TailscaleIdentity, error) { return &TailscaleIdentity{Login: "alice@example.com"}, nil })
	refused("no node ID", "has no ID")
	peer.setWhois(func(string) (*TailscaleIdentity, error) { return &TailscaleIdentity{NodeID: "nX"}, nil })
	refused("nobody", "neither a user nor tags")
	peer.mu.Lock()
	peer.selfErr = errors.New("NeedsLogin")
	peer.mu.Unlock()
	refused("node not up", "cannot read the Gate's own tailnet node")
	peer.mu.Lock()
	peer.selfErr = nil
	peer.whois = func(addr string) (*TailscaleIdentity, error) {
		return &TailscaleIdentity{Login: "alice@example.com", Node: "laptop", NodeID: "nA"}, nil
	}
	peer.mu.Unlock()

	// The last refusal may still hold the one slot: retry a busy c1.
	line, _ := remote.EncodeGateRequest("shop", "production", VerbHello, nil)
	var c1 net.Conn
	var h *TsnetHandoff
	for range 100 {
		c1 = dial()
		c1.Write(line)
		select {
		case h = <-handled:
		case <-time.After(200 * time.Millisecond):
			c1.Close()
			continue
		}
		break
	}
	if h == nil {
		t.Fatal("c1 never handled")
	}
	defer c1.Close()
	if h.Version != handoffVersion || h.Client != "127.0.0.1" || h.Identity.Login != "alice@example.com" || h.Identity.NodeID != "nA" {
		t.Fatalf("handoff %+v", h)
	}
	// MaxConns 1: a second connection meanwhile is refused as busy.
	c2 := dial()
	if f := gateClient(t, c2, VerbHello); f.Error == nil || !strings.Contains(f.Error.Message, "busy") {
		t.Fatalf("busy: %+v", f)
	}
	c2.Close()
	close(unblock)
	sc := bufio.NewScanner(c1)
	if !sc.Scan() || !strings.Contains(sc.Text(), `"member":"ok"`) {
		t.Fatalf("result: %q", sc.Text())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

func TestTsnetServerPerNodeCap(t *testing.T) {
	setup(t, tsMembers)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	peer := &fakePeer{self: "nSelf"}
	peer.setWhois(func(string) (*TailscaleIdentity, error) {
		return &TailscaleIdentity{Login: "mallory@example.com", NodeID: "nM"}, nil
	})
	held := make(chan struct{})
	unblock := make(chan struct{})
	srv := &TsnetServer{Peer: peer, Listener: ln, MaxPerNode: 1, Handle: func(_ context.Context, conn net.Conn, _ *TsnetHandoff) {
		held <- struct{}{}
		<-unblock
		conn.Close()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Serve(ctx)
	c1, _ := net.Dial("tcp", ln.Addr().String())
	defer c1.Close()
	<-held
	c2, _ := net.Dial("tcp", ln.Addr().String())
	defer c2.Close()
	if f := gateClient(t, c2, VerbHello); f.Error == nil || !strings.Contains(f.Error.Message, "too many connections from 127.0.0.1") {
		t.Fatalf("second connection from one node: %+v", f)
	}
	close(unblock)
}

// A client that connects and sends nothing does not hold a Gate process
// past the request header timeout.
func TestRunGateProcessHeaderTimeout(t *testing.T) {
	setup(t, tsMembers)
	old := RequestHeaderTimeout
	RequestHeaderTimeout = 100 * time.Millisecond
	t.Cleanup(func() { RequestHeaderTimeout = old })
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	cli, _ := net.Dial("tcp", ln.Addr().String())
	defer cli.Close()
	srv, _ := ln.Accept()
	errc := make(chan error, 1)
	go func() {
		errc <- RunGateProcess(os.Args[0], []string{handoffChildArg, release.Root, strconv.Itoa(os.Getpid())}, srv,
			&TsnetHandoff{Version: handoffVersion, Identity: TailscaleIdentity{Login: "alice@example.com", NodeID: "nA"}}, io.Discard)
	}()
	select {
	case <-errc:
	case <-time.After(10 * time.Second):
		t.Fatal("silent client held the Gate")
	}
}

// A client that stops reading is cut off after OutputStallTimeout.
func TestCopyWithProgressStall(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	err := copyWithProgress(a, strings.NewReader(strings.Repeat("x", 1<<20)), 50*time.Millisecond)
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("got %v", err)
	}
}

func TestRootCallerCheck(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if err := checkRootCaller(env(nil), 0, 0, "yoho gate serve"); err != nil {
		t.Fatalf("detached worker: %v", err)
	}
	for name, c := range map[string]struct {
		env       map[string]string
		uid, euid int
	}{
		"sudo":        {map[string]string{"SUDO_USER": "yoho-gate"}, 0, 0},
		"sudo uid":    {map[string]string{"SUDO_UID": "998"}, 0, 0},
		"not root":    {nil, 1000, 1000},
		"setuid euid": {nil, 1000, 0},
	} {
		for _, what := range []string{"yoho gate serve", "a tsnet Gate rollout worker"} {
			if err := checkRootCaller(env(c.env), c.uid, c.euid, what); err == nil || !strings.HasPrefix(err.Error(), what) {
				t.Errorf("%s, %s: %v", name, what, err)
			}
		}
	}
}
