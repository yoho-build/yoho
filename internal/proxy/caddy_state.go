package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

const (
	exitConflict = 75
	exitKind     = 76
	exitReload   = 77
	exitFence    = 78
	exitLease    = 74
	exitDrift    = 79
	caddyRetries = 5
)

// proxyRetryWait spaces compare-and-swap retries. Tests set it to zero.
var proxyRetryWait = func(attempt int) time.Duration {
	return time.Duration(20+attempt*15) * time.Millisecond
}

// caddyState is one generation: settings plus the routes Render used.
// Yoho is the framing marker. A file without it is not an empty route set.
type caddyState struct {
	Yoho       string      `json:"yoho"`
	Generation int         `json:"generation"`
	Settings   Settings    `json:"settings"`
	Routes     []RouteSpec `json:"routes"`
}

const stateFrame = "caddy-state"

func (st caddyState) MarshalJSON() ([]byte, error) {
	type plain caddyState
	cp := plain(st)
	cp.Yoho = stateFrame
	return json.Marshal(cp)
}

func decodeState(b []byte) (caddyState, error) {
	if len(bytes.TrimSpace(b)) == 0 {
		return caddyState{}, stateUnreadable("empty")
	}
	var st caddyState
	if err := json.Unmarshal(b, &st); err != nil {
		return caddyState{}, stateUnreadable(err.Error())
	}
	if st.Yoho != stateFrame {
		return caddyState{}, stateUnreadable("missing framing marker")
	}
	return st, nil
}

func caddyRoot() string { return release.Root + "/proxy/caddy" }

func genName(n int) string { return fmt.Sprintf("%010d", n) }

func genPath(n int) string { return path.Join(caddyRoot(), "gen", genName(n)) }

func switchingPath() string { return release.Root + "/proxy/switching" }

type snapshot struct {
	Kind    Kind
	Status  string // absent, stopped, running
	Gen     int
	State   caddyState
	Caddy   []byte
	Live    []byte
	LiveErr string
	// StateErr says why current/state.json could not be decoded.
	StateErr string
	// Old are the retained generations below current, newest first.
	Old []genFiles
	// Newer are the generation directories above current (every one when
	// current is missing), newest first.
	Newer []genFiles
	// Tmp is the generation current.tmp names, if any: the target a
	// symlink writer was about to install.
	Tmp string
	// HighWater is gen/.next: every generation number ever allocated is
	// below it, including rolled-back ones. 0 when absent.
	HighWater int
	// Digest is the sha256 of the snapshot output; writers compare it
	// under the exclusive lock (snapshotCAS).
	Digest string
	// ListErr: gen/ exists but could not be listed.
	ListErr bool
	// Pending is gen/.pending: the generation number and sha256 of the
	// caddy.json a locked commit fully staged last.
	Pending []byte
}

// genFiles is one generation directory's files.
type genFiles struct {
	Gen   int
	Caddy []byte
	State []byte
}

// complete reports whether g could ever have been activated: every Yoho
// writer stages a valid caddy.json and a readable state.json before it
// links or reloads a generation.
func (g genFiles) complete() bool {
	if _, err := parseConfigObject(g.Caddy); err != nil {
		return false
	}
	_, err := decodeState(g.State)
	return err == nil
}

// pendingProves reports whether gen/.pending names g with its exact
// caddy.json: a locked commit staged g completely, so rolling it forward
// finishes that commit.
func pendingProves(pending []byte, g genFiles) bool {
	lines := strings.Split(strings.TrimSpace(string(pending)), "\n")
	if len(lines) != 2 || lines[0] != strconv.Itoa(g.Gen) {
		return false
	}
	sum := sha256.Sum256(g.Caddy)
	return lines[1] == hex.EncodeToString(sum[:])
}

// allocGen is the number for a new generation: above current, above every
// gen/<n> entry, and at or above the high-water mark, so a number is never
// reused, even after a rollback removed its directory.
func (s snapshot) allocGen() int {
	n := s.Gen + 1
	if n < 1 {
		n = 1
	}
	if s.HighWater > n {
		n = s.HighWater
	}
	for _, g := range append(append([]genFiles(nil), s.Old...), s.Newer...) {
		if g.Gen >= n {
			n = g.Gen + 1
		}
	}
	return n
}

// bumpHighWaterScript records under the exclusive lock that n is allocated.
func bumpHighWaterScript(n string) string {
	return "printf '%s\\n' $((" + n + " + 1)) > \"$root/gen/.next.tmp\"\nmv -f \"$root/gen/.next.tmp\" \"$root/gen/.next\"\n"
}

func (s snapshot) currentGen() int {
	if s.Gen < 0 {
		return -1
	}
	return s.Gen
}

// readSnapshot reads the live kind and the Caddy generation files under the
// shared proxy lock, so no writer runs during the read. Writers recheck
// under the exclusive lock (snapshotCAS) that the snapshot is unchanged.
func readSnapshot(ctx context.Context, host remote.Host) (snapshot, error) {
	out, digest, err := readDigested(ctx, host, snapshotBody())
	if err != nil {
		return snapshot{}, err
	}
	snap, err := parseSnapshot(out)
	if err != nil {
		return snapshot{}, err
	}
	snap.Digest = digest
	return snap, nil
}

// digestedReadScript runs body under the shared lock into a file, prints
// it, then prints `digest=<sha256>` of the exact bytes. snapshotCAS hashes
// the same body's bytes with the same shell code under the exclusive lock,
// so the two digests compare the Server's output, not a transport's copy of
// it (the transport trims output).
func digestedReadScript(body string) string {
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString(readLockScript())
	b.WriteString("snapf=$(mktemp)\n")
	b.WriteString("(\n" + body + ") > \"$snapf\"\n")
	b.WriteString("cat \"$snapf\"\n")
	b.WriteString(hashShellScript("\"$snapf\"", "snapsum"))
	b.WriteString("rm -f \"$snapf\"\n")
	b.WriteString("printf '\\ndigest=%s\\n' \"$snapsum\"\n")
	return b.String()
}

// readDigested runs digestedReadScript(body) and splits off the digest. A
// read without its digest line is an error: a writer could not CAS on it.
func readDigested(ctx context.Context, host remote.Host, body string) (string, string, error) {
	out, err := readShared(ctx, host, digestedReadScript(body))
	if err != nil {
		return "", "", err
	}
	i := strings.LastIndex(out, "\ndigest=")
	if i < 0 {
		return "", "", fmt.Errorf("read proxy state on %s: no snapshot digest", host.Name())
	}
	digest := strings.TrimSpace(out[i+len("\ndigest="):])
	if len(digest) != 64 {
		return "", "", fmt.Errorf("read proxy state on %s: malformed snapshot digest", host.Name())
	}
	return out[:i], digest, nil
}

// snapshotBody prints the snapshot: status and kind, then, for a Caddy or an
// absent container, the generation (caddyGenerationScript). It only reads,
// and writers run it again under the exclusive lock to compare.
func snapshotBody() string {
	var b strings.Builder
	b.WriteString("names=$(docker container ls -a --filter 'name=^/" + ContainerName + "$' --format '{{.Names}}')\n")
	b.WriteString("if [ -z \"$names\" ]; then\n")
	b.WriteString("  running=false\n")
	b.WriteString("  printf 'status=absent\\nkind=kamal-proxy\\n'\n")
	b.WriteString("else\n")
	b.WriteString("  running=$(docker container inspect -f '{{.State.Running}}' " + ContainerName + ")\n")
	b.WriteString("  kind=$(docker container inspect -f '{{with index .Config.Labels \"" + kindLabel + "\"}}{{.}}{{end}}' " + ContainerName + ")\n")
	b.WriteString("  if [ -z \"$kind\" ]; then kind=kamal-proxy; fi\n")
	b.WriteString("  printf 'status=%s\\nkind=%s\\n' \"$running\" \"$kind\"\n")
	b.WriteString("  if [ \"$kind\" != caddy ]; then printf 'gen=-1\\n'; exit 0; fi\n")
	b.WriteString("fi\n")
	b.WriteString(caddyGenerationScript())
	return b.String()
}

