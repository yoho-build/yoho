//go:build !notsnet

package cli

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tailscale.com/net/netns"
	"tailscale.com/tailcfg"
	"tailscale.com/tstest/integration"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/logger"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/tsnode"
	"github.com/yoho-build/yoho/internal/ui"
)

// testTailnet runs tailscale.com's test control server and a local DERP,
// in-process. Every untagged node belongs to one user.
func testTailnet(t *testing.T) string {
	t.Helper()
	netns.SetEnabled(false)
	t.Cleanup(func() { netns.SetEnabled(true) })
	derpMap := integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1")
	control := &testcontrol.Server{
		DERPMap:          derpMap,
		DNSConfig:        &tailcfg.DNSConfig{Proxied: true},
		MagicDNSDomain:   "tail-scale.ts.net",
		AllNodesSameUser: true,
		// Non-nil: nodes get the tags they advertise.
		TagOwners: map[string][]string{},
		AllOnline: true,
		Logf:      logger.Discard,
	}
	control.HTTPTestServer = httptest.NewUnstartedServer(control)
	control.HTTPTestServer.Start()
	t.Cleanup(control.HTTPTestServer.Close)
	return control.HTTPTestServer.URL
}

// testNode starts an ephemeral in-memory node on the test tailnet.
func testNode(t *testing.T, ctx context.Context, controlURL, hostname string, tags ...string) (*tsnode.Node, *tsnode.Status) {
	t.Helper()
	n, err := tsnode.New(tsnode.Config{Dir: filepath.Join(t.TempDir(), hostname), Hostname: hostname, Tags: tags, Ephemeral: true, Memory: true, ControlURL: controlURL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	st, err := n.Up(ctx, nil)
	if err != nil {
		t.Fatalf("%s up: %v", hostname, err)
	}
	return n, st
}

// integrationHost is a Host on which every command fails: the hello verb
// needs nothing from the Server for this test.
type integrationHost struct{}

func (integrationHost) Name() string { return "web-1" }
func (integrationHost) Run(context.Context, remote.Cmd) error {
	return errors.New("no commands in this test")
}
func (integrationHost) Output(context.Context, remote.Cmd) (string, error) {
	return "", errors.New("no commands in this test")
}
func (integrationHost) WriteFile(context.Context, string, []byte, os.FileMode, bool) error {
	return errors.New("no files in this test")
}
func (integrationHost) ReadFile(context.Context, string, bool) ([]byte, error) {
	return nil, os.ErrNotExist
}
func (integrationHost) Close() error { return nil }

// TestTsnetGateIntegration runs a real tsnet Gate node and Member nodes on
// an in-process test tailnet: the Gate identifies each Member with WhoIs,
// matches members.yml selectors, and answers hello through the same frame
// protocol the CLI reads; the CLI dials the Gate by its tailnet hostname.
func TestTsnetGateIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("starts several tailnet nodes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	controlURL := testTailnet(t)

	oldRoot := release.Root
	release.Root = t.TempDir()
	t.Cleanup(func() { release.Root = oldRoot })
	os.MkdirAll(release.AppDir("shop", "production"), 0o700)
	os.MkdirAll(release.AccessDir("shop", "production"), 0o700)
	os.WriteFile(filepath.Join(release.AccessDir("shop", "production"), "members.yml"), []byte("members:\n"+
		"  alice: {verbs: [deploy, logs, releases, ps], tailscale: user-123@fake-control.example.net}\n"+
		"  ci: {verbs: [deploy], tailscale_tag: tag:yoho-ci}\n"), 0o600)

	gateNode, gateSt := testNode(t, ctx, controlURL, "yoho-gate-web-1", "tag:yoho-gate")
	if strings.Join(gateSt.Tags, ",") != "tag:yoho-gate" || gateSt.NodeID == "" {
		t.Fatalf("gate node status %+v", gateSt)
	}
	ln, err := gateNode.Listen(":7022")
	if err != nil {
		t.Fatal(err)
	}
	srv := &gate.TsnetServer{Peer: tsnetPeer{n: gateNode, tag: "tag:yoho-gate"}, Listener: ln, Logf: t.Logf,
		Handle: func(ctx context.Context, conn net.Conn, h *gate.TsnetHandoff) {
			defer conn.Close()
			gate.Serve(ctx, gate.Options{
				Version: "test", In: conn, Out: conn, Network: gate.NetworkTsnet, Via: gate.ViaTsnet,
				Tailscale: &h.Identity, Client: h.Client, Getenv: func(string) string { return "" },
				HostFor: func(string) (remote.Host, error) { return integrationHost{}, nil },
			})
		}}
	sctx, stop := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(sctx) }()
	t.Cleanup(func() { stop(); <-served })

	// hello as the CLI sends it, through the Member's own node: the CLI
	// finds the Gate among the node's peers by name and tag and dials
	// that peer's tailnet address.
	dest := config.Destination{Servers: []string{"web-1"}, Access: "scoped", GateNetwork: "tsnet"}
	hello := func(path tailnetPath, dest config.Destination) (*gate.HelloResult, error) {
		old := tsnetPathOverride
		tsnetPathOverride = path
		defer func() { tsnetPathOverride = old }()
		a := &app{g: &globals{}, ui: ui.Discard(), destName: "production",
			cfg:  &config.Config{App: "shop", Servers: map[string]config.Server{"web-1": {SSH: "deploy@203.0.113.7"}}},
			dest: dest}
		g, _, err := a.openGate()
		if err != nil {
			return nil, err
		}
		if g.Target() != a.tsnetGateAddr() {
			t.Fatalf("target %s", g.Target())
		}
		var h gate.HelloResult
		var last error
		// The first packets may race the nodes' DERP handshake, and a new
		// node may not see its peers yet.
		for range 20 {
			if last = g.Call(ctx, gate.VerbHello, nil, nil, nil, &h); last == nil || !remote.IsDisconnect(last) {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		return &h, last
	}

	// An untagged node with the Gate's name is never taken for the Gate.
	testNode(t, ctx, controlURL, "yoho-gate-web-1")
	userNode, _ := testNode(t, ctx, controlURL, "alice-laptop")
	h, err := hello(userNode, dest)
	if err != nil || h.Member != "alice" || len(h.Verbs) != 4 {
		t.Fatalf("alice: %+v %v", h, err)
	}
	// The embedded node never dials outside its own network stack: an
	// address that is not a tailnet peer's is refused, not dialed on the
	// host's routing table.
	local, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	if c, err := userNode.Dial(ctx, local.Addr().String()); err == nil || !strings.Contains(err.Error(), "own network stack") {
		if c != nil {
			c.Close()
		}
		t.Fatalf("non-tailnet dial: %v", err)
	}
	ciNode, _ := testNode(t, ctx, controlURL, "yoho-ci", "tag:yoho-ci")
	if h, err = hello(ciNode, dest); err != nil || h.Member != "ci" {
		t.Fatalf("ci: %+v %v", h, err)
	}
	otherNode, _ := testNode(t, ctx, controlURL, "stranger", "tag:other")
	var ge *remote.GateError
	if _, err = hello(otherNode, dest); !errors.As(err, &ge) || ge.Code != "denied" || !strings.Contains(ge.Message, "tag:other on stranger") || !strings.Contains(ge.Message, "is not a Member here") {
		t.Fatalf("stranger: %v", err)
	}
	// A Gate without the expected tag is refused by the CLI, fail closed.
	wrongTag := dest
	wrongTag.GateTsnetTag = "tag:other-gate"
	if _, err = hello(userNode, wrongTag); err == nil || !strings.Contains(err.Error(), "does not carry tag:other-gate") || !remote.IsDialError(err) {
		t.Fatalf("wrong tag: %v", err)
	}

	// The Gate's own node (a local process using its tsnet node, say) is
	// refused before any Gate process starts.
	if _, err = hello(mixedPath{peers: userNode, dial: gateNode}, dest); !errors.As(err, &ge) || !strings.Contains(ge.Message, "came from the Gate's own node") {
		t.Fatalf("own node: %v", err)
	}

	// A serve whose node lacks its configured tag refuses every
	// connection (here a second listener configured for tag:wrong).
	ln2, err := gateNode.Listen(":7023")
	if err != nil {
		t.Fatal(err)
	}
	srv2 := &gate.TsnetServer{Peer: tsnetPeer{n: gateNode, tag: "tag:wrong"}, Listener: ln2, Logf: t.Logf}
	go srv2.Serve(sctx)
	other := dest
	other.GateAddress = "yoho-gate-web-1:7023"
	if _, err = hello(userNode, other); !errors.As(err, &ge) || !strings.Contains(ge.Message, "does not carry tag:wrong") {
		t.Fatalf("untagged serve: %v", err)
	}

	b, err := os.ReadFile(gate.AuditPath("shop", "production"))
	if err != nil {
		t.Fatal(err)
	}
	log := string(b)
	for _, want := range []string{`"member":"alice"`, `"login":"user-123@fake-control.example.net"`, `"member":"ci"`, `"tags":["tag:yoho-ci"]`, `"tags":["tag:other"]`, `"via":"tsnet"`} {
		if !strings.Contains(log, want) {
			t.Errorf("audit lacks %s:\n%s", want, log)
		}
	}
	if strings.Count(log, `"client":"100.`) != 3 {
		t.Errorf("audit clients:\n%s", log)
	}
}

// mixedPath lists peers as one node sees them and dials from another.
type mixedPath struct{ peers, dial *tsnode.Node }

func (m mixedPath) Peers(ctx context.Context) ([]tsnode.Peer, error) { return m.peers.Peers(ctx) }
func (m mixedPath) Dial(ctx context.Context, addr string) (net.Conn, error) {
	return m.dial.Dial(ctx, addr)
}
func (m mixedPath) WhoIs(ctx context.Context, addr string) (*tsnode.Identity, error) {
	return m.dial.WhoIs(ctx, addr)
}
