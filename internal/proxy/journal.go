package proxy

// A journaled Proxy operation is one detached script on the Server that holds
// proxy.flock for its whole run, owns the fence, and appends every step to a
// journal before and after it acts. `yoho proxy switch` and a Caddy boot that
// recreates the container are both journaled operations.
//
// Journal (append-only, one record per line, values never contain spaces):
//
//	step=<name> phase=begin [key=value ...]
//	step=<name> phase=done  [key=value ...]
//	note=<word>                         a refusal reason (conflict, fence-held)
//	result=<done|rolled_back|refused|needs_human> [reason=<word>]
//	exited=<rc>                         start.sh: run.sh and its trap ended
//
// run.sh writes the result before it removes the fence and releases the lock.
// run.sh exits 0 once the operation is settled (any terminal result, fence
// released) and non-zero when it or its recovery failed. An operation is
// finished only with a terminal result, exited=0, and a fence that no longer
// names it (opFinished). Until then its directory and recover.sh stay, and
// only its owner (the caller that launched it) ever removes the directory.
//
// The last result line is the outcome. needs_human is not final: recovery
// runs again. The first recovery of an operation records
// direction=forward|backward; every later recovery follows that record, so
// a later needs_human (or a stopped container) never reverses a decision. Recovery (settle.sh) is forward-only once finalize began: the
// recorded Proxy may be gone, so it starts a stopped replacement and checks
// it answers. Before finalize it rolls forward only when the verify step is
// done and the replacement is the running, labelled yoho-proxy; otherwise it
// undoes every begun step in reverse, restoring containers and the Caddy
// `current` generation, then removes the fence. It first confirms the
// recorded Proxy still exists, so an undo never removes the only Proxy. A
// failed check or undo leaves the fence and ends needs_human.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// opStep is one journaled step. Run executes between the begin and done
// records under `set -eu`; any failure exits run.sh, whose EXIT trap settles.
type opStep struct {
	Name string
	// Run is the step body. Empty is a marker step.
	Run string
	// Begin and Done are extra journal fields, as shell words ("old=$old").
	Begin, Done string
	// Undo restores what Run may have changed. It must be idempotent and work
	// whether Run finished, partly ran, or never ran.
	Undo string
	// Mutates marks a step that changes containers or generations: once one
	// began, a rollback ends rolled_back instead of refused.
	Mutates bool
}

// journalOp is one operation's plan. Go precomputes everything; the scripts
// never parse JSON.
type journalOp struct {
	ID  string // fence id: hex for a switch, boot-<hex> for a boot
	Dir string // Server directory with the journal and the scripts
	// Kind is written to the fence: the kind the Server will have.
	Kind Kind
	// Live is the kind the Server had.
	Live Kind
	// Op names the operation in the fence ("switch" or "boot").
	Op    string
	Steps []opStep
	// OldReady proves the restored yoho-proxy answers (a shell condition).
	OldReady string
	// NewReady proves the replacement yoho-proxy answers (a shell condition).
	// Recovery past finalize uses it: the recorded Proxy may be gone.
	NewReady string
	// Temp is a private container the operation may leave behind, or "".
	Temp string
	// Timing is every wait the scripts make.
	Timing OpTiming
}

// OpTiming is every wait and retry window of a journaled operation: the
// scripts get them baked into the bundle and Go uses them while it waits.
// Production uses DefaultOpTiming; tests pass small values. Shell windows are
// whole seconds because POSIX sleep takes integers; 0 retries without sleeping.
type OpTiming struct {
	// LockWait is how long start.sh waits for proxy.flock, in seconds.
	LockWait int
	// ReadyTries is how many times a readiness check runs before the step
	// fails, ReadySleep seconds apart.
	ReadyTries, ReadySleep int
	// Verify is how long public probes retry, ProbeSleep seconds apart.
	Verify     time.Duration
	ProbeSleep int
	// Poll is how often Go reads the journal.
	Poll time.Duration
	// BootDeadline bounds how long a boot waits for its operation.
	BootDeadline time.Duration
	// AdminWait bounds how long a plain Caddy start waits for the admin API,
	// polled every AdminPoll.
	AdminWait, AdminPoll time.Duration
}

// DefaultOpTiming returns the production windows.
func DefaultOpTiming() OpTiming {
	return OpTiming{
		LockWait:     120,
		ReadyTries:   30,
		ReadySleep:   1,
		Verify:       120 * time.Second,
		ProbeSleep:   2,
		Poll:         50 * time.Millisecond,
		BootDeadline: 5 * time.Minute,
		AdminWait:    30 * time.Second,
		AdminPoll:    250 * time.Millisecond,
	}
}