// readLockWait bounds how long a reader waits for the shared proxy lock, in
// seconds. A held lock (a writer, a journaled operation or a switch) makes
// the read report busy: an Unknown that a wait may clear.
const readLockWait = 15

// readLockScript takes proxy.flock shared for the rest of the script, or
// prints `lock=busy` and exits 0 when the wait runs out. Without flock it
// falls back to the writers' lock directory (then readers exclude each
// other too). It never waits on the switch fence, and it creates nothing:
// when <root> does not exist no writer has run (every writer creates it
// before it locks and Yoho never removes it), so the read takes no lock
// and, if <root> appeared by its end, prints `lock=busy` last instead.
func readLockScript() string {
	w := strconv.Itoa(readLockWait)
	return "lockf=" + remote.Quote(proxyLockFile()) + "\n" +
		"lockd=" + remote.Quote(release.Root+"/proxy.lock.d") + "\n" +
		"lockdir=$(dirname \"$lockf\")\n" +
		"if [ ! -d \"$lockdir\" ]; then\n" +
		"  trap 'if [ -d \"$lockdir\" ]; then printf \"\\nlock=busy\\n\"; fi' EXIT\n" +
		"elif type flock >/dev/null 2>&1; then\n" +
		"  exec 8>>\"$lockf\"\n" +
		"  if ! flock -s -w " + w + " 8; then printf 'lock=busy\\n'; exit 0; fi\n" +
		"else\n" +
		"  waited=0\n" +
		"  until mkdir \"$lockd\" 2>/dev/null; do\n" +
		"    waited=$((waited + 1))\n" +
		"    if [ \"$waited\" -ge " + w + " ]; then printf 'lock=busy\\n'; exit 0; fi\n" +
		"    sleep 1\n" +
		"  done\n" +
		"  trap 'rmdir \"$lockd\"' EXIT\n" +
		"fi\n"
}

// errReadBusy: a reader timed out on the shared proxy lock.
var errReadBusy = fmt.Errorf("%w: the proxy lock is held by a Proxy operation or switch", ErrProxyBusy)

// readShared runs a reader script that starts with readLockScript.
func readShared(ctx context.Context, host remote.Host, script string) (string, error) {
	out, err := host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return "", fmt.Errorf("read proxy state: %w", err)
	}
	if strings.HasPrefix(out, "lock=busy") || strings.HasSuffix(out, "\nlock=busy") {
		return "", errReadBusy
	}
	return out, nil
}

// snapshotCAS is the first thing a writer runs under the exclusive lock: it
// prints the snapshot again (body: snapshotBody or candidateBody) and
// compares its sha256 with the one the decision was made from. The
// classifier is a pure function of that output, so an equal digest is the
// same classification under the lock; anything else is a conflict and Go
// decides again. onConflict cleans up first.
func snapshotCAS(body, sum, onConflict string) string {
	var b strings.Builder
	b.WriteString("snapf=$(mktemp)\n")
	b.WriteString("(\n" + body + ") > \"$snapf\"\n")
	b.WriteString(hashShellScript("\"$snapf\"", "snapsum"))
	b.WriteString("rm -f \"$snapf\"\n")
	b.WriteString("if [ \"$snapsum\" != " + remote.Quote(sum) + " ]; then " + onConflict + "echo 'proxy state changed since it was read' >&2; exit " + strconv.Itoa(exitConflict) + "; fi\n")
	return b.String()
}

// caddyGenerationScript prints everything the classifier decides from, after
// the kind header: gen=, current's state and caddy blobs, the live config
// (only when $running is true; `live ERR` otherwise), every other generation
// directory (`old N` or `newer N`, then its caddy and state blobs), and
// gen/.pending. It only reads.
func caddyGenerationScript() string {
	var b strings.Builder
	b.WriteString("root=" + remote.Quote(caddyRoot()) + "\n")
	b.WriteString("gen=-1\n")
	b.WriteString("if [ -L \"$root/current\" ] || [ -e \"$root/current\" ]; then\n")
	b.WriteString("  dest=$(readlink \"$root/current\" || true)\n")
	b.WriteString("  base=$(basename \"$dest\")\n")
	b.WriteString("  case \"$base\" in ''|*[!0-9]*) ;; *) gen=\"$base\";; esac\n")
	b.WriteString("fi\n")
	b.WriteString("tmp=$(readlink \"$root/current.tmp\" 2>/dev/null || true)\n")
	b.WriteString("printf 'tmp=%s\\n' \"${tmp##*/}\"\n")
	b.WriteString("printf 'gen=%s\\n' \"$gen\"\n")
	b.WriteString("emit() {\n")
	b.WriteString("  if [ ! -e \"$2\" ]; then printf '%s ABSENT\\n' \"$1\"; return; fi\n")
	b.WriteString("  if [ ! -f \"$2\" ] || [ ! -s \"$2\" ]; then printf '%s EMPTY\\n' \"$1\"; return; fi\n")
	b.WriteString("  printf '%s %s\\n' \"$1\" \"$(wc -c < \"$2\" | tr -d ' ')\"\n")
	b.WriteString("  cat \"$2\"; printf '\\n'\n")
	b.WriteString("}\n")
	// current is resolved once: every file of the generation is read from
	// gen/<n>, so a commit that moves current meanwhile cannot mix two
	// generations. Writers compare-and-swap on the reported n.
	b.WriteString("if [ \"$gen\" != -1 ]; then emit state \"$root/gen/$gen/state.json\"; emit caddy \"$root/gen/$gen/caddy.json\"; else printf 'state ABSENT\\ncaddy ABSENT\\n'; fi\n")
	b.WriteString("live=$(mktemp)\n")
	b.WriteString("if [ \"$running\" = true ] && docker exec " + ContainerName + " curl -fsS localhost:2019/config/ > \"$live\"; then emit live \"$live\"; else printf 'live ERR\\n'; fi\n")
	b.WriteString("rm -f \"$live\"\n")
	b.WriteString("num() { v=$(printf '%s' \"$1\" | sed 's/^0*//'); [ -n \"$v\" ] || v=0; printf '%s' \"$v\"; }\n")
	b.WriteString("cur=-1\n")
	b.WriteString("if [ \"$gen\" != -1 ]; then cur=$(num \"$gen\"); fi\n")
	b.WriteString(listGenerationsScript("lst"))
	b.WriteString("if [ \"$lst\" = ERR ]; then printf 'gens ERR\\n'; else\n")
	b.WriteString("  printf 'gens ok\\n'\n")
	b.WriteString("  while IFS= read -r d; do\n")
	b.WriteString("    gn=$(num \"$d\")\n")
	b.WriteString("    if [ \"$cur\" != -1 ] && [ \"$gn\" -eq \"$cur\" ]; then continue; fi\n")
	b.WriteString("    if [ \"$cur\" = -1 ] || [ \"$gn\" -gt \"$cur\" ]; then printf 'newer %s\\n' \"$gn\"; else printf 'old %s\\n' \"$gn\"; fi\n")
	b.WriteString("    emit gcaddy \"$root/gen/$d/caddy.json\"\n")
	b.WriteString("    emit gstate \"$root/gen/$d/state.json\"\n")
	b.WriteString("  done < \"$lst\"\n")
	b.WriteString("  rm -f \"$lst\"\n")
	b.WriteString("fi\n")
	b.WriteString("emit pending \"$root/gen/.pending\"\n")
	b.WriteString("emit hwm \"$root/gen/.next\"\n")
	b.WriteString("printf '.\\n'\n")
	return b.String()
}

// listGenerationsScript sets $<v> to a temp file that lists every gen/<n>
// entry (numeric name, partial or complete, file or directory), or to ERR
// when gen/ exists but cannot be listed. It keeps ls's exit status: no
// pipeline. A missing gen/ lists nothing.
func listGenerationsScript(v string) string {
	var b strings.Builder
	b.WriteString(v + "=$(mktemp)\n")
	b.WriteString("if [ -e \"$root/gen\" ] || [ -L \"$root/gen\" ]; then\n")
	b.WriteString("  all=$(mktemp)\n")
	b.WriteString("  if ls -1A \"$root/gen\" > \"$all\"; then\n")
	b.WriteString("    while IFS= read -r e; do case \"$e\" in ''|*[!0-9]*) ;; *) printf '%s\\n' \"$e\";; esac; done < \"$all\" > \"$" + v + "\"\n")
	b.WriteString("    rm -f \"$all\"\n")
	b.WriteString("  else\n")
	b.WriteString("    rm -f \"$all\" \"$" + v + "\"; " + v + "=ERR\n")
	b.WriteString("  fi\n")
	b.WriteString("fi\n")
	return b.String()
}

