package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ExecFunc runs a local process. Errors exposing ExitCode() int (like
// *exec.ExitError) are treated as non-zero exits. Injectable for tests.
type ExecFunc func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) error

// SSHOptions tunes the ssh client.
type SSHOptions struct {
	// Directory for ControlMaster sockets. Default: os.TempDir()/yoho-<uid>,
	// falling back to /tmp when that would exceed the unix socket path limit.
	ControlDir string
	// Seconds the master connection lingers after the last use. Default 60.
	ControlPersist int
	// ConnectTimeout in seconds. Default 10.
	ConnectTimeout int
	// Extra ssh arguments placed before the destination, e.g. ["-i", "key"].
	ExtraArgs []string
	// Binary, default "ssh".
	Binary string
	// CloudflareHostname reaches the Server through a Cloudflare Tunnel
	// `ssh://` ingress: ssh runs `cloudflared access ssh --hostname H` as its
	// ProxyCommand. cloudflared reads TUNNEL_SERVICE_TOKEN_ID and
	// TUNNEL_SERVICE_TOKEN_SECRET from the environment (CI), which ssh passes
	// through untouched; they never appear in argv.
	CloudflareHostname string
	// Exec runs local processes. Default: os/exec.
	Exec ExecFunc
}

// SSH is a Server reached by shelling out to the system ssh, so
// ~/.ssh/config, agents and ProxyJump work. One ControlMaster connection is
// shared by all commands.
type SSH struct {
	name string
	user string
	host string
	port int
	sudo bool
	opts SSHOptions
	// ttyExec runs RunTerminal: os/exec with SIGINT on cancel unless
	// SSHOptions.Exec was injected.
	ttyExec ExecFunc

	controlPath string

	hopMu sync.Mutex
	hop   *Hop // cached by Hop
}

var _ Host = (*SSH)(nil)

// exitNotExist is the exit code ReadFile's script uses for a missing file.
const exitNotExist = 44

// NewSSH creates an SSH Host for target [user@]host[:port] (IPv6 as [addr]:port).
// sudo enables sudo -n for Cmd.Sudo and privileged file operations.
func NewSSH(name, target string, sudo bool, opts SSHOptions) (*SSH, error) {
	user, host, port, err := ParseTarget(target)
	if err != nil {
		return nil, err
	}
	if opts.ControlPersist == 0 {
		opts.ControlPersist = 60
	}
	if opts.ConnectTimeout == 0 {
		opts.ConnectTimeout = 10
	}
	if opts.Binary == "" {
		opts.Binary = "ssh"
	}
	if opts.CloudflareHostname != "" {
		if !ValidHostname(opts.CloudflareHostname) {
			return nil, fmt.Errorf("ssh.hostname %q is not a valid DNS hostname", opts.CloudflareHostname)
		}
		if opts.Exec == nil {
			if _, err := lookPath("cloudflared"); err != nil {
				return nil, fmt.Errorf("cloudflared is not installed; it is needed to reach %s through Cloudflare Access\nhint: install cloudflared (https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/) and make sure it is on PATH", opts.CloudflareHostname)
			}
		}
	}
	ttyExec := opts.Exec
	if opts.Exec == nil {
		opts.Exec = osExec
		ttyExec = osExecInterrupt
	}
	s := &SSH{name: name, user: user, host: host, port: port, sudo: sudo, opts: opts, ttyExec: ttyExec}
	if s.name == "" {
		s.name = host
	}
	// A master opened through another ProxyCommand must not be reused.
	key := target
	if opts.CloudflareHostname != "" {
		key += "|cloudflare=" + opts.CloudflareHostname
	}
	s.controlPath, err = controlPath(opts.ControlDir, key)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// ParseTarget splits [user@]host[:port]. Port 0 means "ssh default/config".
func ParseTarget(target string) (user, host string, port int, err error) {
	t := strings.TrimPrefix(strings.TrimSpace(target), "ssh://")
	if i := strings.LastIndex(t, "@"); i >= 0 {
		user, t = t[:i], t[i+1:]
		if user == "" {
			return "", "", 0, fmt.Errorf("ssh target %q: empty user", target)
		}
	}
	host = t
	var p string
	if strings.HasPrefix(t, "[") {
		end := strings.Index(t, "]")
		if end < 0 {
			return "", "", 0, fmt.Errorf("ssh target %q: missing ]", target)
		}
		host, p = t[1:end], strings.TrimPrefix(t[end+1:], ":")
	} else if i := strings.LastIndex(t, ":"); i >= 0 && strings.Count(t, ":") == 1 {
		host, p = t[:i], t[i+1:]
	}
	if p != "" {
		port, err = strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return "", "", 0, fmt.Errorf("ssh target %q: invalid port", target)
		}
	}
	if host == "" || strings.HasPrefix(host, "-") || strings.HasPrefix(user, "-") ||
		strings.ContainsAny(host+user, " \t\n'\"`$;&|<>\\") {
		return "", "", 0, fmt.Errorf("ssh target %q: invalid host", target)
	}
	return user, host, port, nil
}