// timingOr returns *t, or the defaults when t is nil.
func timingOr(t *OpTiming) OpTiming {
	if t == nil {
		return DefaultOpTiming()
	}
	return *t
}

const (
	resultDone       = "done"
	resultRolledBack = "rolled_back"
	resultRefused    = "refused"
	resultNeedsHuman = "needs_human"
)

var opIDRE = regexp.MustCompile(`^(boot-)?[0-9a-f]{6,32}$`)

// opDirFor maps a fence id to its operation directory. The id is checked so a
// tampered fence cannot name another path.
func opDirFor(id string) (string, error) {
	if !opIDRE.MatchString(id) {
		return "", fmt.Errorf("proxy fence id %q is not a Yoho operation id", id)
	}
	if rest, ok := strings.CutPrefix(id, "boot-"); ok {
		return caddyRoot() + "/boot/" + rest, nil
	}
	return switchDir(id), nil
}

func proxyLockFile() string { return release.Root + "/proxy.flock" }

// opPrelude is shared by run.sh and settle.sh. Functions named q_* only read;
// they are the only functions a script may call inside if, && or ||.
func (op journalOp) prelude(inject bool) string {
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString("dir=" + remote.Quote(op.Dir) + "\n")
	b.WriteString("fence=" + remote.Quote(switchingPath()) + "\n")
	b.WriteString("id=" + remote.Quote(op.ID) + "\n")
	b.WriteString("root=" + remote.Quote(caddyRoot()) + "\n")
	b.WriteString("j() { printf '%s\\n' \"$1\" >> \"$dir/journal\"; }\n")
	if inject {
		// Fault injection for tests: a file in the operation directory names
		// one point. It is consumed so recovery never trips it again.
		b.WriteString("inject() {\n")
		b.WriteString("  if [ -f \"$dir/kill\" ] && [ \"$(cat \"$dir/kill\")\" = \"$1\" ]; then rm -f \"$dir/kill\"; kill -9 $$; fi\n")
		b.WriteString("  if [ -f \"$dir/fail\" ] && [ \"$(cat \"$dir/fail\")\" = \"$1\" ]; then rm -f \"$dir/fail\"; echo \"injected failure at $1\" >&2; exit 1; fi\n")
		b.WriteString("}\n")
	} else {
		b.WriteString("inject() { :; }\n")
	}
	b.WriteString("begin() { j \"step=$1 phase=begin${2:+ $2}\"; inject \"$1:begin\"; }\n")
	b.WriteString("finish() { inject \"$1:done\"; j \"step=$1 phase=done${2:+ $2}\"; }\n")
	b.WriteString("q_grep() { rc=0; grep -q \"$1\" \"$dir/journal\" || rc=$?; if [ \"$rc\" -gt 1 ]; then echo 'proxy journal unreadable' >&2; exit 1; fi; [ \"$rc\" = 0 ]; }\n")
	b.WriteString("q_began() { q_grep \"^step=$1 phase=begin\"; }\n")
	b.WriteString("q_done() { q_grep \"^step=$1 phase=done\"; }\n")
	b.WriteString("q_val() { awk -v s=\"step=$1\" -v k=\"$2=\" '$1 == s { for (i = 2; i <= NF; i++) if (index($i, k) == 1) v = substr($i, length(k) + 1) } END { print v }' \"$dir/journal\"; }\n")
	b.WriteString("q_result() { awk '/^result=/ { sub(/^result=/, \"\"); split($0, f, \" \"); r = f[1] } END { print r }' \"$dir/journal\"; }\n")
	// Absence and a failed read differ: ls fails when Docker does, and prints
	// nothing when the container is absent.
	b.WriteString("q_cid() { docker container ls -a --no-trunc --filter \"name=^/$1\\$\" --format '{{.ID}}'; }\n")
	b.WriteString("q_name() { docker container ls -a --no-trunc --filter \"id=$1\" --format '{{.Names}}'; }\n")
	b.WriteString("q_label() { docker container inspect -f \"{{with index .Config.Labels \\\"$2\\\"}}{{.}}{{end}}\" \"$1\"; }\n")
	b.WriteString("q_running() { docker container inspect -f '{{.State.Running}}' \"$1\"; }\n")
	b.WriteString("q_current() {\n")
	b.WriteString("  if [ -L \"$root/current\" ]; then t=$(readlink \"$root/current\"); basename \"$t\"; return 0; fi\n")
	b.WriteString("  if [ -e \"$root/current\" ]; then echo 'caddy current is not a symlink' >&2; exit 1; fi\n")
	b.WriteString("  printf 'none\\n'\n")
	b.WriteString("}\n")
	b.WriteString("q_fence_id() { if [ -f \"$fence\" ]; then awk -F= '$1 == \"id\" { print $2; exit }' \"$fence\"; fi; }\n")
	return b.String()
}