func parseSnapshot(out string) (snapshot, error) {
	var s snapshot
	s.Gen = -1
	rest := out
	header := map[string]string{}
	for {
		line, next, ok := strings.Cut(rest, "\n")
		if !ok && line == "" {
			break
		}
		rest = next
		if !strings.Contains(line, "=") {
			rest = line + "\n" + rest
			break
		}
		k, v, _ := strings.Cut(line, "=")
		header[k] = v
		if k == "gen" {
			break
		}
		if !ok {
			break
		}
	}
	switch header["status"] {
	case "absent":
		s.Status = "absent"
	case "true":
		s.Status = "running"
	case "false", "stopped":
		s.Status = "stopped"
	default:
		if header["status"] == "" && strings.TrimSpace(out) != "" {
			return snapshot{}, fmt.Errorf("parse proxy state: %q", firstLine(out))
		}
		s.Status = header["status"]
	}
	s.Kind = Kind(header["kind"])
	if s.Kind == "" || s.Status == "absent" {
		s.Kind = KindKamal
	}
	// An absent container still has the Caddy generation it will start from.
	if s.Kind != KindCaddy && s.Status != "absent" {
		return s, nil
	}
	s.Tmp = header["tmp"]
	g, err := strconv.Atoi(header["gen"])
	if err != nil {
		return snapshot{}, fmt.Errorf("parse proxy state: bad gen %q", header["gen"])
	}
	s.Gen = g
	var state []byte
	state, rest, err = takeBlob(rest, "state")
	if err != nil {
		return snapshot{}, err
	}
	s.Caddy, rest, err = takeBlob(rest, "caddy")
	if err != nil {
		return snapshot{}, err
	}
	s.Live, rest, s.LiveErr, err = takeBlobOrErr(rest, "live")
	if err != nil {
		return snapshot{}, err
	}
	line, next, _ := strings.Cut(rest, "\n")
	switch line {
	case "gens ok":
	case "gens ERR":
		s.ListErr = true
	default:
		return snapshot{}, fmt.Errorf("parse proxy state: want gens, got %q", line)
	}
	rest = next
	for {
		line, next, _ := strings.Cut(rest, "\n")
		which, g, ok := strings.Cut(line, " ")
		if !ok || (which != "old" && which != "newer") {
			break
		}
		f := genFiles{}
		if f.Gen, err = strconv.Atoi(g); err != nil {
			return snapshot{}, fmt.Errorf("parse proxy state: bad generation %q", g)
		}
		if f.Caddy, rest, err = takeBlob(next, "gcaddy"); err != nil {
			return snapshot{}, err
		}
		if f.State, rest, err = takeBlob(rest, "gstate"); err != nil {
			return snapshot{}, err
		}
		if which == "old" {
			s.Old = append(s.Old, f)
		} else {
			s.Newer = append(s.Newer, f)
		}
	}
	if s.Pending, rest, err = takeBlob(rest, "pending"); err != nil {
		return snapshot{}, err
	}
	var hwm []byte
	if hwm, rest, err = takeBlob(rest, "hwm"); err != nil {
		return snapshot{}, err
	}
	if len(hwm) > 0 {
		if s.HighWater, err = strconv.Atoi(strings.TrimSpace(string(hwm))); err != nil || s.HighWater < 0 {
			return snapshot{}, fmt.Errorf("parse proxy state: bad gen/.next %q", hwm)
		}
	}
	if strings.TrimSpace(rest) != "." {
		return snapshot{}, fmt.Errorf("parse proxy state: missing end marker")
	}
	if s.Gen >= 0 {
		st, derr := decodeState(state)
		if derr != nil {
			s.StateErr = derr.Error()
		} else {
			s.State = st
		}
	}
	return s, nil
}

func stateUnreadable(why string) error {
	return fmt.Errorf("caddy state is unreadable (%s); repair %s/current/state.json from a generation under %s/gen, then retry (an empty or missing state is not zero routes)", why, caddyRoot(), caddyRoot())
}

func takeBlob(rest, name string) ([]byte, string, error) {
	b, rest, errStr, err := takeBlobOrErr(rest, name)
	if err != nil {
		return nil, rest, err
	}
	if errStr != "" {
		return nil, rest, fmt.Errorf("parse proxy state: %s: %s", name, errStr)
	}
	return b, rest, nil
}

