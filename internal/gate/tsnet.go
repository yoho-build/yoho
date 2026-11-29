package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yoho-build/yoho/internal/remote"
)

// A tsnet Gate (ADR 0023): `yoho gate serve`, a root systemd unit, embeds
// its own Tailscale node and accepts Gate requests on one TCP port of that
// node. For each connection it asks the node who the peer is, refuses the
// Server's own node, and forks `yoho gate --via tsnet` with the connection
// on stdin and stdout and the verified identity on file descriptor 3.

const (
	// NetworkTsnet is a Gate served by its own embedded tailnet node.
	NetworkTsnet = "tsnet"
	// ViaTsnet is `yoho gate --via tsnet`, forked by `yoho gate serve`.
	ViaTsnet = "tsnet"
	// DefaultTsnetPort is the node's Gate port.
	DefaultTsnetPort = 7022
	// DefaultTsnetTag is the tag the node advertises.
	DefaultTsnetTag = "tag:yoho-gate"
	// TsnetStateDir is the node's state, root-owned 0700.
	TsnetStateDir = "/var/lib/yoho-gate-tsnet"
	// TsnetAuthKeyPath holds the auth key for the node's first login,
	// root-owned 0600; `yoho gate serve` removes it once the node is up.
	TsnetAuthKeyPath = "/etc/yoho/gate-tsnet.authkey"
	// TsnetConfigPath is `yoho gate serve`'s own settings (Yoho root,
	// hostname, port, tag, control URL). gate.json switches to tsnet only
	// once the node serves, so an OpenSSH Gate keeps working meanwhile.
	TsnetConfigPath = "/etc/yoho/gate-tsnet.json"
	// TsnetUnit is the systemd unit running `yoho gate serve`.
	TsnetUnit = "yoho-gate-tsnet.service"
	// TsnetHostnamePrefix starts the node's default hostname.
	TsnetHostnamePrefix = "yoho-gate-"
	// HandoffFD is the descriptor `yoho gate --via tsnet` reads the
	// identity from.
	HandoffFD = 3
	// DefaultMaxTsnetConns bounds concurrent Gate processes.
	DefaultMaxTsnetConns = 32
	// DefaultMaxTsnetPerNode bounds concurrent Gate processes per node.
	DefaultMaxTsnetPerNode = 4
)

// TsnetStatusPath is the status `yoho gate serve` keeps for install and
// doctor: backend state, login URL, node, tags, key expiry, listener.
var TsnetStatusPath = filepath.Join(TsnetStateDir, "status.json")

var tsnetHostRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidTsnetHostname checks a node hostname: one lowercase DNS label.
func ValidTsnetHostname(s string) error {
	if !tsnetHostRe.MatchString(s) {
		return fmt.Errorf("invalid tsnet hostname %q (one DNS label: lowercase letters, digits and dashes, at most 63)", s)
	}
	return nil
}

// TsnetHostname is the default node hostname for a Server: yoho-gate-
// and the Server name, lowercased, other characters as dashes.
func TsnetHostname(server string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(server) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	h := strings.Trim(TsnetHostnamePrefix+b.String(), "-")
	for strings.Contains(h, "--") {
		h = strings.ReplaceAll(h, "--", "-")
	}
	if len(h) > 63 {
		h = strings.TrimRight(h[:63], "-")
	}
	return h
}

// TsnetHandoff is what `yoho gate serve` hands the Gate process it forks
// for one connection, as one JSON object on descriptor 3 (a pipe). It is
// never in argv or the environment, which a local user could set.
type TsnetHandoff struct {
	Version  int               `json:"version"`
	Client   string            `json:"client,omitempty"` // peer address
	Identity TailscaleIdentity `json:"identity"`
}

const handoffVersion = 1

// maxHandoff bounds the handoff.
const maxHandoff = 64 << 10

// handoffTimeout bounds reading the handoff.
var handoffTimeout = 5 * time.Second

// HandoffParentCheck verifies that the process that started this one is
// `yoho gate serve`: this process runs as root, and its parent runs as root
// from the same executable. Tests replace it.
var HandoffParentCheck = verifyHandoffParent