// lookPath is exec.LookPath, replaceable in tests.
var lookPath = exec.LookPath

// ValidHostname reports whether h is a DNS hostname: dot-separated labels of
// letters, digits and inner dashes, at most 253 bytes, with at least one dot.
func ValidHostname(h string) bool {
	if len(h) == 0 || len(h) > 253 || !strings.Contains(h, ".") {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// WithUser returns target ([user@]host[:port]) with its user replaced.
func WithUser(target, user string) (string, error) {
	_, host, port, err := ParseTarget(target)
	if err != nil {
		return "", err
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	t := user + "@" + host
	if port != 0 {
		t += ":" + strconv.Itoa(port)
	}
	if _, _, _, err := ParseTarget(t); err != nil {
		return "", err
	}
	return t, nil
}

// controlPath picks a short socket path: macOS limits unix sockets to 104 bytes.
func controlPath(dir, target string) (string, error) {
	sum := sha256.Sum256([]byte(target))
	name := hex.EncodeToString(sum[:8])
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "yoho-"+strconv.Itoa(os.Getuid()))
		// ssh appends a random suffix to the socket while creating it.
		if len(dir)+1+len(name)+20 > 100 {
			dir = filepath.Join("/tmp", "yoho-"+strconv.Itoa(os.Getuid()))
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("ssh control dir: %w", err)
	}
	return filepath.Join(dir, name), nil
}

func (s *SSH) Name() string { return s.name }

// UsesSudo reports whether this SSH Host prefixes Sudo commands with sudo -n.
func (s *SSH) UsesSudo() bool { return s.sudo }

// Target returns the ssh target as [user@]host[:port] (IPv6 bracketed).
func (s *SSH) Target() string {
	h := s.host
	if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	if s.user != "" {
		h = s.user + "@" + h
	}
	if s.port != 0 {
		h += ":" + strconv.Itoa(s.port)
	}
	return h
}

// Destination is the ssh destination ([user@]host) without port, as used by
// rsync and scp.
func (s *SSH) Destination() string {
	if s.user != "" {
		return s.user + "@" + s.host
	}
	return s.host
}

// SSHArgs returns ssh argv (binary + options, no destination) sharing this
// Host's ControlMaster. Port is included.
func (s *SSH) SSHArgs() []string {
	a := []string{s.opts.Binary,
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + s.controlPath,
		"-o", "ControlPersist=" + strconv.Itoa(s.opts.ControlPersist),
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=" + strconv.Itoa(s.opts.ConnectTimeout),
	}
	if s.port != 0 {
		a = append(a, "-p", strconv.Itoa(s.port))
	}
	if h := s.opts.CloudflareHostname; h != "" {
		// Validated by NewSSH: letters, digits, dots and dashes only, so the
		// shell ssh runs the ProxyCommand with sees no metacharacters.
		a = append(a, "-o", "ProxyCommand=cloudflared access ssh --hostname "+h)
	}
	return append(a, s.opts.ExtraArgs...)
}

// Hop describes how a machine other than the operator's opens its own
// connection to a Server.
type Hop struct {
	// Args is the ssh argv (binary + options, no destination).
	Args []string
	// Dest is the ssh destination: user@host, or the target as written.
	Dest string
	// User, Host and Port are what the hop connects to. Port is 22 when the
	// target has none.
	User, Host string
	Port       int
	// Resolved: the operator's `ssh -G` output replaced the target as
	// written (an ssh config alias with no proxy).
	Resolved bool
}

// Target renders the hop as user@host:port (IPv6 bracketed).
func (h Hop) Target() string {
	host := h.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if h.User != "" {
		host = h.User + "@" + host
	}
	return host + ":" + strconv.Itoa(h.Port)
}

// HopArgs returns ssh argv (binary + options, no destination) and the
// destination for a machine other than the operator's to open its own
// connection to this Server (for example a remote Builder). It shares no
// ControlMaster socket and never accepts or learns host keys: BatchMode and
// StrictHostKeyChecking=yes mean a missing key or known_hosts entry fails.
// ok is false when the Server is only reachable through this machine's
// Cloudflare Tunnel setup, which the other machine does not have.
//
// The target is resolved through this machine's `ssh -G` first, so a Host
// alias from ~/.ssh/config becomes the real user, host and port the other
// machine can reach. A configured ProxyJump or ProxyCommand, or a failing
// `ssh -G`, keeps the target as written.
func (s *SSH) HopArgs(ctx context.Context) (args []string, dest string, ok bool) {
	h, ok := s.Hop(ctx)
	return h.Args, h.Dest, ok
}

// Hop is HopArgs with the resolved details.
func (s *SSH) Hop(ctx context.Context) (Hop, bool) {
	if s.opts.CloudflareHostname != "" {
		return Hop{}, false
	}
	s.hopMu.Lock()
	defer s.hopMu.Unlock()
	if s.hop == nil {
		h := s.resolveHop(ctx)
		s.hop = &h
	}
	return *s.hop, true
}

func (s *SSH) resolveHop(ctx context.Context) Hop {
	h := Hop{Dest: s.Destination(), User: s.user, Host: s.host, Port: s.port}
	if h.Port == 0 {
		h.Port = 22
	}
	if user, host, port, ok := s.sshG(ctx); ok {
		h.User, h.Host, h.Port, h.Resolved = user, host, port, true
		h.Dest = host
		if user != "" {
			h.Dest = user + "@" + host
		}
	}
	h.Args = []string{"ssh", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "ConnectTimeout=" + strconv.Itoa(s.opts.ConnectTimeout)}
	if h.Resolved || s.port != 0 {
		h.Args = append(h.Args, "-p", strconv.Itoa(h.Port))
	}
	return h
}

// sshG asks the local ssh how it would reach the target. ok is false when it
// fails, uses a proxy, or prints values unsafe to pass on.
func (s *SSH) sshG(ctx context.Context) (user, host string, port int, ok bool) {
	argv := []string{s.opts.Binary, "-G"}
	if s.port != 0 {
		argv = append(argv, "-p", strconv.Itoa(s.port))
	}
	argv = append(argv, "--", s.Destination())
	var out bytes.Buffer
	if err := s.opts.Exec(ctx, argv, nil, &out, io.Discard); err != nil {
		return "", "", 0, false
	}
	vals := map[string]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		if _, seen := vals[k]; !seen {
			vals[k] = strings.TrimSpace(v)
		}
	}
	for _, k := range []string{"proxyjump", "proxycommand"} {
		if v := vals[k]; v != "" && v != "none" {
			return "", "", 0, false
		}
	}
	user, host = vals["user"], vals["hostname"]
	port, err := strconv.Atoi(vals["port"])
	if err != nil || port < 1 || port > 65535 || host == "" ||
		strings.HasPrefix(host, "-") || strings.HasPrefix(user, "-") ||
		strings.ContainsAny(host+user, " \t\n'\"`$;&|<>\\") {
		return "", "", 0, false
	}
	return user, host, port, true
}

// RshCommand is SSHArgs as one string for rsync -e.
func (s *SSH) RshCommand() string { return QuoteArgs(s.SSHArgs()...) }

func (s *SSH) argv(remoteCmd string) []string {
	return append(s.SSHArgs(), "--", s.Destination(), remoteCmd)
}

func (s *SSH) useSudo(c Cmd) bool { return c.Sudo && s.sudo }

// rootOr runs sh with args as-is when already root, else via sudo -n.
func rootOr(shArgs string) string {
	prog := `if [ "$(id -u)" = 0 ]; then exec sh ` + shArgs + `; else exec sudo -n sh ` + shArgs + `; fi`
	return "sh -c " + Quote(prog)
}

// exportLines renders env as sh export statements (sorted for stable output).
func exportLines(env map[string]string) (string, error) {
	keys := make([]string, 0, len(env))
	for k := range env {
		if !validEnvName(k) {
			return "", fmt.Errorf("invalid environment variable name %q", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString("export " + k + "=" + Quote(env[k]) + "\n")
	}
	return b.String(), nil
}

func validEnvName(k string) bool {
	if k == "" {
		return false
	}
	for i, r := range k {
		if r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

// plan returns the remote command and stdin for cmd. envFile, when non-empty,
// is a remote file holding exports that the script sources and deletes.
//
// Stdin free: the script travels on stdin to `sh -s`, wrapped in a brace group
// so the shell parses it fully before running and commands read /dev/null,
// not the rest of the script. Env exports sit inside that stdin stream.
// Stdin used: the script is a quoted `sh -c` argument and env comes from envFile.
func (s *SSH) plan(cmd Cmd, envFile string) (remoteCmd string, stdin io.Reader, err error) {
	if cmd.Stdin == nil {
		exports, err := exportLines(cmd.Env)
		if err != nil {
			return "", nil, err
		}
		body := "{\n" + exports + cmd.Script + "\n} </dev/null\n"
		rc := "sh -s"
		if s.useSudo(cmd) {
			rc = rootOr("-s")
		}
		return rc, strings.NewReader(body), nil
	}
	script := cmd.Script
	if envFile != "" {
		q := Quote(envFile)
		script = ". " + q + "; rm -f " + q + "\n" + script
	}
	if s.useSudo(cmd) {
		return rootOr(`-c "$1"`) + " yoho " + Quote(script), cmd.Stdin, nil
	}
	return "sh -c " + Quote(script), cmd.Stdin, nil
}

// Run implements Host.
func (s *SSH) Run(ctx context.Context, cmd Cmd) error {
	var envFile string
	if cmd.Stdin != nil && len(cmd.Env) > 0 {
		f, err := s.writeEnvFile(ctx, cmd.Env)
		if err != nil {
			return err
		}
		envFile = f
	}
	rc, stdin, err := s.plan(cmd, envFile)
	if err != nil {
		return err
	}
	return s.exec(ctx, cmd.Script, s.argv(rc), stdin, cmd.Stdout, cmd.Stderr)
}

// RunTerminal runs script with the remote pseudo-terminal choice made
// explicit: tty requests one (ssh -t) for interactive programs like a live
// `docker stats`, otherwise ssh -T. stdin belongs to the program (the local
// terminal), so the script travels as a quoted `sh -c` argument and must not
// carry secrets. No sudo. Cancelling ctx interrupts ssh rather than killing
// it, so ssh can restore the local terminal.
func (s *SSH) RunTerminal(ctx context.Context, script string, tty bool, stdin io.Reader, stdout, stderr io.Writer) error {
	return s.execWith(ctx, s.ttyExec, script, s.terminalArgv(script, tty), stdin, stdout, stderr)
}

func (s *SSH) terminalArgv(script string, tty bool) []string {
	flag := "-T"
	if tty {
		flag = "-t"
	}
	return append(s.SSHArgs(), flag, "--", s.Destination(), "sh -c "+Quote(script))
}

// writeEnvFile uploads exports to a 0600 temp file on the Server over stdin.
func (s *SSH) writeEnvFile(ctx context.Context, env map[string]string) (string, error) {
	exports, err := exportLines(env)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	script := `umask 077; f=$(mktemp "${TMPDIR:-/tmp}/yoho-env.XXXXXX"); cat > "$f"; echo "$f"`
	if err := s.exec(ctx, "write env file", s.argv("sh -c "+Quote(script)), strings.NewReader(exports), &out, nil); err != nil {
		return "", err
	}
	f := strings.TrimSpace(out.String())
	if f == "" {
		return "", fmt.Errorf("write env file on %s: no path returned", s.name)
	}
	return f, nil
}

func (s *SSH) exec(ctx context.Context, label string, argv []string, stdin io.Reader, stdout, stderrW io.Writer) error {
	return s.execWith(ctx, s.opts.Exec, label, argv, stdin, stdout, stderrW)
}

func (s *SSH) execWith(ctx context.Context, run ExecFunc, label string, argv []string, stdin io.Reader, stdout, stderrW io.Writer) error {
	var stderr bytes.Buffer
	var ew io.Writer = &stderr
	if stderrW != nil {
		ew = &teeLimit{w: stderrW, buf: &stderr}
	}
	if stdout == nil {
		stdout = io.Discard
	}
	err := run(ctx, argv, stdin, stdout, ew)
	if err == nil {
		return nil
	}
	var ec interface{ ExitCode() int }
	// A signaled SSH process has exit code -1: keep it structured so
	// callers cannot mistake an interrupted mutation for a known failure.
	if errors.As(err, &ec) {
		ee := &ExitError{Host: s.name, Script: label, Code: ec.ExitCode(), Stderr: strings.TrimSpace(stderr.String())}
		if line := sshFailure(ee); line != "" {
			return &ConnectError{ExitError: ee, Target: s.Target(), Line: line, Shown: stderrW != nil, Hint: s.connectHint()}
		}
		return ee
	}
	return fmt.Errorf("ssh %s: %w", s.name, err)
}

// ConnectError is ssh failing to reach or log in to a Server: exit 255
// with ssh's own message as the last line of stderr. It wraps the
// ExitError, so code checks keep working.
type ConnectError struct {
	*ExitError
	// Target is [user@]host[:port] as configured.
	Target string
	// Line is ssh's message, e.g. "ssh: connect to host h port 22:
	// Connection refused".
	Line string
	// Shown: ssh's stderr was streamed to the user, so Error leaves Line
	// out instead of printing it twice.
	Shown bool
	// Hint is the next step: the ssh command to try and the Yoho file key.
	Hint string
}

func (e *ConnectError) Error() string {
	msg := "cannot connect to Server " + e.Host + " (" + e.Target + ") over ssh"
	if e.Shown {
		return msg + " (exit " + strconv.Itoa(e.Code) + ")"
	}
	return msg + ": " + e.Line
}

func (e *ConnectError) Unwrap() error { return e.ExitError }

// AsConnectError returns err's ConnectError, if any.
func AsConnectError(err error) (*ConnectError, bool) {
	var ce *ConnectError
	ok := errors.As(err, &ce)
	return ce, ok
}

// sshFailures start the messages the ssh client prints when it cannot
// connect or log in (not when an open session drops).
var sshFailures = []string{
	"ssh: ", "Permission denied", "Host key verification failed", "kex_exchange_identification",
	"ssh_exchange_identification", "Connection closed by ", "Connection reset by ",
	"Connection timed out during banner exchange", "banner exchange:", "Bad owner or permissions",
	"Unable to negotiate", "no matching host key type",
}

// sshFailure is ssh's connect failure line of a 255 exit, or "". A remote
// command may exit 255 too; only ssh's own last words count.
func sshFailure(ee *ExitError) string {
	if ee.Code != 255 {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(ee.Stderr), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	for _, p := range sshFailures {
		if strings.HasPrefix(last, p) {
			return last
		}
	}
	return ""
}

// Command is how the operator reaches this Server by hand, e.g.
// `ssh -p 2222 root@host`.
func (s *SSH) Command() string {
	c := "ssh "
	if s.port != 0 {
		c += "-p " + strconv.Itoa(s.port) + " "
	}
	if h := s.opts.CloudflareHostname; h != "" {
		c += "-o " + Quote("ProxyCommand=cloudflared access ssh --hostname "+h) + " "
	}
	return c + s.Destination()
}

func (s *SSH) connectHint() string {
	h := "check that `" + s.Command() + " true` works without a password; the target is servers." + s.name + ".ssh in the Yoho file"
	if s.opts.CloudflareHostname != "" {
		h += "; through Cloudflare, log in to Cloudflare Access or set TUNNEL_SERVICE_TOKEN_ID/TUNNEL_SERVICE_TOKEN_SECRET"
	}
	return h
}

// Output implements Host.
func (s *SSH) Output(ctx context.Context, cmd Cmd) (string, error) {
	var out bytes.Buffer
	cmd.Stdout = &out
	err := s.Run(ctx, cmd)
	return strings.TrimSpace(out.String()), err
}

// WriteFile implements Host: data streams over stdin into a temp file that is
// renamed into place.
func (s *SSH) WriteFile(ctx context.Context, p string, data []byte, mode os.FileMode, sudo bool) error {
	return s.Run(ctx, Cmd{Script: writeFileScript(p, mode), Stdin: bytes.NewReader(data), Sudo: sudo})
}

func writeFileScript(p string, mode os.FileMode) string {
	return fmt.Sprintf("set -eu\nmkdir -p -m 0700 %s\nt=$(mktemp %s)\ntrap 'rm -f \"$t\"' EXIT\ncat > \"$t\"\nchmod %o \"$t\"\nmv -f \"$t\" %s\ntrap - EXIT",
		Quote(path.Dir(p)), Quote(p+".XXXXXX"), mode.Perm(), Quote(p))
}

// ReadFile implements Host.
func (s *SSH) ReadFile(ctx context.Context, p string, sudo bool) ([]byte, error) {
	var out bytes.Buffer
	script := fmt.Sprintf("if [ -e %s ]; then exec cat %s; else exit %d; fi", Quote(p), Quote(p), exitNotExist)
	err := s.Run(ctx, Cmd{Script: script, Stdout: &out, Sudo: sudo})
	var ee *ExitError
	if errors.As(err, &ee) && ee.Code == exitNotExist {
		return nil, fmt.Errorf("read %s on %s: %w", p, s.name, os.ErrNotExist)
	}
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Close asks the ControlMaster to stop accepting new multiplexed sessions. It
// uses "-O stop", not "-O exit": the ControlPath is shared by every yoho
// process talking to the same Server, so "exit" would kill sessions owned by
// other processes. With "stop" the master removes its listener socket and
// exits on its own once the existing sessions finish (or ControlPersist
// expires). Errors (e.g. no master running) are ignored.
func (s *SSH) Close() error {
	argv := append(s.SSHArgs(), "-O", "stop", "--", s.Destination())
	_ = s.opts.Exec(context.Background(), argv, nil, io.Discard, io.Discard)
	return nil
}

// Forward forwards 127.0.0.1:localPort on this machine to remoteAddr
// (host:port as seen from the Server) through the ControlMaster, e.g. for a
// tunneled registry. stop cancels the forward.
func (s *SSH) Forward(ctx context.Context, localPort int, remoteAddr string) (stop func(), err error) {
	if localPort <= 0 || localPort > 65535 {
		return nil, fmt.Errorf("forward: invalid local port %d", localPort)
	}
	// Ensure the master is up; -O forward needs it.
	if err := s.Run(ctx, Cmd{Script: "true"}); err != nil {
		return nil, err
	}
	spec := "127.0.0.1:" + strconv.Itoa(localPort) + ":" + remoteAddr
	fwd := append(s.SSHArgs(), "-o", "ExitOnForwardFailure=yes", "-O", "forward", "-L", spec, "--", s.Destination())
	if err := s.exec(ctx, "forward "+spec, fwd, nil, nil, nil); err != nil {
		return nil, err
	}
	return func() {
		c := append(s.SSHArgs(), "-O", "cancel", "-L", spec, "--", s.Destination())
		_ = s.opts.Exec(context.Background(), c, nil, io.Discard, io.Discard)
	}, nil
}

// execWaitDelay bounds how long a cancelled ssh may hold us after ctx
// ends. A ControlMaster that ssh forked (ControlPersist) runs ssh's first
// session itself, with ssh's stdin, stdout and stderr: killing ssh leaves
// the master writing to our pipes until the remote command ends, which for
// `logs -f` is never. WaitDelay stops waiting for them.
var execWaitDelay = 5 * time.Second

// osExec runs argv, killing it when ctx ends.
func osExec(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.WaitDelay = execWaitDelay
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	return c.Run()
}

// osExecInterrupt is osExec that sends SIGINT instead of SIGKILL when ctx is
// cancelled (killing after a grace period), so an interactive ssh restores
// the terminal.
func osExecInterrupt(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Cancel = func() error { return c.Process.Signal(os.Interrupt) }
	c.WaitDelay = execWaitDelay
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	return c.Run()
}