func takeBlobOrErr(rest, name string) ([]byte, string, string, error) {
	line, next, ok := strings.Cut(rest, "\n")
	if !ok && line == "" {
		return nil, "", "", fmt.Errorf("parse proxy state: missing %s", name)
	}
	fields := strings.Fields(line)
	if len(fields) == 0 || fields[0] != name {
		return nil, rest, "", fmt.Errorf("parse proxy state: want %s, got %q", name, line)
	}
	if len(fields) == 2 && (fields[1] == "ABSENT" || fields[1] == "EMPTY") {
		return nil, next, "", nil
	}
	if len(fields) == 2 && fields[1] == "ERR" {
		return nil, next, "unavailable", nil
	}
	if len(fields) != 2 {
		return nil, rest, "", fmt.Errorf("parse proxy state: bad %s header %q", name, line)
	}
	n, err := strconv.Atoi(fields[1])
	if err != nil || n < 0 {
		return nil, rest, "", fmt.Errorf("parse proxy state: bad %s length %q", name, fields[1])
	}
	if n == 0 {
		return nil, next, "", nil
	}
	if len(next) < n {
		return nil, "", "", fmt.Errorf("parse proxy state: short %s (%d < %d)", name, len(next), n)
	}
	blob := []byte(next[:n])
	rest = next[n:]
	if strings.HasPrefix(rest, "\n") {
		rest = rest[1:]
	}
	return blob, rest, "", nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

type reconcileAction int

const (
	// reconcileOk: current is what Caddy serves (or, stopped, what it will
	// load), and its state.json is readable.
	reconcileOk reconcileAction = iota
	// reconcilePromote: Caddy serves N+1; current is linked to it.
	reconcilePromote
	// reconcileReload: Caddy serves a retained older generation; the valid
	// current is reloaded.
	reconcileReload
	// reconcileRerender: current/caddy.json is invalid, and Caddy serves the
	// render of current's state.json (or is stopped): state.json is rendered
	// into a valid next generation.
	reconcileRerender
	// reconcileRefuseNewerKept: Caddy is stopped and a newer generation
	// exists that may have been live; nothing is repaired automatically.
	reconcileRefuseNewerKept
	// reconcileUnknown: what Caddy serves cannot be proved from the inputs.
	reconcileUnknown
)

// classification is the classifier's total answer. Live is the state proved
// to serve (for a stopped Caddy: the state it loads on start); it is set
// only for Ok, Promote, Reload and Rerender. Reason explains Unknown and
// RefuseNewerKept. Transient marks an Unknown that a wait may clear (the
// admin API did not answer).
type classification struct {
	Action    reconcileAction
	Reason    string
	Transient bool
	Live      caddyState
	// Target is the generation a Promote links current to.
	Target int
}

// proven reports whether c names the routes that serve.
func (c classification) proven() bool {
	return c.Action != reconcileUnknown && c.Action != reconcileRefuseNewerKept
}

// ErrProxyGenerationUnknown: the Caddy generation that serves cannot be
// proved. Nothing was changed.
var ErrProxyGenerationUnknown = errors.New("the Caddy generation cannot be identified")

// unknownHint names the recovery path documented in ADR 0025 ("Caddy
// generation unknown").
const unknownHint = "nothing was changed. Recovery (docs/adr/0025-caddy-second-proxy.md, \"Caddy generation unknown\"): once the Caddy admin API answers and serves a stored generation, run `yoho proxy boot`; if it serves none, reload current by hand (`docker exec yoho-proxy caddy reload --config /etc/yoho-proxy/current/caddy.json --address localhost:2019`) or relink current to the generation that should serve, then run `yoho proxy boot`"

// err is the error a caller returns for a classification that names no
// serving generation.
func (c classification) err(host string) error {
	if c.Action == reconcileRefuseNewerKept {
		return fmt.Errorf("the Caddy generation on %s cannot be repaired safely: %s; nothing was changed. Check which generation should serve, remove the other from %s/gen/, then run `yoho proxy boot`", host, c.Reason, caddyRoot())
	}
	return fmt.Errorf("%w on %s: %s; %s", ErrProxyGenerationUnknown, host, c.Reason, unknownHint)
}

func unknown(transient bool, format string, args ...any) classification {
	return classification{Action: reconcileUnknown, Reason: fmt.Sprintf(format, args...), Transient: transient}
}

// classifyCurrent is the one read-only reconcile decision, for every reader
// of current. It is total: every input maps to exactly one action, and an
// input that does not prove what Caddy serves (no live config from a running
// Caddy, a missing or unreadable current, a live config that matches no
// stored generation) is Unknown, never Ok and never the stored state.
//
// A stopped Caddy serves nothing and loads current when it starts, so
// current is what it will serve. A complete newer generation may have been
// live before it stopped, so it refuses, unless gen/.pending proves it is
// N+1 fully staged by a locked commit: then it is rolled forward, as the
// commit path does. An absent container starts from current, so it is
// classified like a stopped one.
func classifyCurrent(s snapshot) classification {
	absent := s.Status == "absent"
	switch {
	case absent && s.Gen < 0 && len(s.Newer) == 0 && !s.ListErr:
		// No container and no generation: nothing serves or will.
		return classification{Action: reconcileOk}
	case !absent && s.Kind != KindCaddy:
		return classification{Action: reconcileOk}
	case !absent && s.Status != "running" && s.Status != "stopped":
		return unknown(false, "%s is in an unknown state %q", ContainerName, s.Status)
	case s.ListErr:
		return unknown(true, "%s/gen could not be listed", caddyRoot())
	case s.Gen < 0:
		return unknown(false, "current is missing: no generation is linked as %s/current", caddyRoot())
	}
	_, curErr := parseConfigObject(s.Caddy)
	if s.Status != "running" {
		// Every newer gen/<n> counts, partial or complete: only N+1,
		// complete and proved by gen/.pending, is rolled forward.
		if len(s.Newer) == 1 && s.Newer[0].complete() && pendingProves(s.Pending, s.Newer[0]) {
			st, _ := decodeState(s.Newer[0].State)
			return classification{Action: reconcilePromote, Live: st, Target: s.Newer[0].Gen}
		}
		if len(s.Newer) > 0 {
			return classification{Action: reconcileRefuseNewerKept, Reason: fmt.Sprintf("%s is %s and %d generation(s) newer than current exist (partial or complete) that may have been live", ContainerName, s.Status, len(s.Newer))}
		}
		if s.StateErr != "" {
			return unknown(false, "current/state.json is unreadable: %s", s.StateErr)
		}
		if curErr != nil {
			return classification{Action: reconcileRerender, Live: s.State}
		}
		return classification{Action: reconcileOk, Live: s.State}
	}
	if s.LiveErr != "" {
		return unknown(true, "the Caddy admin API did not answer")
	}
	live, err := canonicalJSON(s.Live)
	if err != nil {
		return unknown(true, "the Caddy admin API returned no valid config")
	}
	matches := func(b []byte) bool {
		c, err := canonicalJSON(b)
		return err == nil && bytes.Equal(c, live)
	}
	if curErr == nil && matches(s.Caddy) {
		if s.StateErr != "" {
			return unknown(false, "current/state.json is unreadable: %s", s.StateErr)
		}
		return classification{Action: reconcileOk, Live: s.State}
	}
	// Caddy may serve any newer generation, not only the newest: a later
	// writer can leave a partial one above it. The newest newer generation
	// whose config is live is promoted; partial ones never match.
	if g, ok := liveNewer(s.Newer, matches); ok {
		st, err := decodeState(g.State)
		if err != nil {
			return unknown(false, "Caddy serves generation %d, whose state.json is unreadable: %v", g.Gen, err)
		}
		return classification{Action: reconcilePromote, Live: st, Target: g.Gen}
	}
	if curErr != nil {
		if s.StateErr != "" {
			return unknown(false, "current/caddy.json is invalid and current/state.json is unreadable: %s", s.StateErr)
		}
		if rendered, err := Render(s.State.Settings, s.State.Routes); err == nil && matches(rendered) {
			return classification{Action: reconcileRerender, Live: s.State}
		}
		// Caddy serves a retained older generation: that is proved live;
		// the repair renders current's state.json over it.
		if st, ok := liveOld(s.Old, matches); ok {
			return classification{Action: reconcileRerender, Live: st}
		}
		return unknown(false, "current/caddy.json is invalid and the live config is not the render of current/state.json")
	}
	if s.StateErr != "" {
		return unknown(false, "current/state.json is unreadable: %s", s.StateErr)
	}
	if st, ok := liveOld(s.Old, matches); ok {
		return classification{Action: reconcileReload, Live: st}
	}
	return unknown(false, "the live config matches no stored generation (was it changed outside Yoho?)")
}

// liveNewer is the newest generation above current whose config Caddy
// serves. A partial generation has no valid config, so it never matches.
func liveNewer(newer []genFiles, matches func([]byte) bool) (genFiles, bool) {
	var best genFiles
	found := false
	for _, g := range newer {
		if len(g.Caddy) == 0 || !matches(g.Caddy) || (found && g.Gen <= best.Gen) {
			continue
		}
		best, found = g, true
	}
	return best, found
}

// liveOld is the state of the newest retained older generation whose
// config Caddy serves, when its state.json is readable.
func liveOld(old []genFiles, matches func([]byte) bool) (caddyState, bool) {
	best := -1
	var st caddyState
	for _, o := range old {
		if o.Gen <= best || !matches(o.Caddy) {
			continue
		}
		got, err := decodeState(o.State)
		if err != nil {
			continue
		}
		best, st = o.Gen, got
	}
	return st, best >= 0
}

// inspectCurrent reads the Caddy generation and classifies it. Read-only:
// List, dry runs, preflights, SourceSpecs and SwitchFinished use only this.
func inspectCurrent(ctx context.Context, host remote.Host) (snapshot, classification, error) {
	snap, err := readSnapshot(ctx, host)
	if err != nil {
		return snap, classification{}, err
	}
	return snap, classifyCurrent(snap), nil
}

// RepairCurrent applies the reconcile decision for host's Caddy generation
// with the production timing. Only confirmed, mutating actions call it.
func RepairCurrent(ctx context.Context, host remote.Host) error {
	_, err := repairCurrent(ctx, host, "", DefaultOpTiming())
	return err
}

// repairCurrent applies classifyCurrent until it is Ok, and returns the Ok
// snapshot. Every repair runs under the proxy lock and re-checks there what
// it was decided from (current's generation and the raw live config, or
// that Caddy is still stopped); a change in between is a conflict and the
// decision is made again, at most caddyRetries times. A transient Unknown
// (the admin API did not answer, or the read lock was busy) is classified again every AdminPoll for
// up to AdminWait. Any other Unknown, a RefuseNewerKept, or a transient one
// that outlasts the wait fails closed: nothing was changed. A missing
// current is first relinked under the lock, but only to the generation the
// live config proves.
func repairCurrent(ctx context.Context, host remote.Host, fenceOwner string, timing OpTiming) (snapshot, error) {
	deadline := time.Now().Add(timing.AdminWait)
	acts := 0
	for {
		snap, c, err := inspectCurrent(ctx, host)
		if err != nil {
			// Only a busy lock may clear by waiting; a failed read fails now.
			c = unknown(errors.Is(err, ErrProxyBusy), "the Caddy generation could not be read: %v", err)
		} else if (snap.Kind == KindCaddy || snap.Status == "absent") && snap.Gen < 0 && (len(snap.Newer) > 0 || snap.ListErr) {
			linked, lerr := recoverMissingCurrent(ctx, host, fenceOwner, []string{"caddy", "absent"})
			switch {
			case lerr != nil && !isConflict(lerr):
				c = unknown(snap.Status == "running", "current is missing: %v", lerr)
			case linked || lerr != nil:
				if acts++; acts > caddyRetries {
					return snapshot{}, fmt.Errorf("%w: the Caddy generation did not settle", ErrProxyBusy)
				}
				continue
			}
		}
		switch c.Action {
		case reconcileOk:
			return snap, nil
		case reconcileRefuseNewerKept:
			return snap, c.err(host.Name())
		case reconcileUnknown:
			if !c.Transient || !time.Now().Before(deadline) {
				return snap, c.err(host.Name())
			}
			select {
			case <-ctx.Done():
				return snap, ctx.Err()
			case <-time.After(timing.AdminPoll):
			}
			continue
		}
		if acts++; acts > caddyRetries {
			return snapshot{}, fmt.Errorf("%w: the Caddy generation did not settle", ErrProxyBusy)
		}
		if err := applyRepair(ctx, host, snap, c, fenceOwner); err != nil && !isConflict(err) {
			return snap, err
		}
	}
}

// applyRepair runs one repair action under the lock.
func applyRepair(ctx context.Context, host remote.Host, snap snapshot, c classification, fenceOwner string) error {
	action := c.Action
	switch {
	case snap.Status != "running" && action == reconcileRerender:
		return rerenderOffline(ctx, host, snap)
	case snap.Status != "running" && action == reconcilePromote:
		return runLocked(ctx, host, offlinePromoteScript(snap, c.Target, fenceOwner))
	case action == reconcileRerender:
		return commitState(ctx, host, snap, snap.State, fenceOwner)
	case action == reconcilePromote || action == reconcileReload:
		return repairLive(ctx, host, snap, c, fenceOwner)
	}
	return fmt.Errorf("proxy: no repair for %s", action)
}

// offlinePromoteScript links current to the pending-proved next generation
// for a stopped or absent Caddy, after the snapshot CAS and a re-check under
// the lock that current is still N, Caddy is not running, and gen/.pending
// still proves the next generation. Anything else is a conflict.
func offlinePromoteScript(snap snapshot, next int, fenceOwner string) string {
	prev := snap.Gen
	var b strings.Builder
	writeGuard(&b, guard{FenceOwner: fenceOwner, Allow: []string{"caddy", "absent"}})
	b.WriteString(snapshotCAS(snapshotBody(), snap.Digest, ""))
	b.WriteString("root=" + remote.Quote(caddyRoot()) + "\n")
	b.WriteString("gen=$(basename \"$(readlink \"$root/current\" || printf '%s' \"$root/current\")\")\n")
	b.WriteString("if [ \"$gen\" != " + remote.Quote(genName(prev)) + " ]; then echo 'proxy generation changed' >&2; exit " + strconv.Itoa(exitConflict) + "; fi\n")
	b.WriteString(containerQuery("c", ContainerName))
	b.WriteString(queryRunning("c", "run"))
	b.WriteString("if [ \"$run\" = true ]; then echo 'proxy started' >&2; exit " + strconv.Itoa(exitConflict) + "; fi\n")
	b.WriteString("dest=" + remote.Quote(genPath(next)) + "\n")
	b.WriteString("[ -s \"$dest/caddy.json\" ] && [ -s \"$dest/state.json\" ] || { echo 'proxy generation changed' >&2; exit " + strconv.Itoa(exitConflict) + "; }\n")
	b.WriteString(hashShellScript("\"$dest/caddy.json\"", "have"))
	b.WriteString("pend=" + remote.Quote(pendingPath()) + "\n")
	b.WriteString("pgen=$(sed -n 1p \"$pend\" 2>/dev/null || true)\n")
	b.WriteString("psha=$(sed -n 2p \"$pend\" 2>/dev/null || true)\n")
	b.WriteString("if [ \"$pgen\" != " + remote.Quote(strconv.Itoa(next)) + " ] || [ \"$psha\" != \"$have\" ]; then echo 'proxy generation changed' >&2; exit " + strconv.Itoa(exitConflict) + "; fi\n")
	b.WriteString("ln -sfn " + remote.Quote("gen/"+genName(next)) + " \"$root/current.tmp\"\n")
	b.WriteString(atomicSymlink("$root"))
	return b.String()
}

// rerenderOffline renders state.json into the next generation for a stopped
// Caddy, through the same locked CAS install the settings change uses.
func rerenderOffline(ctx context.Context, host remote.Host, snap snapshot) error {
	st := snap.State
	rendered, err := Render(st.Settings, st.Routes)
	if err != nil {
		return err
	}
	st.Generation = snap.allocGen()
	return installSettingsCAS(ctx, host, snap, st, rendered)
}

func (a reconcileAction) String() string {
	switch a {
	case reconcileOk:
		return "ok"
	case reconcilePromote:
		return "promote the live next generation"
	case reconcileReload:
		return "reload current over a retained older generation"
	case reconcileRerender:
		return "render state.json again over an invalid current/caddy.json"
	case reconcileRefuseNewerKept:
		return "refuse: a newer generation may have been live"
	case reconcileUnknown:
		return "unknown"
	}
	return fmt.Sprintf("reconcileAction(%d)", int(a))
}

// errInvalidConfig marks a Caddy config that is not exactly one JSON object.
var errInvalidConfig = errors.New("invalid caddy config")

// parseConfigObject is the one strict reader for Caddy configs: exactly one
// JSON object followed by EOF. Empty, whitespace, malformed, truncated,
// trailing data and non-object input are all errInvalidConfig.
func parseConfigObject(b []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidConfig, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%w: data after the object", errInvalidConfig)
	}
	obj, ok := v.(map[string]any)
	if !ok || obj == nil {
		return nil, fmt.Errorf("%w: not an object", errInvalidConfig)
	}
	return obj, nil
}