// waitReady polls cond (a shell condition) ReadyTries times, ReadySleep
// seconds apart.
func (t OpTiming) waitReady(cond, what string) string {
	return "i=0\n" +
		"while :; do\n" +
		"  if " + cond + "; then break; fi\n" +
		"  i=$((i + 1))\n" +
		"  if [ \"$i\" -ge " + strconv.Itoa(t.ReadyTries) + " ]; then echo " + remote.Quote(what+" is not ready") + " >&2; exit 1; fi\n" +
		"  sleep " + strconv.Itoa(t.ReadySleep) + "\n" +
		"done\n"
}

func caddyReadyCond(container, marker string) string {
	if marker == "" {
		return "docker exec " + container + " curl -fsS localhost:2019/config/ >/dev/null 2>&1"
	}
	return "docker exec " + container + " curl -fsS " + remote.Quote("localhost:2019/id/"+marker) + " >/dev/null 2>&1"
}

func kamalReadyCond(container string) string {
	return "docker exec " + container + " kamal-proxy list >/dev/null 2>&1"
}

// runScript is the detached executor body.
func (op journalOp) runScript() string {
	var b strings.Builder
	b.WriteString(op.prelude(true))
	b.WriteString("settled=0\n")
	// Any exit before the end settles backwards (or forwards past verify, when
	// the recorded Proxy is already gone). recover.sh records needs_human when
	// that fails.
	b.WriteString("on_exit() {\n")
	b.WriteString("  if [ \"$settled\" = 1 ]; then return 0; fi\n")
	b.WriteString("  settled=1\n")
	b.WriteString("  rc=0\n")
	b.WriteString("  sh \"$dir/recover.sh\" trap || rc=$?\n")
	b.WriteString("  if [ \"$rc\" != 0 ]; then echo 'proxy operation could not be undone; the fence stays' >&2; exit 1; fi\n")
	b.WriteString("  exit 0\n")
	b.WriteString("}\n")
	b.WriteString("trap on_exit EXIT\n")
	for _, s := range op.Steps {
		b.WriteString("begin " + s.Name)
		if s.Begin != "" {
			b.WriteString(" " + s.Begin)
		}
		b.WriteString("\n")
		b.WriteString(s.Run)
		b.WriteString("finish " + s.Name)
		if s.Done != "" {
			b.WriteString(" " + s.Done)
		}
		b.WriteString("\n")
	}
	b.WriteString("j \"result=" + resultDone + "\"\n")
	// A fault point between the result and the fence release.
	b.WriteString("inject result:done\n")
	b.WriteString("settled=1\n")
	b.WriteString("rm -f \"$fence\"\n")
	return b.String()
}

// fenceStep creates the fence first. A fence held by anyone else refuses
// without touching it.
func (op journalOp) fenceStep() opStep {
	var b strings.Builder
	b.WriteString("if [ -e \"$fence\" ]; then j 'note=fence-held'; echo 'another Proxy operation holds the fence; retry after it ends, or run `yoho proxy switch --abort` if it crashed' >&2; exit 1; fi\n")
	b.WriteString("mkdir -p \"$(dirname \"$fence\")\"\n")
	b.WriteString("printf 'id=%s\\nat=%s\\nkind=%s\\nlive=%s\\nop=%s\\n' \"$id\" \"$(date -u +%Y-%m-%dT%H:%M:%SZ)\" " + remote.Quote(string(op.Kind)) + " " + remote.Quote(string(op.Live)) + " " + remote.Quote(op.Op) + " > \"$fence.$id\"\n")
	b.WriteString("mv \"$fence.$id\" \"$fence\"\n")
	return opStep{Name: "fence", Run: b.String()}
}

