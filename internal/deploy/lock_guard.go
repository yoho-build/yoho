package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/safepath"
)

const (
	lockLostExitCode = 86
	lockLostSentinel = "yoho-lock-lost"
)

// GuardedHost returns a remote.Host wrapper that verifies Destination lock
// ownership (token + non-expired-or-committing) and tracks mutating command
// completion in <lock>/writers/$$ before running any non-ReadOnly Run, Output,
// or WriteFile command.
func GuardedHost(h remote.Host, app, destination, token string) remote.Host {
	if h == nil || token == "" {
		return h
	}
	g := &guardedHost{inner: h, app: app, dest: destination, token: token}
	if d, ok := remote.UnwrapHost(h).(remote.Dialer); ok {
		return &guardedDialHost{guardedHost: g, dialer: d}
	}
	return g
}

type guardedHost struct {
	inner remote.Host
	app   string
	dest  string
	token string
}

type guardedDialHost struct {
	*guardedHost
	dialer remote.Dialer
}

func (g *guardedDialHost) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return g.dialer.DialContext(ctx, network, addr)
}

var (
	_ remote.Host   = (*guardedHost)(nil)
	_ remote.Dialer = (*guardedDialHost)(nil)
)

func (g *guardedHost) Unwrap() remote.Host { return g.inner }
func (g *guardedHost) Name() string        { return g.inner.Name() }
func (g *guardedHost) Close() error        { return g.inner.Close() }

func (g *guardedHost) ReadFile(ctx context.Context, p string, sudo bool) ([]byte, error) {
	return g.inner.ReadFile(ctx, p, sudo)
}

func (g *guardedHost) Run(ctx context.Context, cmd remote.Cmd) error {
	if cmd.ReadOnly {
		return g.inner.Run(ctx, cmd)
	}
	wrapped := g.wrapCmd(cmd)
	err := g.inner.Run(ctx, wrapped)
	return g.translateError(err)
}

func (g *guardedHost) Output(ctx context.Context, cmd remote.Cmd) (string, error) {
	if cmd.ReadOnly {
		return g.inner.Output(ctx, cmd)
	}
	wrapped := g.wrapCmd(cmd)
	out, err := g.inner.Output(ctx, wrapped)
	return out, g.translateError(err)
}

func (g *guardedHost) WriteFile(ctx context.Context, p string, data []byte, mode os.FileMode, sudo bool) error {
	return g.Run(ctx, remote.Cmd{
		Script: guardedWriteFileScript(p, mode),
		Stdin:  bytes.NewReader(data),
		Sudo:   sudo,
	})
}

func (g *guardedHost) wrapCmd(cmd remote.Cmd) remote.Cmd {
	useSudo := cmd.Sudo && hostUsesSudo(g.inner)
	out := cmd
	out.Sudo = false // outer guard shell runs as deploy user so writers/$$ has deploy UID
	out.Script = WriterGuardScript(g.app, g.dest, g.token, cmd.Script, useSudo)
	return out
}

func hostUsesSudo(h remote.Host) bool {
	u := remote.UnwrapHost(h)
	if s, ok := u.(interface{ UsesSudo() bool }); ok {
		return s.UsesSudo()
	}
	return false
}

func guardedWriteFileScript(p string, mode os.FileMode) string {
	dir := path.Dir(p)
	base := path.Base(p)
	return fmt.Sprintf(
		"set -eu\nmkdir -m 0700 -p %s\ntmp=$(mktemp %s)\ntrap 'rm -f \"$tmp\"' EXIT HUP INT TERM\ncat > \"$tmp\"\nchmod %04o \"$tmp\"\nmv -f \"$tmp\" %s\ntrap - EXIT HUP INT TERM\n",
		remote.Quote(dir),
		remote.Quote(path.Join(dir, base+".yoho.XXXXXX")),
		mode.Perm(),
		remote.Quote(p),
	)
}