// configMarker is CaddyMarker of a config that passed parseConfigObject.
func configMarker(b []byte) (string, error) {
	if _, err := parseConfigObject(b); err != nil {
		return "", err
	}
	return CaddyMarker(b)
}

func canonicalJSON(b []byte) ([]byte, error) {
	obj, err := parseConfigObject(b)
	if err != nil {
		return nil, err
	}
	return json.Marshal(obj)
}

func sameCanonical(a, b []byte) bool {
	ca, ea := canonicalJSON(a)
	cb, eb := canonicalJSON(b)
	return ea == nil && eb == nil && bytes.Equal(ca, cb)
}

// errCommitSkip tells commitCaddy the snapshot needs no write.
var errCommitSkip = errors.New("caddy generation unchanged")

// commitCaddy re-reads the live generation and applies mutate on every
// attempt, including after an exit 75. A concurrent route written between
// attempts is therefore kept.
func commitCaddy(ctx context.Context, host remote.Host, fenceOwner string, timing OpTiming, mutate func(caddyState) (caddyState, error)) error {
	var last error
	for attempt := range caddyRetries {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(proxyRetryWait(attempt)):
			}
		}
		err := commitOnce(ctx, host, fenceOwner, timing, mutate)
		if err == nil || errors.Is(err, errCommitSkip) {
			return nil
		}
		last = err
		if !isConflict(err) {
			return err
		}
	}
	if last != nil {
		return fmt.Errorf("%w: %v", ErrProxyBusy, last)
	}
	return ErrProxyBusy
}

func isConflict(err error) bool {
	code, _, ok := exitCode(err)
	return ok && code == exitConflict
}