// settleScript decides and executes recovery for mode resume, abort or trap.
func (op journalOp) settleScript() string {
	var b strings.Builder
	b.WriteString(op.prelude(false))
	b.WriteString("mode=$1\n")
	temp := op.Temp
	b.WriteString("q_old_ready() { " + op.OldReady + "; }\n")
	newReady := op.NewReady
	if newReady == "" {
		// No readiness check: forward recovery cannot prove the replacement
		// answers, so it stops with needs_human.
		newReady = "false"
	}
	b.WriteString("q_new_ready() { " + newReady + "; }\n")
	b.WriteString("rm_temp() {\n")
	if temp != "" {
		b.WriteString("  t=$(q_cid " + temp + ")\n")
		b.WriteString("  if [ -z \"$t\" ]; then return 0; fi\n")
		b.WriteString("  sw=$(q_label \"$t\" yoho.proxy.switch)\n")
		b.WriteString("  if [ \"$sw\" != \"$id\" ]; then echo 'the private switch container is not this operation'\"'\"'s' >&2; exit 1; fi\n")
		b.WriteString("  docker rm -f \"$t\" >/dev/null\n")
	} else {
		b.WriteString("  :\n")
	}
	b.WriteString("}\n")
	for _, s := range op.Steps {
		if s.Undo == "" {
			continue
		}
		b.WriteString("undo_" + s.Name + "() {\n" + s.Undo + "}\n")
	}
	b.WriteString("res=$(q_result)\n")
	b.WriteString("fid=$(q_fence_id)\n")
	b.WriteString("mutated=0\n")
	for _, s := range op.Steps {
		if s.Mutates {
			b.WriteString("if q_began " + s.Name + "; then mutated=1; fi\n")
		}
	}
	// Not our fence: a settled operation is left alone, and one that never
	// took the fence is refused.
	b.WriteString("if [ \"$fid\" != \"$id\" ]; then\n")
	b.WriteString("  case \"$res\" in " + resultDone + "|" + resultRolledBack + "|" + resultRefused + ") exit 0;; esac\n")
	b.WriteString("  if [ \"$mutated\" = 1 ]; then echo 'the fence is gone but this operation changed containers; check yoho-proxy by hand' >&2; exit 1; fi\n")
	b.WriteString("  if [ \"$mode\" = trap ]; then j 'result=" + resultRefused + "'; fi\n")
	b.WriteString("  exit 0\n")
	b.WriteString("fi\n")
	b.WriteString("old=$(q_val check old)\n")
	b.WriteString("oldrun=$(q_val check oldrun)\n")
	// The direction is decided once and recorded before anything acts;
	// every later recovery follows the first record, whatever results or
	// needs_human lines came after it. A result=done or a begun finalize
	// anywhere in the journal means forward: the recorded Proxy may be gone.
	b.WriteString("action=$(awk -F= '$1 == \"direction\" { print $2; exit }' \"$dir/journal\")\n")
	b.WriteString("if [ -z \"$action\" ]; then\n")
	b.WriteString("  newok=0\n")
	b.WriteString("  c=$(q_cid " + ContainerName + ")\n")
	b.WriteString("  if [ -n \"$c\" ]; then sw=$(q_label \"$c\" yoho.proxy.switch); r=$(q_running \"$c\"); if [ \"$sw\" = \"$id\" ] && [ \"$r\" = true ]; then newok=1; fi; fi\n")
	b.WriteString("  oldhere=0\n")
	b.WriteString("  if [ -n \"$old\" ] && [ \"$old\" != none ]; then n=$(q_name \"$old\"); if [ -n \"$n\" ]; then oldhere=1; fi; fi\n")
	b.WriteString("  action=backward\n")
	b.WriteString("  if q_grep '^result=" + resultDone + "'; then\n")
	b.WriteString("    action=forward\n")
	b.WriteString("  elif q_began finalize; then\n")
	b.WriteString("    action=forward\n")
	b.WriteString("  elif q_done verify && [ \"$newok\" = 1 ]; then\n")
	b.WriteString("    if [ \"$mode\" = resume ] || [ \"$oldhere\" = 0 ]; then action=forward; fi\n")
	b.WriteString("  fi\n")
	b.WriteString("  j \"direction=$action\"\n")
	b.WriteString("fi\n")
	b.WriteString("oldhere=0\n")
	b.WriteString("if [ -n \"$old\" ] && [ \"$old\" != none ]; then n=$(q_name \"$old\"); if [ -n \"$n\" ]; then oldhere=1; fi; fi\n")
	b.WriteString("if [ \"$action\" = forward ]; then\n")
	// The replacement must be this operation's before anything changes; a
	// foreign or missing yoho-proxy stops here with the Server untouched.
	b.WriteString("  c=$(q_cid " + ContainerName + ")\n")
	b.WriteString("  if [ -z \"$c\" ]; then echo 'the replacement Proxy is gone; nothing was changed' >&2; exit 1; fi\n")
	b.WriteString("  sw=$(q_label \"$c\" yoho.proxy.switch)\n")
	b.WriteString("  if [ \"$sw\" != \"$id\" ]; then echo 'yoho-proxy is not this operation'\"'\"'s replacement; nothing was changed' >&2; exit 1; fi\n")
	b.WriteString("  rm_temp\n")
	b.WriteString("  r=$(q_running \"$c\")\n")
	b.WriteString("  if [ \"$r\" != true ]; then docker start \"$c\" >/dev/null; fi\n")
	b.WriteString("  " + strings.TrimSpace(strings.ReplaceAll(op.Timing.waitReady("q_new_ready", "the replacement Proxy"), "\n", "\n  ")) + "\n")
	b.WriteString("  if [ \"$oldhere\" = 1 ]; then\n")
	b.WriteString("    begin finalize \"old=$old\"\n")
	b.WriteString("    docker rm -f \"$old\" >/dev/null\n")
	b.WriteString("    finish finalize\n")
	b.WriteString("  fi\n")
	b.WriteString("  j 'result=" + resultDone + "'\n")
	b.WriteString("  rm -f \"$fence\"\n")
	b.WriteString("  exit 0\n")
	b.WriteString("fi\n")
	// Backward restores the recorded Proxy, so it must still exist: otherwise
	// an undo would remove the only Proxy and restore nothing.
	b.WriteString("if [ -n \"$old\" ] && [ \"$old\" != none ]; then\n")
	b.WriteString("  n=$(q_name \"$old\")\n")
	b.WriteString("  if [ -z \"$n\" ]; then echo 'the recorded Proxy is gone; nothing was undone' >&2; exit 1; fi\n")
	b.WriteString("fi\n")
	// Backward: undo every begun step, newest first.
	for i := len(op.Steps) - 1; i >= 0; i-- {
		s := op.Steps[i]
		if s.Undo == "" {
			continue
		}
		b.WriteString("if q_began " + s.Name + "; then undo_" + s.Name + "; fi\n")
	}
	b.WriteString("rm_temp\n")
	// Exactly one public Proxy, and it is the recorded one.
	b.WriteString("if [ \"$old\" = none ]; then\n")
	b.WriteString("  c=$(q_cid " + ContainerName + ")\n")
	b.WriteString("  if [ -n \"$c\" ]; then echo 'a Proxy this operation did not record is running' >&2; exit 1; fi\n")
	b.WriteString("elif [ -n \"$old\" ]; then\n")
	b.WriteString("  c=$(q_cid " + ContainerName + ")\n")
	b.WriteString("  if [ \"$c\" != \"$old\" ]; then echo 'rollback did not restore the recorded Proxy' >&2; exit 1; fi\n")
	b.WriteString("  if [ \"$oldrun\" = true ]; then\n")
	b.WriteString("    r=$(q_running \"$old\")\n")
	b.WriteString("    if [ \"$r\" != true ]; then docker start \"$old\" >/dev/null; fi\n")
	b.WriteString("    " + strings.TrimSpace(strings.ReplaceAll(op.Timing.waitReady("q_old_ready", "the restored Proxy"), "\n", "\n    ")) + "\n")
	b.WriteString("  fi\n")
	b.WriteString("  o=$(q_cid " + ContainerName + "-old)\n")
	b.WriteString("  if [ -n \"$o\" ]; then echo 'yoho-proxy-old is still there after rollback' >&2; exit 1; fi\n")
	b.WriteString("fi\n")
	b.WriteString("if [ \"$mutated\" = 1 ]; then j 'result=" + resultRolledBack + "'; else j 'result=" + resultRefused + "'; fi\n")
	b.WriteString("rm -f \"$fence\"\n")
	return b.String()
}