// WriterGuardScript wraps payload in a single-shell POSIX sh guard that:
//  1. Takes the Destination gate and verifies <lock>/lease matches token and
//     either <lock>/committing exists or the lease is unexpired.
//  2. On ownership loss: drops the gate, writes a structured sentinel to
//     stderr, and exits 86 without executing a single line of payload.
//  3. Writes <lock>/writers/$$ (pid, pgid, boot_id, proc_start), drops the
//     gate immediately, and runs payload in an isolated foreground subshell
//     (or `sudo -n sh -c` when useSudo is true).
//  4. Removes <lock>/writers/$$ ONLY when BOTH yoho_sig == 0 AND yoho_rc == 0.
//     Any signal or non-zero exit retains <lock>/writers/$$ as an uncertain
//     mutation record.
func WriterGuardScript(app, destination, token, payload string, useSudo bool) string {
	dir := LockDir(app, destination)
	q := remote.Quote(dir)
	meta, gate := safepath.MetaDir(app, destination), safepath.GateDir(app, destination)
	info, _ := json.Marshal(LockInfo{Performer: "yoho", Command: "lock guard"})

	var execBlock string
	if useSudo {
		// Mirror remote.SSH's rootOr: root SSH logins do not require sudo binary.
		execBlock = "if [ \"$(id -u)\" -eq 0 ]; then exec sh -c " + remote.Quote(payload) + "; else exec sudo -n sh -c " + remote.Quote(payload) + "; fi"
	} else {
		// Run payload in an isolated subshell so payload's `set -e`, `exit`,
		// and `trap EXIT` never affect our outer wrapper shell.
		execBlock = payload
	}

	// The child `sh -c` is the single admission point: it takes the Destination
	// gate once, verifies token + lease ownership, and ONLY on admission
	// atomically publishes <lock>/writers/<wpid> containing BOTH the wrapper
	// PID ($1) and its own exact kernel PID ($$) + proc_start before dropping
	// the gate and running execBlock. A refused child exits 86 having created
	// no writer marker at all, so unpinned expired leases are never stranded.
	return "set -eu\numask 077\n" +
		lockShellHelpers +
		"yoho_wf=" + q + "/writers/$$\n" +
		"yoho_pgid=$(ps -o pgid= -p $$ 2>/dev/null | tr -d ' ' || true)\n" +
		"case \"$yoho_pgid\" in ''|*[!0-9]*) yoho_pgid=0 ;; esac\n" +
		"yoho_boot=$(cat /proc/sys/kernel/random/boot_id 2>/dev/null || true)\n" +
		"yoho_st=$(yoho_pstart $$ 2>/dev/null || true)\n" +
		"yoho_sig=0\n" +
		"trap 'yoho_sig=1' HUP INT TERM\n" +
		"set +e\n" +
		"exec 3<&0\n" +
		"sh -c " + remote.Quote(
		"set -eu\numask 077\n"+
			safepath.Gate()+
			lockShellHelpers+
			"yoho_gate_info="+remote.Quote(string(info))+"\n"+
			"mkdir -p "+remote.Quote(meta)+"\n"+
			"yoho_gate_take "+remote.Quote(gate)+" || { echo 'cannot acquire Destination gate for guarded command' >&2; exit 1; }\n"+
			"yoho_now=$(date +%s)\n"+
			"yoho_lost() {\n"+
			" yoho_gate_drop\n"+
			" printf '%s\\t%s\\t%s\\t%s\\n' "+remote.Quote(lockLostSentinel)+" \"$1\" \"$yoho_now\" \"$yoho_lexp\" >&2\n"+
			" cat "+q+"/info.json >&2 2>/dev/null || true\n"+
			" exit "+strconv.Itoa(lockLostExitCode)+"\n"+
			"}\n"+
			"if [ ! -d "+q+" ] || [ -L "+q+" ]; then yoho_lexp=0; yoho_lost released; fi\n"+
			"yoho_read_lease "+q+"\n"+
			"if [ \"$yoho_ltok\" != "+remote.Quote(token)+" ]; then yoho_lost replaced; fi\n"+
			"if [ ! -e "+q+"/committing ] && [ \"$yoho_lexp\" -gt 0 ] && [ \"$yoho_now\" -ge \"$yoho_lexp\" ]; then yoho_lost expired; fi\n"+
			"mkdir -m 0700 -p "+q+"/writers\n"+
			"yoho_cst=$(yoho_pstart \"$$\" 2>/dev/null || true)\n"+
			"printf '%s\\n%s\\n%s\\n%s\\n%s\\n%s\\n' \"$1\" \"$2\" \"$3\" \"$4\" \"$$\" \"$yoho_cst\" > \"$5.tmp\" || exit 1\n"+
			"mv -f \"$5.tmp\" \"$5\" || exit 1\n"+
			"yoho_gate_drop\n"+
			"trap - EXIT\n"+
			"set +e\n"+
			"(\n"+execBlock+"\n)\n",
	) + " yoho_guard \"$$\" \"$yoho_pgid\" \"$yoho_boot\" \"$yoho_st\" \"$yoho_wf\" <&3 3<&- &\n" +
		"yoho_cpid=$!\n" +
		"exec 3<&-\n" +
		"yoho_rc=0\n" +
		"while :; do\n" +
		" wait \"$yoho_cpid\"\n" +
		" yoho_rc=$?\n" +
		" if [ \"$yoho_sig\" -ne 0 ] && kill -0 \"$yoho_cpid\" 2>/dev/null; then continue; fi\n" +
		" break\n" +
		"done\n" +
		"if [ \"$yoho_sig\" -eq 0 ] && [ \"$yoho_rc\" -eq 0 ]; then\n" +
		" rm -f \"$yoho_wf\" 2>/dev/null || true\n" +
		"fi\n" +
		"exit \"$yoho_rc\"\n"
}