// pickGeneration names the generation a missing current must link to, only
// from proof, or -1 when there is no generation at all. The proof is, for a
// running Caddy, the newest complete generation its live config matches;
// otherwise the target a writer left in current.tmp (the non-atomic symlink
// fallback removes current before it renames current.tmp), or the only
// generation there is. Every gen/<n> entry counts, partial or complete: a
// listing error, or any generation newer than the proved one, is an error.
func pickGeneration(s snapshot) (int, error) {
	if s.ListErr {
		return -1, fmt.Errorf("proxy: current is missing and %s/gen could not be listed", caddyRoot())
	}
	gens := s.Newer // with current missing, every generation is newer
	if len(gens) == 0 {
		return -1, nil
	}
	cand := -1
	switch {
	case s.Status == "running":
		for _, g := range gens {
			if g.Gen > cand && g.complete() && sameCanonical(s.Live, g.Caddy) {
				cand = g.Gen
			}
		}
		if cand < 0 {
			return -1, fmt.Errorf("proxy: current is missing and no complete generation matches the running Caddy config")
		}
	default:
		tmp, err := strconv.Atoi(s.Tmp)
		for _, g := range gens {
			if err == nil && s.Tmp != "" && g.Gen == tmp && g.complete() {
				cand = g.Gen
			}
		}
		if cand < 0 && len(gens) == 1 && gens[0].complete() {
			cand = gens[0].Gen
		}
		if cand < 0 {
			return -1, fmt.Errorf("proxy: current is missing, %s is not running, and nothing proves which of %d generation(s) should be current", ContainerName, len(gens))
		}
	}
	for _, g := range gens {
		if g.Gen > cand {
			return -1, fmt.Errorf("proxy: current is missing and generation %d is newer than the proved generation %d", g.Gen, cand)
		}
	}
	return cand, nil
}

func recoverMissingCurrent(ctx context.Context, host remote.Host, fenceOwner string, allow []string) (bool, error) {
	out, digest, err := readDigested(ctx, host, candidateBody())
	if err != nil {
		return false, err
	}
	snap, err := parseSnapshot(out)
	if err != nil {
		return false, err
	}
	if snap.Gen >= 0 {
		return false, nil
	}
	n, err := pickGeneration(snap)
	if err != nil || n < 0 {
		return false, err
	}
	script := "set -eu\n" + proxyLockScript(release.Root+"/proxy") + relinkScript(genName(n), digest, fenceOwner, allow)
	rel, err := host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return false, mapProxyExit(host.Name(), err)
	}
	return strings.Contains(rel, "linked"), nil
}

// candidateBody reads the Caddy generation whatever kind of container
// exists (or none): the snapshot blobs, with status from the container.
func candidateBody() string {
	var b strings.Builder
	b.WriteString(containerQuery("c", ContainerName))
	b.WriteString(queryRunning("c", "running"))
	b.WriteString("if [ \"$running\" = true ]; then printf 'status=true\\n'; else printf 'status=false\\n'; fi\n")
	b.WriteString("printf 'kind=caddy\\n'\n")
	b.WriteString(caddyGenerationScript())
	return b.String()
}

// relinkScript links the missing current to name, only when the candidate
// snapshot it was picked from is unchanged under the lock (so no generation
// appeared, newer or not, since the pick).
func relinkScript(name, digest, fenceOwner string, allow []string) string {
	var b strings.Builder
	writeGuard(&b, guard{FenceOwner: fenceOwner, Allow: allow})
	b.WriteString(snapshotCAS(candidateBody(), digest, ""))
	b.WriteString("root=" + remote.Quote(caddyRoot()) + "\n")
	b.WriteString("if [ -L \"$root/current\" ] || [ -e \"$root/current\" ]; then printf 'present\\n'; exit 0; fi\n")
	b.WriteString("ln -sfn " + remote.Quote("gen/"+name) + " \"$root/current.tmp\"\n")
	b.WriteString(atomicSymlink("$root"))
	b.WriteString("printf 'linked\\n'\n")
	return b.String()
}

func refuseSwitchFence(ctx context.Context, host remote.Host, owner string) error {
	body, err := host.ReadFile(ctx, switchingPath(), false)
	if err != nil || len(body) == 0 {
		return nil
	}
	if owner != "" && fenceField(string(body), "id") == owner {
		return nil
	}
	return fmt.Errorf("%w: a Proxy switch is running on %s", ErrProxySwitching, host.Name())
}

// commitOnce is one commit attempt. It first repairs current to Ok
// (repairCurrent fails closed when the serving generation cannot be proved),
// then applies mutate to the proved state and commits it.
func commitOnce(ctx context.Context, host remote.Host, fenceOwner string, timing OpTiming, mutate func(caddyState) (caddyState, error)) error {
	snap, err := readSnapshotWait(ctx, host, timing)
	if err != nil {
		return err
	}
	if err := commitTarget(host.Name(), snap); err != nil {
		return err
	}
	if snap, err = repairCurrent(ctx, host, fenceOwner, timing); err != nil {
		return err
	}
	if err := commitTarget(host.Name(), snap); err != nil {
		return err
	}
	st, err := mutate(snap.State)
	if err != nil {
		return err
	}
	return commitState(ctx, host, snap, st, fenceOwner)
}

// readSnapshotWait is readSnapshot with a failed read retried every
// AdminPoll for up to AdminWait, the same bound repairCurrent gives a
// transient Unknown.
func readSnapshotWait(ctx context.Context, host remote.Host, timing OpTiming) (snapshot, error) {
	deadline := time.Now().Add(timing.AdminWait)
	for {
		// Only a busy lock is worth waiting on; a failed or malformed read
		// is not transient and fails now.
		snap, err := readSnapshot(ctx, host)
		if err == nil || !errors.Is(err, errReadBusy) || !time.Now().Before(deadline) {
			return snap, err
		}
		select {
		case <-ctx.Done():
			return snapshot{}, ctx.Err()
		case <-time.After(timing.AdminPoll):
		}
	}
}

// commitTarget refuses a commit to anything but a running Caddy.
func commitTarget(name string, snap snapshot) error {
	switch {
	case snap.Status == "absent":
		return fmt.Errorf("proxy: %s is not running", ContainerName)
	case snap.Status == "stopped":
		return fmt.Errorf("proxy: %s is stopped", ContainerName)
	case snap.Kind != KindCaddy:
		return kindChanged(name, snap.Kind)
	}
	return nil
}

// commitState renders st as the generation after snap's and commits it
// under the lock, compare-and-swap on current's generation and the raw live
// config snap was read with.
func commitState(ctx context.Context, host remote.Host, snap snapshot, st caddyState, fenceOwner string) error {
	if snap.Gen < 0 || len(snap.Live) == 0 {
		return fmt.Errorf("proxy: commit without a proved current generation")
	}
	rendered, err := Render(st.Settings, st.Routes)
	if err != nil {
		return err
	}
	st.Generation = snap.allocGen()
	stateJSON, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	stateJSON = append(stateJSON, '\n')
	id, err := randHex(8)
	if err != nil {
		return err
	}
	stage := path.Join(caddyRoot(), "gen", ".stage-"+id)
	if err := host.WriteFile(ctx, path.Join(stage, "state.json"), stateJSON, 0o644, false); err != nil {
		return err
	}
	if err := host.WriteFile(ctx, path.Join(stage, "caddy.json"), rendered, 0o644, false); err != nil {
		return err
	}
	livePath := path.Join(caddyRoot(), "gen", ".live-"+id)
	if err := host.WriteFile(ctx, livePath, snap.Live, 0o644, false); err != nil {
		return err
	}
	script := commitScript(snap.Gen, st.Generation, snap.Digest, stage, livePath, fenceOwner)
	if err := runLocked(ctx, host, script); err != nil {
		return mapProxyExit(host.Name(), err)
	}
	return nil
}

func conflictErr() error {
	return &remote.ExitError{Code: exitConflict, Stderr: "proxy generation changed"}
}

