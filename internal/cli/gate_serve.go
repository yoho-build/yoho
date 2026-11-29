package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/secrets"
	"github.com/yoho-build/yoho/internal/tsnode"
)

// gateServeCmd is the resident tsnet Gate (ADR 0023), run by the
// yoho-gate-tsnet systemd unit as root.
func gateServeCmd() *cobra.Command {
	var check bool
	c := &cobra.Command{
		Use:    "serve",
		Short:  "Run the tsnet Gate: an embedded tailnet node that serves Gate requests (systemd unit " + gate.TsnetUnit + ")",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if check {
				// `yoho access install` asks the Server's binary before
				// installing a tsnet Gate with it.
				if !tsnode.Available {
					return tsnode.ErrUnavailable
				}
				fmt.Fprintln(cmd.OutOrStdout(), tsnetCheckOK)
				return nil
			}
			return runGateServe(cmd.Context())
		},
	}
	c.Flags().BoolVar(&check, "check", false, "Only report whether this binary can serve a tsnet Gate")
	return c
}

// tsnetCheckOK is what `yoho gate serve --check` prints when it can.
const tsnetCheckOK = "tsnet: available"

// tsnetServeStatus is gate.TsnetStatusPath: what install and doctor read.
type tsnetServeStatus struct {
	tsnode.Status
	Hostname  string    `json:"hostname"`
	WantTag   string    `json:"want_tag"`
	Listen    string    `json:"listen"`
	Listening bool      `json:"listening"`
	PID       int       `json:"pid"`
	Version   string    `json:"version"`
	Updated   time.Time `json:"updated"`
	Error     string    `json:"error,omitempty"`
	// BinarySHA256 and ConfigSHA256 are what this process started from
	// (its executable and gate.json); install restarts the unit when the
	// files on disk differ, so an interrupted reinstall is finished.
	BinarySHA256 string `json:"binary_sha256,omitempty"`
	ConfigSHA256 string `json:"config_sha256,omitempty"`
}

func runGateServe(ctx context.Context) error {
	// Writes to a client that went away must fail, not kill the server.
	signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP)
	// Before any state is opened: root as the real user, not through sudo
	// (a leftover OpenSSH Gate sudoers rule must not start a node).
	if err := gate.RootCallerCheck(os.Getenv, "yoho gate serve (the "+gate.TsnetUnit+" systemd unit)"); err != nil {
		return err
	}
	confSum := fileSHA256(gate.TsnetConfigPath)
	sc, err := loadTsnetServeConfig(gate.TsnetConfigPath)
	if err != nil {
		return err
	}
	if !tsnode.Available {
		return tsnode.ErrUnavailable
	}
	release.Root = sc.Root
	gate.StartRolloutWorker = gate.StartDetachedProcess
	logf := func(format string, args ...any) {
		fmt.Fprintln(os.Stderr, "yoho gate serve: "+secrets.RedactTailscaleKeys(fmt.Sprintf(format, args...)))
	}
	if err := ensureTsnetStateDir(gate.TsnetStateDir); err != nil {
		return err
	}
	authKey, err := readTsnetAuthKey(gate.TsnetAuthKeyPath)
	if err != nil {
		return err
	}
	ts := &sc.TsnetGateConfig
	node, err := tsnode.New(tsnode.Config{
		Dir: gate.TsnetStateDir, Hostname: ts.Hostname, AuthKey: authKey,
		Tags: []string{ts.Tag}, ControlURL: ts.ControlURL, Logf: logf,
	})
	if err != nil {
		return err
	}
	authKey = ""
	if err := node.Start(); err != nil {
		return secretsSafe(err)
	}
	defer node.Close()
	listen := fmt.Sprintf(":%d", ts.port())
	st := &tsnetServeStatus{Hostname: ts.Hostname, WantTag: ts.Tag, Listen: listen, PID: os.Getpid(), Version: Version,
		BinarySHA256: selfSHA256(), ConfigSHA256: confSum}
	ln, err := node.Listen(listen)
	if err != nil {
		st.Error = "listen " + listen + ": " + err.Error()
		writeTsnetStatus(gate.TsnetStatusPath, st)
		return fmt.Errorf("listen on the tailnet node at %s: %w", listen, err)
	}
	st.Listening = true
	logf("serving the Gate on %s of node %s (tag %s)", listen, ts.Hostname, ts.Tag)
	go tsnetStatusLoop(ctx, node, st, logf)
	srv := &gate.TsnetServer{Peer: tsnetPeer{n: node, tag: ts.Tag}, Listener: ln, Logf: logf}
	return srv.Serve(ctx)
}