// ReadHandoff reads the identity `yoho gate serve` passed on f (descriptor
// HandoffFD). It refuses unless f is a pipe and HandoffParentCheck passes,
// so neither a forged argument nor an environment variable nor a file can
// stand in for the identity tsnet verified.
func ReadHandoff(f *os.File) (*TsnetHandoff, error) {
	if f == nil {
		return nil, errors.New("no identity handoff (descriptor 3 is not open)")
	}
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("no identity handoff (descriptor %d: %v)", HandoffFD, err)
	}
	if fi.Mode()&os.ModeNamedPipe == 0 {
		return nil, fmt.Errorf("the identity handoff on descriptor %d is not a pipe", HandoffFD)
	}
	if err := HandoffParentCheck(); err != nil {
		return nil, err
	}
	type res struct {
		b   []byte
		err error
	}
	ch := make(chan res, 1)
	go func() {
		b, err := io.ReadAll(io.LimitReader(f, maxHandoff+1))
		ch <- res{b, err}
	}()
	var r res
	select {
	case r = <-ch:
	case <-time.After(handoffTimeout):
		return nil, errors.New("no identity handoff within " + handoffTimeout.String())
	}
	if r.err != nil {
		return nil, fmt.Errorf("identity handoff: %w", r.err)
	}
	if len(r.b) > maxHandoff {
		return nil, errors.New("identity handoff is too large")
	}
	var h TsnetHandoff
	dec := json.NewDecoder(bytes.NewReader(r.b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&h); err != nil {
		return nil, fmt.Errorf("identity handoff: %w", err)
	}
	if h.Version != handoffVersion {
		return nil, fmt.Errorf("identity handoff version %d, want %d", h.Version, handoffVersion)
	}
	if h.Identity.Login == "" && len(h.Identity.Tags) == 0 {
		return nil, errors.New("identity handoff names neither a login nor tags")
	}
	if h.Client != "" {
		if _, err := netip.ParseAddr(h.Client); err != nil {
			return nil, fmt.Errorf("identity handoff: client %q is not an address", h.Client)
		}
	}
	return &h, nil
}

// verifyHandoffParent: this process and its parent run as root, and the
// parent runs the same executable (`yoho gate serve`, possibly replaced on
// disk by an upgrade). It reads /proc and fails closed without it: a tsnet
// Gate runs only under systemd on Linux.
func verifyHandoffParent() error { return checkHandoffParent(os.Getppid(), 0) }

// checkHandoffParent checks that this process runs as uid and that its
// parent ppid runs as uid from the same executable.
func checkHandoffParent(ppid, uid int) error {
	if os.Geteuid() != uid {
		return errors.New("a tsnet Gate request must run as root, forked by `yoho gate serve`")
	}
	puid, err := procUID(ppid)
	if err != nil {
		return fmt.Errorf("cannot check the process that started this Gate: %v", err)
	}
	if puid != uid {
		return errors.New("this Gate was not started by `yoho gate serve` (parent is not root)")
	}
	self, err1 := os.Readlink("/proc/self/exe")
	parent, err2 := os.Readlink(fmt.Sprintf("/proc/%d/exe", ppid))
	if err1 != nil || err2 != nil {
		return errors.New("cannot read the executables of this Gate and its parent")
	}
	if strings.TrimSuffix(self, " (deleted)") != strings.TrimSuffix(parent, " (deleted)") {
		return errors.New("this Gate was not started by `yoho gate serve` (parent is " + filepath.Base(parent) + ")")
	}
	return nil
}

// procUID is the real uid of pid, from /proc/<pid>/status.
func procUID(pid int) (int, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, err
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "Uid:"); ok {
			f := strings.Fields(v)
			if len(f) == 0 {
				break
			}
			return strconv.Atoi(f[0])
		}
	}
	return 0, fmt.Errorf("/proc/%d/status has no Uid", pid)
}

// TsnetPeer is what the resident Gate needs from its node.
type TsnetPeer interface {
	// WhoIs names the owner of a connection's remote address ("ip:port").
	WhoIs(ctx context.Context, remoteAddr string) (*TailscaleIdentity, error)
	// SelfNodeID is the node's own stable ID ("" until it is logged in).
	SelfNodeID(ctx context.Context) (string, error)
}