func repairScript(snap snapshot, c classification, liveSeen, fenceOwner string) string {
	action := c.Action
	var b strings.Builder
	writeGuard(&b, guard{FenceOwner: fenceOwner, Allow: []string{"caddy"}})
	b.WriteString(snapshotCAS(snapshotBody(), snap.Digest, "rm -f "+remote.Quote(liveSeen)+"; "))
	b.WriteString("root=" + remote.Quote(caddyRoot()) + "\n")
	b.WriteString("gen=$(basename \"$(readlink \"$root/current\" || printf '%s' \"$root/current\")\")\n")
	b.WriteString("want=" + remote.Quote(genName(snap.Gen)) + "\n")
	b.WriteString("if [ \"$gen\" != \"$want\" ]; then echo 'proxy generation changed' >&2; exit " + strconv.Itoa(exitConflict) + "; fi\n")
	b.WriteString("live=$(mktemp)\n")
	b.WriteString("docker exec " + ContainerName + " curl -fsS localhost:2019/config/ > \"$live\"\n")
	// The raw bytes Go decided from must still be what Caddy serves. A change
	// is a conflict: the caller re-reads and decides again.
	b.WriteString("cmp -s \"$live\" " + remote.Quote(liveSeen) + " || exit " + strconv.Itoa(exitConflict) + "\n")
	switch action {
	case reconcilePromote:
		b.WriteString("ln -sfn " + remote.Quote("gen/"+genName(c.Target)) + " \"$root/current.tmp\"\n")
		b.WriteString(atomicSymlink("$root"))
		b.WriteString("exit " + strconv.Itoa(exitConflict) + "\n")
	case reconcileReload:
		// The generation checked above, by its own path: not a second
		// lookup of current.
		b.WriteString("docker exec " + ContainerName + " caddy reload --config " + remote.Quote("/etc/yoho-proxy/gen/"+genName(snap.Gen)+"/caddy.json") + " --address localhost:2019\n")
		b.WriteString("echo 'warning: caddy config drifted; reloaded the stored generation' >&2\n")
	}
	b.WriteString("rm -f " + remote.Quote(liveSeen) + "\n")
	return b.String()
}

func commitScript(prev, next int, digest, stage, livePath, fenceOwner string) string {
	var b strings.Builder
	writeGuard(&b, guard{FenceOwner: fenceOwner, Allow: []string{"caddy"}})
	root := caddyRoot()
	b.WriteString("root=" + remote.Quote(root) + "\n")
	b.WriteString("stage=" + remote.Quote(stage) + "\n")
	b.WriteString("cleanup() { rm -rf \"$stage\"; }\n")
	b.WriteString(snapshotCAS(snapshotBody(), digest, "cleanup; rm -f "+remote.Quote(livePath)+"; "))
	b.WriteString("num() { n=$(printf '%s' \"$1\" | sed 's/^0*//'); if [ -z \"$n\" ]; then n=0; fi; printf '%s' \"$n\"; }\n")
	b.WriteString("if [ -L \"$root/current\" ] || [ -d \"$root/current\" ]; then\n")
	b.WriteString("  gen=$(basename \"$(readlink \"$root/current\" || basename \"$root/current\")\")\n")
	b.WriteString("else\n")
	b.WriteString("  gen=\n")
	b.WriteString("fi\n")
	if prev < 0 {
		b.WriteString("if [ -z \"$gen\" ]; then cleanup; echo 'proxy has no current generation' >&2; exit 1; fi\n")
		b.WriteString("cleanup; echo 'proxy generation changed' >&2; exit " + strconv.Itoa(exitConflict) + "\n")
	} else {
		b.WriteString("want=" + remote.Quote(genName(prev)) + "\n")
		b.WriteString("if [ \"$gen\" != \"$want\" ]; then cleanup; echo 'proxy generation changed' >&2; exit " + strconv.Itoa(exitConflict) + "; fi\n")
	}
	b.WriteString("live=$(mktemp)\n")
	b.WriteString("docker exec " + ContainerName + " curl -fsS localhost:2019/config/ > \"$live\" || { cleanup; rm -f \"$live\"; echo 'caddy admin api unreachable' >&2; exit 1; }\n")
	b.WriteString("cmp -s \"$live\" " + remote.Quote(livePath) + " || { cleanup; rm -f \"$live\" " + remote.Quote(livePath) + "; echo 'proxy generation changed' >&2; exit " + strconv.Itoa(exitConflict) + "; }\n")
	b.WriteString("rm -f \"$live\" " + remote.Quote(livePath) + "\n")
	if prev >= 0 {
		b.WriteString("wantn=$(num " + remote.Quote(genName(prev)) + ")\n")
		b.WriteString("for d in \"$root\"/gen/[0-9]*; do\n")
		b.WriteString("  [ -d \"$d\" ] || continue\n")
		b.WriteString("  mn=$(num \"$(basename \"$d\")\")\n")
		b.WriteString("  if [ \"$mn\" -gt \"$wantn\" ]; then rm -rf \"$d\"; fi\n")
		b.WriteString("done\n")
	}
	dest := path.Join(root, "gen", genName(next))
	b.WriteString(adoptPendingScript(remote.Quote(dest), next))
	b.WriteString(bumpHighWaterScript(strconv.Itoa(next)))
	b.WriteString(writePendingScript(next, stage+"/caddy.json"))
	b.WriteString("mv \"$stage\" " + remote.Quote(dest) + "\n")
	old := ""
	if prev >= 0 {
		old = path.Join(root, "gen", genName(prev), "caddy.json")
	}
	cfg := "/etc/yoho-proxy/gen/" + genName(next) + "/caddy.json"
	b.WriteString("if [ -n " + remote.Quote(old) + " ] && cmp -s " + remote.Quote(old) + " " + remote.Quote(path.Join(dest, "caddy.json")) + "; then\n")
	b.WriteString("  :\n")
	b.WriteString("else\n")
	b.WriteString("  if ! docker exec " + ContainerName + " caddy reload --config " + remote.Quote(cfg) + " --address localhost:2019; then\n")
	b.WriteString("    rm -rf " + remote.Quote(dest) + "\n")
	b.WriteString("    exit " + strconv.Itoa(exitReload) + "\n")
	b.WriteString("  fi\n")
	b.WriteString("fi\n")
	b.WriteString("ln -sfn " + remote.Quote("gen/"+genName(next)) + " \"$root/current.tmp\"\n")
	b.WriteString(atomicSymlink("$root"))
	if prev > 4 {
		b.WriteString("keep=$(( $(num " + remote.Quote(genName(prev)) + ") - 4 ))\n")
		b.WriteString("for d in \"$root\"/gen/[0-9]*; do\n")
		b.WriteString("  [ -d \"$d\" ] || continue\n")
		b.WriteString("  mn=$(num \"$(basename \"$d\")\")\n")
		b.WriteString("  if [ \"$mn\" -lt \"$keep\" ]; then rm -rf \"$d\"; fi\n")
		b.WriteString("done\n")
	}
	return b.String()
}

func atomicSymlink(rootVar string) string {
	// GNU coreutils and busybox mv both accept -T. Probe once per commit;
	// the fallback still runs under the lock, and reconcile repairs a
	// missing current from the newest matching generation.
	return "if mv --help 2>&1 | grep -q -- -T; then mv -fT \"$root/current.tmp\" \"$root/current\"; else rm -f \"$root/current\" && mv \"$root/current.tmp\" \"$root/current\"; fi\n"
}

type guard struct {
	FenceOwner string
	Allow      []string
}

func writeGuard(b *strings.Builder, g guard) {
	b.WriteString("sw=" + remote.Quote(switchingPath()) + "\n")
	b.WriteString("if [ -f \"$sw\" ]; then\n")
	b.WriteString("  fid=$(sed -n 's/^id=//p' \"$sw\" | head -n 1)\n")
	if g.FenceOwner != "" {
		b.WriteString("  if [ \"$fid\" != " + remote.Quote(g.FenceOwner) + " ]; then\n")
	}
	b.WriteString("    echo 'a Proxy switch is running; retry after it ends, or run `yoho proxy switch --abort` if it crashed' >&2\n")
	b.WriteString("    exit " + strconv.Itoa(exitFence) + "\n")
	if g.FenceOwner != "" {
		b.WriteString("  fi\n")
	}
	b.WriteString("fi\n")
	// The live kind: yoho-proxy, else yoho-proxy-old, else absent. `container
	// ls` prints nothing for an absent container and fails when Docker does,
	// so a failed query refuses instead of reading as absent or kamal-proxy.
	b.WriteString(containerQuery("kp", ContainerName))
	b.WriteString(containerQuery("ko", ContainerName+"-old"))
	b.WriteString("k=absent\n")
	b.WriteString("if [ -n \"$kp\" ]; then k=" + queryField("kp", qKind) + "; elif [ -n \"$ko\" ]; then k=" + queryField("ko", qKind) + "; fi\n")
	b.WriteString("[ -n \"$k\" ] || k=kamal-proxy\n")
	b.WriteString("ok=\n")
	for _, allow := range g.Allow {
		b.WriteString("if [ \"$k\" = " + remote.Quote(allow) + " ]; then ok=1; fi\n")
	}
	b.WriteString("if [ -z \"$ok\" ]; then echo \"proxy kind drift: live=$k\" >&2; exit " + strconv.Itoa(exitKind) + "; fi\n")
}