func (g *guardedHost) translateError(err error) error {
	if err == nil {
		return nil
	}
	var ee *remote.ExitError
	if !errors.As(err, &ee) || ee.Code != lockLostExitCode {
		return err
	}
	idx := strings.Index(ee.Stderr, lockLostSentinel+"\t")
	if idx < 0 {
		return err
	}
	tail := ee.Stderr[idx:]
	first, rest, _ := strings.Cut(tail, "\n")
	parts := strings.Split(strings.TrimSpace(first), "\t")
	ll := &LockLostError{
		Server: g.inner.Name(),
		Dir:    LockDir(g.app, g.dest),
		Reason: "expired",
	}
	if len(parts) >= 2 && parts[1] != "" {
		ll.Reason = parts[1]
	}
	if len(parts) >= 3 {
		ll.ServerNow, _ = strconv.ParseInt(parts[2], 10, 64)
	}
	if len(parts) >= 4 {
		ll.ExpiresAtUnix, _ = strconv.ParseInt(parts[3], 10, 64)
	}
	_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &ll.Holder)
	return ll
}

// BoundedTag builds a deterministic, collision-resistant Docker tag derived
// from ref's tag and an optional token prefix (at most 8 hex chars), always
// <= 35 characters so even 128-character Yoho Versions stay well below Docker's
// 128-character tag limit.
func BoundedTag(ref, kind, token string) string {
	repo, tag := splitImageTag(ref)
	sum := sha256.Sum256([]byte(tag))
	h := hex.EncodeToString(sum[:6]) // 12 hex chars
	suffix := "yoho-" + kind + "-" + h
	if len(token) > 8 {
		token = token[:8]
	}
	if token != "" {
		suffix += "-" + token
	}
	return repo + ":" + suffix
}

func splitImageTag(ref string) (repo, tag string) {
	slash := strings.LastIndex(ref, "/")
	if colon := strings.LastIndex(ref, ":"); colon > slash {
		return ref[:colon], ref[colon+1:]
	}
	return ref, "latest"
}