// fileSHA256 is the hex sha256 of a file's contents, "" if unreadable.
func fileSHA256(p string) string {
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// selfSHA256 is the sha256 of the running executable: /proc/self/exe
// still reads the binary this process started from after it was replaced.
func selfSHA256() string {
	if s := fileSHA256("/proc/self/exe"); s != "" {
		return s
	}
	if exe, err := os.Executable(); err == nil {
		return fileSHA256(exe)
	}
	return ""
}

// secretsSafe redacts any auth key an error might quote.
func secretsSafe(err error) error {
	return errors.New(secrets.RedactTailscaleKeys(err.Error()))
}

// tsnetStatusLoop keeps the status file current: every 2 seconds until the
// node is up (install waits on it and prints the login URL), then every 30.
// Once the node is up it removes the auth key file: the key is needed only
// for the first login, and the node's state now holds its identity.
func tsnetStatusLoop(ctx context.Context, node *tsnode.Node, st *tsnetServeStatus, logf func(string, ...any)) {
	removed := false
	for {
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		s, err := node.Status(sctx)
		cancel()
		if err != nil {
			st.Error = err.Error()
		} else {
			st.Status, st.Error = *s, ""
		}
		st.Updated = time.Now().UTC()
		writeTsnetStatus(gate.TsnetStatusPath, st)
		every := 2 * time.Second
		if st.Running() {
			every = 30 * time.Second
			if !removed {
				removed = true
				if err := os.Remove(gate.TsnetAuthKeyPath); err == nil {
					logf("node is up; removed the auth key file %s", gate.TsnetAuthKeyPath)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// writeTsnetStatus replaces the status file (0600, in the 0700 state dir).
func writeTsnetStatus(p string, st *tsnetServeStatus) {
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, p)
}

// ensureTsnetStateDir creates the node's state directory root-owned 0700,
// tightens its mode, and refuses a symlink or a directory another user owns.
func ensureTsnetStateDir(dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s must be a directory, not a symlink or file", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("%s must be owned by root (uid %d owns it)", dir, st.Uid)
	}
	if fi.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// readTsnetAuthKey reads the auth key file: absent is no key (interactive
// login, or the node already has state); it must be a root-owned regular
// file no one else can read.
func readTsnetAuthKey(p string) (string, error) {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must be a regular file readable only by root (mode 0600)", p)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != uint32(os.Geteuid()) {
		return "", fmt.Errorf("%s must be owned by root", p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// tsnetServeConfig is gate-tsnet.json: what `yoho gate serve` runs.
type tsnetServeConfig struct {
	Root string `json:"root"`
	TsnetGateConfig
}

// loadTsnetServeConfig reads and checks gate-tsnet.json.
func loadTsnetServeConfig(p string) (*tsnetServeConfig, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("%w; run `yoho access install --network tsnet`", err)
	}
	var c tsnetServeConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if !filepath.IsAbs(c.Root) {
		return nil, fmt.Errorf("%s: root %q must be an absolute path", p, c.Root)
	}
	if err := c.TsnetGateConfig.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return &c, nil
}

// tsnetPeer adapts a tsnode.Node to gate.TsnetPeer. The node must carry
// tag: while it does not, every connection is refused (fail closed).
type tsnetPeer struct {
	n   *tsnode.Node
	tag string
}

func (p tsnetPeer) WhoIs(ctx context.Context, remoteAddr string) (*gate.TailscaleIdentity, error) {
	id, err := p.n.WhoIs(ctx, remoteAddr)
	if err != nil {
		return nil, err
	}
	return &gate.TailscaleIdentity{Login: id.Login, Node: id.Node, NodeID: id.NodeID, Tags: id.Tags}, nil
}

func (p tsnetPeer) SelfNodeID(ctx context.Context) (string, error) {
	st, err := p.n.Status(ctx)
	if err != nil {
		return "", err
	}
	return selfNodeID(st, p.tag)
}

// selfNodeID is the Gate node's ID once it is logged in and carries tag.
func selfNodeID(st *tsnode.Status, tag string) (string, error) {
	if !st.Running() {
		return "", fmt.Errorf("the node is %s", st.BackendState)
	}
	if tag != "" && !slices.Contains(st.Tags, tag) {
		return "", fmt.Errorf("the node does not carry %s (tags: %s)", tag, strings.Join(orNone(st.Tags), ","))
	}
	return st.NodeID, nil
}