// containerQuery assigns "<id>|<state>|<kind label>|<config label>" for the
// container named name to the shell variable v, or "" when it does not
// exist. `container ls` prints nothing for an absent container and fails when
// Docker does, so a failed query exits instead of reading as absent, stopped
// or kamal-proxy.
func containerQuery(v, name string) string {
	format := "{{.ID}}|{{.State}}|{{.Label \"" + kindLabel + "\"}}|{{.Label \"" + configLabel + "\"}}"
	return "if ! " + v + "=$(docker container ls -a --no-trunc --filter " + remote.Quote("name=^/"+name+"$") + " --format " + remote.Quote(format) + "); then\n" +
		"  echo " + remote.Quote("cannot read the "+name+" container") + " >&2\n" +
		"  exit 1\n" +
		"fi\n"
}

// Fields of a containerQuery result.
const (
	qID = iota + 1
	qState
	qKind
	qConfig
)

// queryField is a shell expression for field n of the containerQuery result
// in v ("" when v is "").
func queryField(v string, n int) string {
	return "$(printf '%s\\n' \"$" + v + "\" | cut -d'|' -f" + strconv.Itoa(n) + ")"
}

// queryRunning sets out to true when the queried container is running and
// to false otherwise (stopped or absent).
func queryRunning(v, out string) string {
	return out + "=false\n" +
		"if [ \"" + queryField(v, qState) + "\" = running ]; then " + out + "=true; fi\n"
}

func runLocked(ctx context.Context, host remote.Host, body string) error {
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString(proxyLockScript(release.Root + "/proxy"))
	b.WriteString(body)
	return host.Run(ctx, remote.Cmd{Script: b.String()})
}

func mapProxyExit(server string, err error) error {
	if err == nil {
		return nil
	}
	code, stderr, ok := exitCode(err)
	if !ok {
		return err
	}
	switch code {
	case exitConflict:
		return err
	case exitKind:
		return fmt.Errorf("%w: the Proxy on %s changed; run the deploy again (%s)", ErrProxyKindChanged, server, strings.TrimSpace(stderr))
	case exitFence:
		return fmt.Errorf("%w: a Proxy switch is running on %s; retry after it ends, or run `yoho proxy switch --abort` if it crashed", ErrProxySwitching, server)
	case exitLease:
		return fmt.Errorf("%w: %s", ErrProxySwitchLeaseLost, strings.TrimSpace(stderr))
	case exitReload:
		return fmt.Errorf("caddy reload failed: %s", strings.TrimSpace(stderr))
	case exitDrift:
		return err
	default:
		return err
	}
}

func kindChanged(server string, live Kind) error {
	if live == "" {
		live = KindKamal
	}
	return fmt.Errorf("%w: the Proxy on %s is now %s; run the deploy again", ErrProxyKindChanged, server, live)
}

func exitCode(err error) (int, string, bool) {
	var ee *remote.ExitError
	if errors.As(err, &ee) {
		return ee.Code, ee.Stderr, true
	}
	return 0, "", false
}

func randHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func installSettingsCAS(ctx context.Context, host remote.Host, snap snapshot, st caddyState, rendered []byte) error {
	prev := snap.Gen
	id, err := randHex(4)
	if err != nil {
		return err
	}
	stage := caddyRoot() + "/gen/.stage-" + id
	stateJSON, err := jsonMarshal(st)
	if err != nil {
		return err
	}
	if err := host.WriteFile(ctx, stage+"/state.json", stateJSON, 0o644, false); err != nil {
		return err
	}
	if err := host.WriteFile(ctx, stage+"/caddy.json", rendered, 0o644, false); err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString(proxyLockScript(release.Root + "/proxy"))
	writeGuard(&b, guard{Allow: []string{"caddy", "absent"}})
	b.WriteString(snapshotCAS(snapshotBody(), snap.Digest, "rm -rf "+remote.Quote(stage)+"; "))
	b.WriteString("root=" + remote.Quote(caddyRoot()) + "\n")
	b.WriteString("gen=$(basename \"$(readlink \"$root/current\" || basename \"$root/current\")\")\n")
	b.WriteString("want=" + remote.Quote(genName(prev)) + "\n")
	b.WriteString("if [ \"$gen\" != \"$want\" ]; then rm -rf " + remote.Quote(stage) + "; echo 'proxy generation changed' >&2; exit " + strconv.Itoa(exitConflict) + "; fi\n")
	b.WriteString(containerQuery("c", ContainerName))
	b.WriteString(queryRunning("c", "run"))
	b.WriteString("if [ \"$run\" = true ]; then rm -rf " + remote.Quote(stage) + "; echo 'proxy generation changed' >&2; exit " + strconv.Itoa(exitConflict) + "; fi\n")
	b.WriteString("dest=$(printf '%s/gen/%010d' \"$root\" " + strconv.Itoa(st.Generation) + ")\n")
	b.WriteString(adoptPendingScript("\"$dest\"", st.Generation))
	b.WriteString(bumpHighWaterScript(strconv.Itoa(st.Generation)))
	b.WriteString(writePendingScript(st.Generation, stage+"/caddy.json"))
	b.WriteString("mv " + remote.Quote(stage) + " \"$dest\"\n")
	b.WriteString("ln -sfn \"gen/$(basename \"$dest\")\" \"$root/current.tmp\"\n")
	b.WriteString(atomicSymlink("$root"))
	if err := host.Run(ctx, remote.Cmd{Script: b.String()}); err != nil {
		return mapProxyExit(host.Name(), err)
	}
	return nil
}

func adoptPendingScript(shellDest string, next int) string {
	var b strings.Builder
	b.WriteString("if [ -e " + shellDest + " ]; then\n")
	b.WriteString("  " + hashShellScript(shellDest+"/caddy.json", "have"))
	b.WriteString("  pend=" + remote.Quote(pendingPath()) + "\n")
	b.WriteString("  pgen=$(sed -n 1p \"$pend\" 2>/dev/null || true)\n")
	b.WriteString("  psha=$(sed -n 2p \"$pend\" 2>/dev/null || true)\n")
	b.WriteString("  if [ \"$pgen\" = " + remote.Quote(strconv.Itoa(next)) + " ] && [ -n \"$have\" ] && [ \"$psha\" = \"$have\" ] && [ -s " + shellDest + "/state.json ]; then\n")
	b.WriteString("    ln -sfn " + remote.Quote("gen/"+genName(next)) + " \"$root/current.tmp\"\n")
	b.WriteString(atomicSymlink("$root"))
	b.WriteString("    echo 'promoted interrupted generation' >&2\n")
	b.WriteString("    exit " + strconv.Itoa(exitConflict) + "\n")
	b.WriteString("  fi\n")
	b.WriteString("  rm -rf " + shellDest + "\n")
	b.WriteString("fi\n")
	return b.String()
}

func hashShellScript(shellFile, varName string) string {
	return "if command -v sha256sum >/dev/null 2>&1; then " + varName + "=$(sha256sum " + shellFile + " | awk '{print $1}'); else " + varName + "=$(shasum -a 256 " + shellFile + " | awk '{print $1}'); fi\n"
}

func pendingPath() string { return caddyRoot() + "/gen/.pending" }

func writePendingScript(next int, caddyFile string) string {
	return hashShellScript(remote.Quote(caddyFile), "pendsha") +
		"printf '%s\\n%s\\n' " + remote.Quote(strconv.Itoa(next)) + " \"$pendsha\" > " + remote.Quote(pendingPath()) + "\n"
}