// recoverWrapper runs settle.sh and records needs_human when it fails. Run
// under proxy.flock: by run.sh's trap (which holds it) or by the CLI.
func (op journalOp) recoverWrapper() string {
	return "set -eu\n" +
		"dir=" + remote.Quote(op.Dir) + "\n" +
		"rc=0\n" +
		"sh \"$dir/settle.sh\" \"$1\" || rc=$?\n" +
		"if [ \"$rc\" != 0 ]; then printf 'result=" + resultNeedsHuman + " reason=undo\\n' >> \"$dir/journal\"; exit 1; fi\n"
}

// startWrapper takes the lock and runs run.sh. A run.sh that dies without a
// result (killed, out of memory) is recorded so the CLI stops waiting.
func (op journalOp) startWrapper() string {
	return "set -eu\n" +
		"dir=" + remote.Quote(op.Dir) + "\n" +
		"fence=" + remote.Quote(switchingPath()) + "\n" +
		"mkdir -p " + remote.Quote(release.Root+"/proxy") + "\n" +
		"rc=0\n" +
		"flock -w " + strconv.Itoa(op.Timing.LockWait) + " " + remote.Quote(proxyLockFile()) + " sh \"$dir/run.sh\" || rc=$?\n" +
		"if ! grep -q '^result=' \"$dir/journal\"; then\n" +
		"  fid=\n" +
		"  if [ -f \"$fence\" ]; then fid=$(awk -F= '$1 == \"id\" { print $2; exit }' \"$fence\"); fi\n" +
		"  if [ \"$fid\" = " + remote.Quote(op.ID) + " ]; then printf 'result=" + resultNeedsHuman + " reason=exit-%s\\n' \"$rc\" >> \"$dir/journal\"; else printf 'result=" + resultRefused + " reason=lock\\n' >> \"$dir/journal\"; fi\n" +
		"fi\n" +
		"printf 'exited=%s\\n' \"$rc\" >> \"$dir/journal\"\n"
}