// TsnetServer accepts Gate connections on the node's listener.
type TsnetServer struct {
	Peer     TsnetPeer
	Listener net.Listener
	// Handle serves one identified connection; it owns conn. Default:
	// ForkGate, which runs `yoho gate --via tsnet` for it.
	Handle func(ctx context.Context, conn net.Conn, h *TsnetHandoff)
	// MaxConns bounds connections served at once (default
	// DefaultMaxTsnetConns); more are refused as busy.
	MaxConns int
	// MaxPerNode bounds connections from one peer address at once
	// (default DefaultMaxTsnetPerNode). It is applied before a global slot
	// is taken, so one peer cannot hold every slot.
	MaxPerNode   int
	WhoisTimeout time.Duration
	Now          func() time.Time
	Logf         func(format string, args ...any)

	mu       sync.Mutex
	perPeer  map[string]int
	busy     int       // busy refusals not logged yet
	busyLog  time.Time // last busy log line
	sem      chan struct{}
	replying chan struct{} // bounds goroutines answering busy refusals
}

// Serve accepts connections until the listener closes or ctx ends.
func (s *TsnetServer) Serve(ctx context.Context) error {
	if s.Handle == nil {
		s.Handle = ForkGate
	}
	if s.MaxConns <= 0 {
		s.MaxConns = DefaultMaxTsnetConns
	}
	if s.MaxPerNode <= 0 {
		s.MaxPerNode = DefaultMaxTsnetPerNode
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Logf == nil {
		s.Logf = func(string, ...any) {}
	}
	s.sem = make(chan struct{}, s.MaxConns)
	s.replying = make(chan struct{}, 16)
	go func() {
		<-ctx.Done()
		s.Listener.Close()
	}()
	// In-flight connections are not waited for on shutdown: they end when
	// the node closes, and a deploy's rollout runs on in its own session.
	for {
		conn, err := s.Listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		peer := remoteIP(conn)
		if !s.takePeer(peer) {
			s.busyRefuse(conn, "too many connections from "+peer)
			continue
		}
		select {
		case s.sem <- struct{}{}:
		default:
			s.releasePeer(peer)
			s.busyRefuse(conn, "the Gate is busy")
			continue
		}
		go func() {
			defer func() { <-s.sem }()
			defer s.releasePeer(peer)
			s.serveConn(ctx, conn)
		}()
	}
}

// remoteIP is the peer address of conn, without the port.
func remoteIP(conn net.Conn) string {
	if ap, err := netip.ParseAddrPort(conn.RemoteAddr().String()); err == nil {
		return ap.Addr().Unmap().String()
	}
	return conn.RemoteAddr().String()
}

func (s *TsnetServer) takePeer(peer string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.perPeer == nil {
		s.perPeer = map[string]int{}
	}
	if s.perPeer[peer] >= s.MaxPerNode {
		return false
	}
	s.perPeer[peer]++
	return true
}

func (s *TsnetServer) releasePeer(peer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.perPeer[peer]--; s.perPeer[peer] <= 0 {
		delete(s.perPeer, peer)
	}
}

// busyRefuse answers a connection over a limit. It is not audited, logs at
// most one line per minute, and answers from a bounded set of goroutines
// (beyond that the connection is just closed), so a flood costs neither
// disk nor unbounded memory.
func (s *TsnetServer) busyRefuse(conn net.Conn, why string) {
	s.mu.Lock()
	s.busy++
	if now := s.Now(); now.Sub(s.busyLog) >= time.Minute {
		s.Logf("refused %d connection(s) over the limits (last: %s)", s.busy, why)
		s.busy, s.busyLog = 0, now
	}
	s.mu.Unlock()
	select {
	case s.replying <- struct{}{}:
	default:
		conn.Close()
		return
	}
	go func() {
		defer func() { <-s.replying }()
		conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		remote.NewFrameWriter(conn).Fail(&remote.GateError{Message: why, Hint: "try again shortly", Code: "failed"})
		conn.Close()
	}()
}

// serveConn identifies the peer and hands the connection to Handle.
func (s *TsnetServer) serveConn(ctx context.Context, conn net.Conn) {
	remoteAddr := conn.RemoteAddr().String()
	client := remoteIP(conn)
	const hint = "the operator checks `yoho doctor` on the Server; the Gate refuses everyone while its node cannot identify peers"
	timeout := s.WhoisTimeout
	if timeout <= 0 {
		timeout = DefaultWhoisTimeout
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	self, err := s.Peer.SelfNodeID(wctx)
	if err != nil || self == "" {
		if err == nil {
			err = errors.New("the node is not logged in")
		}
		s.refuse(conn, nil, client, denied("cannot read the Gate's own tailnet node: "+err.Error(), hint))
		return
	}
	id, err := s.Peer.WhoIs(wctx, remoteAddr)
	if err != nil || id == nil {
		if err == nil {
			err = errors.New("no identity")
		}
		s.refuse(conn, nil, client, denied("cannot identify "+client+": "+err.Error(), hint))
		return
	}
	if id.NodeID == "" {
		s.refuse(conn, id, client, denied("cannot identify "+client+": the node has no ID", hint))
		return
	}
	if id.NodeID == self {
		s.refuse(conn, id, client, denied("connection from "+client+" came from the Gate's own node", "connect from your own device on the tailnet"))
		return
	}
	if id.Login == "" && len(id.Tags) == 0 {
		s.refuse(conn, id, client, denied("cannot identify "+client+": the node has neither a user nor tags", hint))
		return
	}
	s.Handle(ctx, conn, &TsnetHandoff{Version: handoffVersion, Client: client, Identity: *id})
}

// refuse audits the refusal in the Server's audit log (no request was
// read, so no App Destination is known), writes the error frame and closes
// conn. It runs in the connection's slot, so lingering is bounded too.
func (s *TsnetServer) refuse(conn net.Conn, id *TailscaleIdentity, client string, err error) {
	ge := gateError(err)
	code := ExitFailed
	if ge.Code == "denied" {
		code = ExitDenied
	}
	e := AuditEntry{Time: s.Now().UTC(), Client: client, Via: ViaTsnet, Tailscale: id, Exit: code, Error: truncate(ge.Message, 500)}
	if err := AppendAudit(ServerAuditPath(), e); err != nil {
		s.Logf("audit log: %v", err)
	}
	s.Logf("refused %s: %s", client, ge.Message)
	// Audited first, then answered: the refusal is on record before the
	// client can act on it.
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	remote.NewFrameWriter(conn).Fail(ge)
	lingerClose(conn, 2*time.Second)
}

// lingerClose half-closes conn, drains what the client still sends for up
// to d (so the close does not reset the connection and lose the frame just
// written), and closes it.
func lingerClose(conn net.Conn, d time.Duration) {
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
	conn.SetReadDeadline(time.Now().Add(d))
	io.Copy(io.Discard, io.LimitReader(conn, 16<<20))
	conn.Close()
}

// GateExecutable is the binary ForkGate runs (default: this one).
// On Linux a binary replaced on disk reads as "PATH (deleted)"; the path
// itself names the new binary.
var GateExecutable = func() (string, error) {
	exe, err := os.Executable()
	return strings.TrimSuffix(exe, " (deleted)"), err
}

// ForkGate runs `yoho gate --via tsnet` for one connection: the
// connection on its stdin and stdout, the handoff on descriptor 3, a fixed
// minimal environment. A crash or panic in a verb ends that process only.
// The process is not killed when serve stops: a deploy hands its rollout
// to a detached worker (its own session) as on every Gate, and reads end
// when the connection drops.
func ForkGate(_ context.Context, conn net.Conn, h *TsnetHandoff) {
	defer conn.Close()
	exe, err := GateExecutable()
	if err != nil {
		remote.NewFrameWriter(conn).Fail(&remote.GateError{Message: "cannot find the yoho binary: " + err.Error(), Code: "failed"})
		return
	}
	if err := RunGateProcess(exe, []string{"gate", "--via", ViaTsnet}, conn, h, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "yoho gate serve: %v\n", err)
		if errors.Is(err, errGateStart) {
			remote.NewFrameWriter(conn).Fail(&remote.GateError{Message: "the Gate could not start: " + err.Error(), Hint: "the operator checks `journalctl -u " + TsnetUnit + "`", Code: "failed"})
		}
	}
}

var errGateStart = errors.New("start the Gate")

// RequestHeaderTimeout bounds the wait for a client's first byte, and
// OutputStallTimeout a client that stops reading the Gate's output.
var (
	RequestHeaderTimeout = 30 * time.Second
	OutputStallTimeout   = 2 * time.Minute
)

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// copyWithProgress copies src to conn, giving each write stall to make
// progress: a reader that stops reading ends the copy.
func copyWithProgress(conn net.Conn, src io.Reader, stall time.Duration) error {
	buf := make([]byte, 32<<10)
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			conn.SetWriteDeadline(time.Now().Add(stall))
			if _, err := conn.Write(buf[:n]); err != nil {
				return err
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// RunGateProcess runs exe args with conn as stdin and stdout and h on
// descriptor 3, and waits for it.
func RunGateProcess(exe string, args []string, conn net.Conn, h *TsnetHandoff, stderr io.Writer) error {
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return err
	}
	idR, idW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return err
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, stderr
	cmd.ExtraFiles = []*os.File{idR} // descriptor 3
	cmd.Env = []string{"PATH=" + remote.SafePath, "HOME=/root", "LANG=C"}
	err = cmd.Start()
	inR.Close()
	outW.Close()
	idR.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		idW.Close()
		return fmt.Errorf("%w: %v", errGateStart, err)
	}
	// The handoff is small: one write fits in the pipe buffer.
	_, werr := idW.Write(b)
	idW.Close()
	inDone := make(chan struct{})
	go func() {
		defer close(inDone)
		// The request line must start within RequestHeaderTimeout; after
		// that the Gate itself bounds the rest.
		conn.SetReadDeadline(time.Now().Add(RequestHeaderTimeout))
		first := true
		_, err := io.Copy(inW, readerFunc(func(p []byte) (int, error) {
			n, err := conn.Read(p)
			if first && n > 0 {
				first = false
				conn.SetReadDeadline(time.Time{})
			}
			return n, err
		}))
		inW.Close() // the client went away or closed: stdin EOF
		if err != nil {
			// The Gate stopped reading (it exited, or refused a payload):
			// keep draining so closing conn does not reset it before the
			// client has read the last frame.
			io.Copy(io.Discard, conn)
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := copyWithProgress(conn, outR, OutputStallTimeout); err != nil {
			// The client is gone or stalled: the Gate's writes must fail,
			// not block (a deploy's rollout is detached and runs on).
			outR.Close()
			conn.Close()
		}
	}()
	waitErr := cmd.Wait()
	<-done
	outR.Close()
	// Half-close, then give the client a moment to read the last frame and
	// close its side; closing with unread input would reset the connection.
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
	select {
	case <-inDone:
	case <-time.After(5 * time.Second):
	}
	conn.Close()
	if werr != nil {
		return fmt.Errorf("identity handoff: %w", werr)
	}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		return nil // the Gate reported its own outcome
	}
	return waitErr
}

// RootCallerCheck guards the tsnet Gate's root entry points that nothing
// but root itself starts: `yoho gate serve` (the systemd unit) and `yoho
// gate --rollout` (started by a Gate process with a clean environment).
// The real and effective user must be root, and not through sudo, so a
// sudoers rule left from an OpenSSH Gate cannot start either. what names
// the entry point in the error.
func RootCallerCheck(getenv func(string) string, what string) error {
	return checkRootCaller(getenv, os.Getuid(), os.Geteuid(), what)
}

func checkRootCaller(getenv func(string) string, uid, euid int, what string) error {
	if uid != 0 || euid != 0 {
		return errors.New(what + " must run as root (real and effective user)")
	}
	for _, k := range []string{"SUDO_USER", "SUDO_UID", "SUDO_COMMAND"} {
		if getenv(k) != "" {
			return errors.New(what + " refuses to run through sudo (" + k + " is set)")
		}
	}
	return nil
}