// opFiles are the generic files of every journaled operation.
func (op journalOp) files() map[string][]byte {
	return map[string][]byte{
		"run.sh":     []byte(op.runScript()),
		"settle.sh":  []byte(op.settleScript()),
		"recover.sh": []byte(op.recoverWrapper()),
		"start.sh":   []byte(op.startWrapper()),
		"journal":    {},
	}
}

func uploadOp(ctx context.Context, host remote.Host, dir string, files map[string][]byte) error {
	for name, body := range files {
		mode := fs.FileMode(0o644)
		if strings.HasSuffix(name, ".sh") {
			mode = 0o755
		}
		if err := host.WriteFile(ctx, dir+"/"+name, body, mode, false); err != nil {
			return err
		}
	}
	return nil
}

func launchOp(ctx context.Context, host remote.Host, dir string) error {
	script := "set -eu\n" +
		"cd /\n" +
		"setsid nohup sh " + remote.Quote(dir+"/start.sh") + " > " + remote.Quote(dir+"/log") + " 2>&1 < /dev/null &\n" +
		"printf 'started\\n'\n"
	if err := host.Run(ctx, remote.Cmd{Script: script}); err != nil {
		return fmt.Errorf("start proxy operation: %w", err)
	}
	return nil
}

// opStatus is the journal's view of an operation.
type opStatus struct {
	Result   string // empty while running
	Reason   string
	Progress string // the last step record
	Notes    []string
	// Exited is set once start.sh saw run.sh exit, with its exit code.
	Exited   bool
	ExitCode int
}

func (s opStatus) note(n string) bool {
	for _, x := range s.Notes {
		if x == n {
			return true
		}
	}
	return false
}

func parseJournal(body string) opStatus {
	var st opStatus
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "result="):
			f := strings.Fields(line)
			st.Result = strings.TrimPrefix(f[0], "result=")
			st.Reason = ""
			for _, kv := range f[1:] {
				if v, ok := strings.CutPrefix(kv, "reason="); ok {
					st.Reason = v
				}
			}
		case strings.HasPrefix(line, "exited="):
			st.Exited = true
			code, err := strconv.Atoi(strings.TrimPrefix(line, "exited="))
			if err != nil {
				code = -1 // unreadable: never a clean exit
			}
			st.ExitCode = code
		case strings.HasPrefix(line, "note="):
			st.Notes = append(st.Notes, strings.TrimPrefix(line, "note="))
		case strings.HasPrefix(line, "step="):
			f := strings.Fields(line)
			if len(f) >= 2 {
				st.Progress = strings.TrimPrefix(f[0], "step=") + " " + strings.TrimPrefix(f[1], "phase=")
			}
		}
	}
	return st
}

func readOpStatus(ctx context.Context, host remote.Host, dir string) (opStatus, error) {
	body, err := host.ReadFile(ctx, dir+"/journal", false)
	if err != nil {
		return opStatus{}, err
	}
	return parseJournal(string(body)), nil
}

// pollOp waits until start.sh recorded that run.sh exited. Whether the
// operation finished is opFinished's question.
func pollOp(ctx context.Context, host remote.Host, dir string, out io.Writer, deadline, every time.Duration) (opStatus, error) {
	until := time.Now().Add(deadline)
	var seen string
	for {
		st, err := readOpStatus(ctx, host, dir)
		if err == nil {
			if st.Progress != "" && st.Progress != seen && st.Result == "" {
				fmt.Fprintf(out, "[%s] %s\n", host.Name(), st.Progress)
				seen = st.Progress
			}
			if st.Exited {
				return st, nil
			}
		}
		if time.Now().After(until) {
			last := st.Progress
			if last == "" {
				last = "not started"
			}
			return st, fmt.Errorf("proxy operation on %s is still running (last step %s); journal %s; it holds the proxy lock until it finishes, then run `yoho proxy switch --resume`", host.Name(), last, dir+"/journal")
		}
		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case <-time.After(every):
		}
	}
}

// settleOp runs recovery for operation id under proxy.flock. Under the lock
// it first checks that the fence still names id: an operation that finished
// meanwhile (its owner may already be removing its directory) is left alone.
func settleOp(ctx context.Context, host remote.Host, id, dir, mode string) error {
	inner := "set -eu\n" +
		"fence=" + remote.Quote(switchingPath()) + "\n" +
		"fid=\n" +
		"if [ -f \"$fence\" ]; then fid=$(awk -F= '$1 == \"id\" { print $2; exit }' \"$fence\"); fi\n" +
		"if [ \"$fid\" != " + remote.Quote(id) + " ]; then exit 0; fi\n" +
		"if [ ! -f " + remote.Quote(dir+"/recover.sh") + " ]; then echo " + remote.Quote("the fence names "+dir+", which has no recover.sh; it was left by an older Yoho: check yoho-proxy and yoho-proxy-old, then remove "+switchingPath()+" by hand") + " >&2; exit 1; fi\n" +
		"exec sh " + remote.Quote(dir+"/recover.sh") + " " + remote.Quote(mode) + "\n"
	script := "set -eu\nflock " + remote.Quote(proxyLockFile()) + " sh -c " + remote.Quote(inner) + "\n"
	if err := host.Run(ctx, remote.Cmd{Script: script}); err != nil {
		return fmt.Errorf("recover proxy operation: %w", err)
	}
	return nil
}

// opFinished reports whether operation id is finished: a terminal result,
// run.sh exited 0, and a fence that no longer names it. Only then may its
// owner remove its directory. A run that never got the lock (refused, reason
// lock) changed nothing and is finished too.
func opFinished(ctx context.Context, host remote.Host, id string, st opStatus) error {
	fid, err := fenceSwitchID(ctx, host)
	if err != nil {
		return err
	}
	switch {
	case fid == id:
		return fmt.Errorf("it still holds the fence (%s)", resultOr(st.Result))
	case st.Result != resultDone && st.Result != resultRolledBack && st.Result != resultRefused:
		return fmt.Errorf("it ended %s", resultOr(st.Result))
	case !st.Exited:
		return errors.New("it is still running")
	case st.ExitCode != 0 && !(st.Result == resultRefused && st.Reason == "lock"):
		return fmt.Errorf("run.sh exited %d after %s", st.ExitCode, st.Result)
	}
	return nil
}

func resultOr(r string) string {
	if r == "" {
		return "without a result"
	}
	return r
}

// Shared step bodies.

// stopOldStep stops the recorded Proxy by ID.
func stopOldStep() opStep {
	return opStep{
		Name: "stop_old", Begin: "\"old=$old\"", Mutates: true,
		Run: "docker stop \"$old\" >/dev/null\n",
		Undo: "  if [ \"$oldrun\" = true ]; then\n" +
			"    n=$(q_name \"$old\")\n" +
			"    if [ -z \"$n\" ]; then echo 'the recorded Proxy is gone' >&2; exit 1; fi\n" +
			"    r=$(q_running \"$old\")\n" +
			"    if [ \"$r\" != true ]; then docker start \"$old\" >/dev/null; fi\n" +
			"  fi\n",
	}
}

// renameOldStep moves the recorded Proxy aside so the replacement can take the name.
func renameOldStep() opStep {
	return opStep{
		Name: "rename_old", Mutates: true,
		Run: "docker rename \"$old\" " + ContainerName + "-old\n",
		Undo: "  n=$(q_name \"$old\")\n" +
			"  if [ -z \"$n\" ]; then echo 'the recorded Proxy is gone' >&2; exit 1; fi\n" +
			"  if [ \"$n\" != " + ContainerName + " ]; then\n" +
			"    c=$(q_cid " + ContainerName + ")\n" +
			"    if [ -n \"$c\" ]; then echo 'yoho-proxy is taken by a container this operation did not start' >&2; exit 1; fi\n" +
			"    docker rename \"$old\" " + ContainerName + "\n" +
			"  fi\n",
	}
}

// runNewStep starts the replacement, labelled with the operation id.
func runNewStep(run string) opStep {
	return opStep{
		Name: "run_new", Mutates: true, Done: "\"new=$new\"",
		Run: run + " >/dev/null\n" +
			"new=$(q_cid " + ContainerName + ")\n" +
			"if [ -z \"$new\" ]; then echo 'the replacement Proxy did not start' >&2; exit 1; fi\n",
		Undo: "  if [ -n \"$old\" ] && [ \"$old\" != none ]; then\n" +
			"    n=$(q_name \"$old\")\n" +
			"    if [ -z \"$n\" ]; then echo 'the recorded Proxy is gone; the replacement stays' >&2; exit 1; fi\n" +
			"  fi\n" +
			"  c=$(q_cid " + ContainerName + ")\n" +
			"  if [ -n \"$c\" ] && [ \"$c\" != \"$old\" ]; then\n" +
			"    sw=$(q_label \"$c\" yoho.proxy.switch)\n" +
			"    if [ \"$sw\" != \"$id\" ]; then echo 'yoho-proxy is a container this operation did not start' >&2; exit 1; fi\n" +
			"    docker rm -f \"$c\" >/dev/null\n" +
			"  fi\n",
	}
}

func networksStep(name, container string, skip bool) opStep {
	plan := "\"$dir/nets-" + name + "\""
	return opStep{Name: name, Run: networkPlanScript(plan, skip) + attachAndVerifyScript(container, plan)}
}

// genInstall installs a staged generation directory as gen/<Gen> and points
// current at it: the commit protocol without a reload, since no container
// serves this generation yet. Prev is the generation current must name
// ("none" when absent). Leftover gens at or above Gen are uncommitted, as in
// a commit.
type genInstall struct {
	Prev     string
	Gen      string
	StateSHA string // sha256 of the staged state.json, to recognize ours
}

func (g genInstall) step() opStep {
	var run strings.Builder
	run.WriteString("cur=$(q_current)\n")
	run.WriteString("if [ \"$cur\" != " + remote.Quote(g.Prev) + " ]; then j 'note=conflict'; echo \"proxy generation changed (current $cur)\" >&2; exit 1; fi\n")
	run.WriteString("num() { n=$(printf '%s' \"$1\" | sed 's/^0*//'); if [ -z \"$n\" ]; then n=0; fi; printf '%s' \"$n\"; }\n")
	run.WriteString("gn=$(num " + remote.Quote(g.Gen) + ")\n")
	run.WriteString("mkdir -p \"$root/gen\"\n")
	// Numbers are never reused: a number below the high-water mark was
	// allocated before (perhaps rolled back) and is a conflict.
	run.WriteString("hw=0\n")
	run.WriteString("if [ -f \"$root/gen/.next\" ]; then hw=$(cat \"$root/gen/.next\"); fi\n")
	run.WriteString("if [ \"$gn\" -lt \"$hw\" ]; then j 'note=conflict'; echo \"proxy generation $gn was allocated before\" >&2; exit 1; fi\n")
	run.WriteString(bumpHighWaterScript("$gn"))
	run.WriteString("for d in \"$root\"/gen/[0-9]*; do\n")
	run.WriteString("  [ -d \"$d\" ] || continue\n")
	run.WriteString("  b=$(basename \"$d\"); mn=$(num \"$b\")\n")
	run.WriteString("  if [ \"$mn\" -ge \"$gn\" ]; then rm -rf \"$d\"; fi\n")
	run.WriteString("done\n")
	run.WriteString("rm -rf \"$root/gen/.op-$id\"\n")
	run.WriteString("cp -R \"$dir/gen\" \"$root/gen/.op-$id\"\n")
	run.WriteString("mv \"$root/gen/.op-$id\" \"$root/gen/\"" + remote.Quote(g.Gen) + "\n")
	run.WriteString("ln -sfn " + remote.Quote("gen/"+g.Gen) + " \"$root/current.tmp\"\n")
	run.WriteString(atomicSymlink("$root"))

	var undo strings.Builder
	undo.WriteString("  cur=$(q_current)\n")
	undo.WriteString("  if [ \"$cur\" = " + remote.Quote(g.Gen) + " ]; then\n")
	if g.Prev == "none" {
		undo.WriteString("    rm -f \"$root/current\"\n")
	} else {
		undo.WriteString("    ln -sfn " + remote.Quote("gen/"+g.Prev) + " \"$root/current.tmp\"\n")
		undo.WriteString("    " + strings.TrimSpace(atomicSymlink("$root")) + "\n")
	}
	undo.WriteString("  elif [ \"$cur\" != " + remote.Quote(g.Prev) + " ]; then\n")
	undo.WriteString("    echo \"caddy current is $cur, neither the recorded nor the installed generation\" >&2; exit 1\n")
	undo.WriteString("  fi\n")
	undo.WriteString("  g=\"$root/gen/\"" + remote.Quote(g.Gen) + "\n")
	undo.WriteString("  if [ -d \"$g\" ]; then\n")
	undo.WriteString("    " + strings.TrimSpace(hashShellScript("\"$g/state.json\"", "have")) + "\n")
	undo.WriteString("    if [ \"$have\" != " + remote.Quote(g.StateSHA) + " ]; then echo \"$g is not this operation's generation\" >&2; exit 1; fi\n")
	undo.WriteString("    rm -rf \"$g\"\n")
	undo.WriteString("  fi\n")
	undo.WriteString("  rm -rf \"$root/gen/.op-$id\"\n")
	return opStep{Name: "install", Begin: remote.Quote("prev=" + g.Prev + " gen=" + g.Gen), Mutates: true, Run: run.String(), Undo: undo.String()}
}
