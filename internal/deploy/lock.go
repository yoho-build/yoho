package deploy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/safepath"
)

// LockInfo describes who holds the deploy/backup lock of an App Destination.
type LockInfo struct {
	Performer string `json:"performer"`
	Version   string `json:"version,omitempty"`
	Command   string `json:"command,omitempty"` // e.g. "deploy", "rollback", "backup", "lock" (yoho lock acquire)
	// Message is the reason given to `yoho lock acquire -m`.
	Message string    `json:"message,omitempty"`
	Time    time.Time `json:"time"`
	// OperationID is the mutating command's operation ID (for `status --operation`).
	OperationID string `json:"operation_id,omitempty"`
	// TTLSeconds is the lock's configured Server-clock TTL in seconds (0 = no auto-expiry).
	TTLSeconds int64 `json:"ttl_seconds,omitempty"`
	// PID and Boot (kernel boot id) of a Gate holder, so a later Gate run
	// can tell that the holder died (see gate.ClearStaleLock).
	PID  int    `json:"pid,omitempty"`
	Boot string `json:"boot,omitempty"`
}

// Manual reports whether h describes a lock taken by `yoho lock acquire`.
func (h LockInfo) Manual() bool { return h.Command == ManualLockCommand }

// ManualLockCommand is the LockInfo.Command of `yoho lock acquire`.
const ManualLockCommand = "lock"

// LockStatus is a point-in-time snapshot of an App Destination lock.
type LockStatus struct {
	Held              bool
	Info              LockInfo
	ServerNow         int64
	ExpiresAtUnix     int64
	LeaseOperationID  string
	LeaseManual       bool
	ActiveWriter      bool
	InterruptedWriter bool
	Committing        bool
}

// Expired reports whether the lock has a Server-side TTL that has elapsed.
func (s LockStatus) Expired() bool {
	return s.Held && s.ExpiresAtUnix > 0 && s.ServerNow >= s.ExpiresAtUnix
}

// Remaining returns the remaining time until Server-clock expiry (<= 0 when
// expired or when the lock has no TTL).
func (s LockStatus) Remaining() time.Duration {
	if !s.Held || s.ExpiresAtUnix <= 0 || s.ServerNow <= 0 {
		return 0
	}
	return time.Duration(s.ExpiresAtUnix-s.ServerNow) * time.Second
}

// ExpiredLock records a previous expired lock cleared during AcquireLock.
type ExpiredLock struct {
	Server        string
	Holder        LockInfo
	ExpiredAtUnix int64
	ServerNow     int64
}

// ExpiredAgo returns how long ago the cleared lock had expired on the Server.
func (e ExpiredLock) ExpiredAgo() time.Duration {
	if e.ExpiredAtUnix <= 0 || e.ServerNow <= e.ExpiredAtUnix {
		return 0
	}
	return time.Duration(e.ServerNow-e.ExpiredAtUnix) * time.Second
}

// LockedError reports a lock held by someone else (or blocked by an active,
// interrupted, or committing writer).
type LockedError struct {
	Dir               string
	Holder            LockInfo
	ServerNow         int64
	ExpiresAtUnix     int64
	ActiveWriter      bool
	InterruptedWriter bool
	Committing        bool
}

// Remaining returns the remaining TTL on the Server clock (0 when none/expired).
func (e *LockedError) Remaining() time.Duration {
	if e.ExpiresAtUnix <= 0 || e.ServerNow <= 0 {
		return 0
	}
	rem := e.ExpiresAtUnix - e.ServerNow
	if rem <= 0 {
		return 0
	}
	return time.Duration(rem) * time.Second
}

func (e *LockedError) Error() string {
	h := e.Holder
	who := h.Performer
	if who == "" {
		who = "unknown"
	}
	msg := "locked by " + who
	if h.Command == ManualLockCommand {
		msg += " (yoho lock acquire)"
	} else if h.Command != "" {
		msg += " (" + h.Command
		if h.Version != "" {
			msg += " " + h.Version
		}
		msg += ")"
	}
	if !h.Time.IsZero() {
		msg += " since " + h.Time.UTC().Format(time.RFC3339)
	}
	if e.ActiveWriter {
		msg += " (active Server command still running)"
	} else if e.Committing {
		msg += " (rollout/commit in progress or interrupted)"
	} else if e.InterruptedWriter {
		msg += " (interrupted Server mutation; automatic takeover blocked)"
	} else if rem := e.Remaining(); rem > 0 {
		msg += " (expires in " + rem.Round(time.Second).String() + ")"
	}
	if h.Message != "" {
		msg += ": " + strconv.Quote(h.Message)
	}
	switch {
	case e.Gate():
		return msg + "; if the lock is stale, remove " + e.Dir + " on the Server"
	case h.Command == ManualLockCommand:
		return msg + "; `yoho lock release` releases it"
	case e.ActiveWriter:
		return msg + "; wait for the Server command to finish"
	case e.InterruptedWriter || e.Committing:
		return msg + "; inspect Server state and run `yoho lock release --force`"
	}
	return msg + "; if the lock is stale (its run was killed), run `yoho lock release --force`"
}

// Gate reports a held Destination gate (held only briefly by lock takers
// and app_dir migrations), not the lock itself: `yoho lock release` does
// not remove it.
func (e *LockedError) Gate() bool { return e.Dir != "" && path.Base(e.Dir) != "lock" }

// Manual reports a lock taken by `yoho lock acquire`, not by a running
// command.
func (e *LockedError) Manual() bool { return e.Holder.Command == ManualLockCommand }

// LockLostError reports that a previously acquired Destination lock expired,
// lacked sufficient remaining TTL, was replaced by another holder, or was
// released before our operation finished.
type LockLostError struct {
	Server        string
	Dir           string
	Reason        string // "expired", "replaced", "released", "insufficient_ttl"
	Holder        LockInfo
	TTLSeconds    int64
	ServerNow     int64
	ExpiresAtUnix int64
}

func (e *LockLostError) Error() string {
	where := ""
	if e.Server != "" {
		where = " on " + e.Server
	}
	switch e.Reason {
	case "replaced":
		who := e.Holder.Performer
		if who == "" {
			who = "another command"
		}
		return fmt.Sprintf("Destination lock%s was replaced by %s", where, who)
	case "released":
		return fmt.Sprintf("Destination lock%s was released before the command finished", where)
	case "insufficient_ttl":
		rem := time.Duration(max(e.ExpiresAtUnix-e.ServerNow, 0)) * time.Second
		return fmt.Sprintf("Destination lock%s has only %s remaining before expiry", where, rem.Round(time.Second))
	default:
		if e.TTLSeconds > 0 {
			return fmt.Sprintf("Destination lock%s expired after %s", where, (time.Duration(e.TTLSeconds) * time.Second))
		}
		return fmt.Sprintf("Destination lock%s expired", where)
	}
}

// Lock is an acquired Destination lock (single-Server or multi-Server Roles).
type Lock struct {
	App           string
	Destination   string
	Token         string
	ServerNow     int64
	ExpiresAtUnix int64
	TTLSeconds    int64
	AcquiredAt    time.Time
	Replaced      []ExpiredLock

	unlock        func(context.Context) error
	verify        func(context.Context, time.Duration) (time.Duration, error)
	pinCommit     func(context.Context) error
	unpinCommit   func(context.Context) error
	beginRecovery func(context.Context, remote.Host) (remote.Host, bool)
	hostLocks     map[string]*Lock
	deadline      time.Time // optional override for multi-Server earliest local deadline
}

// Unlock releases the lock after verifying token ownership and confirming no
// active or interrupted writers or commit pins remain.
func (l *Lock) Unlock(ctx context.Context) error {
	if l == nil || l.unlock == nil {
		return nil
	}
	return l.unlock(ctx)
}

// Verify checks under the Destination gate that the lock still belongs to this
// Token, is not expired, and has at least minHeadroom remaining.
func (l *Lock) Verify(ctx context.Context, minHeadroom time.Duration) (time.Duration, error) {
	if l == nil || l.verify == nil {
		return 0, nil
	}
	return l.verify(ctx, minHeadroom)
}

// PinCommit atomically marks <lock>/committing across all locked Servers while
// verifying ownership and non-expiry, unwinding earlier hosts on any failure.
func (l *Lock) PinCommit(ctx context.Context) error {
	if l == nil || l.pinCommit == nil {
		return nil
	}
	return l.pinCommit(ctx)
}

// UnpinCommit removes <lock>/committing across all locked Servers (verifying
// ownership).
func (l *Lock) UnpinCommit(ctx context.Context) error {
	if l == nil || l.unpinCommit == nil {
		return nil
	}
	return l.unpinCommit(ctx)
}

// BeginRecovery atomically fences off any late forward writers on h under the
// Destination gate by verifying writers/ is empty and rotating the lease token
// to a fresh recovery token. It returns a recovery-authorized GuardedHost and
// true on success, or (nil, false) when forward writer completion cannot be
// confirmed (callers must skip destructive recovery and retain pins/holds).
func (l *Lock) BeginRecovery(ctx context.Context, h remote.Host) (remote.Host, bool) {
	if l == nil || h == nil {
		return h, true
	}
	if hl, ok := l.hostLocks[h.Name()]; ok && hl != nil {
		return hl.BeginRecovery(ctx, h)
	}
	if l.ExpiresAtUnix <= 0 || l.Token == "" || l.beginRecovery == nil {
		return h, true
	}
	return l.beginRecovery(ctx, h)
}

// Deadline returns the conservative local monotonic deadline strictly before
// Server-side expiry (used to bound local builds before Server mutation).
func (l *Lock) Deadline() (time.Time, bool) {
	if l == nil {
		return time.Time{}, false
	}
	if !l.deadline.IsZero() {
		return l.deadline, true
	}
	if l.ExpiresAtUnix <= 0 || l.ServerNow <= 0 || l.AcquiredAt.IsZero() {
		return time.Time{}, false
	}
	ttl := time.Duration(l.ExpiresAtUnix-l.ServerNow) * time.Second
	if ttl <= 0 {
		return l.AcquiredAt, true
	}
	margin := min(15*time.Second, ttl/5)
	return l.AcquiredAt.Add(ttl - margin), true
}

// Context returns a context bounded by Deadline when this Lock has a TTL.
// Used for local pre-mutation steps (local builds); never used to kill an
// in-flight Server mutation.
func (l *Lock) Context(ctx context.Context) (context.Context, context.CancelFunc) {
	dl, ok := l.Deadline()
	if !ok {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, dl)
}

// Guard wraps h in a GuardedHost enforcing lock ownership and completion
// tracking when this Lock has an active Server-clock TTL.
func (l *Lock) Guard(h remote.Host) remote.Host {
	if l == nil || h == nil {
		return h
	}
	if hl, ok := l.hostLocks[h.Name()]; ok && hl != nil {
		return hl.Guard(h)
	}
	if l.ExpiresAtUnix <= 0 || l.Token == "" {
		return h
	}
	return GuardedHost(h, l.App, l.Destination, l.Token)
}

// GuardHosts returns a shallow copy of hosts with every Host wrapped by Guard.
func (l *Lock) GuardHosts(hosts []plan.NamedHost) []plan.NamedHost {
	if l == nil || l.ExpiresAtUnix <= 0 || l.Token == "" {
		return hosts
	}
	out := slices.Clone(hosts)
	for i := range out {
		out[i].Host = l.Guard(out[i].Host)
	}
	return out
}

func newLockToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func sanitizeSingleLine(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r", ""), "\n", "")
}

// LockDir is the mkdir-based lock directory of an App Destination.
func LockDir(app, destination string) string {
	return path.Join(release.AppDir(app, destination), "lock")
}

// MigrationPendingError reports an app_dir migration journal: a move of the
// App directory is in progress or was interrupted. Lock takers refuse until
// the next deploy or apply resumes it.
type MigrationPendingError struct {
	Journal string
	Content string
}

func (e *MigrationPendingError) Error() string {
	msg := "App directory migration in progress or interrupted (" + e.Journal
	if c := strings.TrimSpace(e.Content); c != "" {
		msg += ": " + c
	}
	return msg + "); rerun yoho deploy or yoho apply to finish it"
}

// POSIX sh helpers shared by AcquireLock, ReadLock, ReleaseLock, Unlock,
// Verify, PinCommit, UnpinCommit, and GuardedHost.
const lockShellHelpers = `yoho_read_lease() {
 yoho_ltok=''; yoho_lexp=0; yoho_lop=''; yoho_lman=0
 if [ -f "$1/lease" ] && [ ! -L "$1/lease" ]; then
  { IFS= read -r yoho_ltok || true; IFS= read -r yoho_lexp || true; IFS= read -r yoho_lop || true; IFS= read -r yoho_lman || true; } < "$1/lease"
 fi
 case "$yoho_lexp" in ''|*[!0-9]*) yoho_lexp=0 ;; esac
 case "$yoho_lman" in 1) ;; *) yoho_lman=0 ;; esac
}
yoho_pstart() {
 [ -r "/proc/$1/stat" ] || return 1
 yoho_ps=$(cat "/proc/$1/stat" 2>/dev/null) || return 1
 yoho_ps=${yoho_ps##*) }
 set -- $yoho_ps
 shift 19 2>/dev/null || return 1
 printf '%s' "${1:-}"
}
yoho_pid_alive() {
 yoho_tp=$1; yoho_tst=$2; yoho_tboot=$3; yoho_tcboot=$4
 case "$yoho_tp" in ''|*[!0-9]*|0) return 1 ;; esac
 if [ -n "$yoho_tcboot" ]; then
  [ -n "$yoho_tboot" ] && [ "$yoho_tboot" = "$yoho_tcboot" ] || return 1
  kill -0 "$yoho_tp" 2>/dev/null || return 1
  yoho_curst=$(yoho_pstart "$yoho_tp" || true)
  if [ -z "$yoho_tst" ] || [ -z "$yoho_curst" ] || [ "$yoho_curst" = "$yoho_tst" ]; then
   return 0
  fi
  return 1
 fi
 kill -0 "$yoho_tp" 2>/dev/null
}
yoho_writers_state() {
 yoho_ws=empty
 yoho_wd="$1/writers"
 [ -d "$yoho_wd" ] && [ ! -L "$yoho_wd" ] || return 0
 yoho_cboot=$(cat /proc/sys/kernel/random/boot_id 2>/dev/null || true)
 for yoho_wf in "$yoho_wd"/*; do
  [ -e "$yoho_wf" ] || [ -L "$yoho_wf" ] || continue
  case "$yoho_wf" in *.tmp) continue ;; esac
  [ -f "$yoho_wf" ] && [ ! -L "$yoho_wf" ] || { yoho_ws=interrupted; continue; }
  yoho_wpid=''; yoho_wpgid=''; yoho_wboot=''; yoho_wstart=''; yoho_wcpid=''; yoho_wcstart=''
  { IFS= read -r yoho_wpid || true; IFS= read -r yoho_wpgid || true; IFS= read -r yoho_wboot || true; IFS= read -r yoho_wstart || true; IFS= read -r yoho_wcpid || true; IFS= read -r yoho_wcstart || true; } < "$yoho_wf"
  case "$yoho_wpid" in ''|*[!0-9]*) yoho_ws=interrupted; continue ;; esac
  case "$yoho_wpgid" in ''|*[!0-9]*) yoho_wpgid=0 ;; esac
  yoho_alive=0
  if yoho_pid_alive "$yoho_wpid" "$yoho_wstart" "$yoho_wboot" "$yoho_cboot"; then
   yoho_alive=1
  elif yoho_pid_alive "$yoho_wcpid" "$yoho_wcstart" "$yoho_wboot" "$yoho_cboot"; then
   yoho_alive=1
  elif [ "$yoho_wpgid" -gt 0 ] && [ "$yoho_wpgid" -eq "$yoho_wpid" ]; then
   if [ -z "$yoho_cboot" ] || { [ -n "$yoho_wboot" ] && [ "$yoho_wboot" = "$yoho_cboot" ]; }; then
    if kill -0 "-$yoho_wpgid" 2>/dev/null; then
     yoho_alive=1
    fi
   fi
  fi
  if [ "$yoho_alive" -eq 1 ]; then
   yoho_ws=active
   return 0
  fi
  yoho_ws=interrupted
 done
}
yoho_lock_retire() {
 yoho_old="$1.old-$$"
 rm -rf "$yoho_old" 2>/dev/null || true
 if yoho_mv_err=$(LC_ALL=C mv "$1" "$yoho_old" 2>&1); then
  rm -rf "$yoho_old"
 else
  case "$yoho_mv_err" in
   *'No space left on device'*) rm -rf "$1" ;;
   *) printf '%s\n' "$yoho_mv_err" >&2; return 1 ;;
  esac
 fi
}
`

// gateOnlyPrelude takes the Destination gate without refusing on a migration
// journal (used by Verify, PinCommit, BeginRecovery).
func gateOnlyPrelude(app, destination, cmdLabel string) string {
	meta, gate := safepath.MetaDir(app, destination), safepath.GateDir(app, destination)
	info, _ := json.Marshal(LockInfo{Performer: "yoho", Command: cmdLabel, Time: time.Now().UTC()})
	held := "printf '%s\\t%s\\n' " + safepath.HeldLine + " " + remote.Quote(gate) + "; cat " + remote.Quote(gate+"/info.json") + " 2>/dev/null || true; exit 0"
	return "set -eu\numask 077\n" + safepath.Gate() +
		"yoho_gate_info=" + remote.Quote(string(info)) + "\n" +
		"mkdir -p " + remote.Quote(meta) + "\n" +
		"yoho_gate_take " + remote.Quote(gate) + " || { [ \"$?\" -eq 1 ] || exit 1; " + held + "; }\n"
}

// gateCleanupScript runs body serialized with the Destination gate so read and
// lock-freeing operations (ReadLock, ReleaseLock, Unlock, UnpinCommit) still
// succeed when the Server filesystem is 100% full (ENOSPC):
//   - On tmpfs (data pages full, inodes free): mkdir gate succeeds and
//     gate/info.json is written best-effort (yoho_gate_info_optional=1).
//   - On block filesystems (0 free blocks): if mkdir gate itself hits ENOSPC,
//     serialize on the existing MetaDir fd via flock -x (allocates zero
//     blocks/inodes, matching yoho_mkdir_excl) and still refuse if gate exists.
func gateCleanupScript(app, destination, cmdLabel, body string) string {
	meta, gate := safepath.MetaDir(app, destination), safepath.GateDir(app, destination)
	info, _ := json.Marshal(LockInfo{Performer: "yoho", Command: cmdLabel, Time: time.Now().UTC()})
	held := "printf '%s\\t%s\\n' " + safepath.HeldLine + " " + remote.Quote(gate) + "; cat " + remote.Quote(gate+"/info.json") + " 2>/dev/null || true; exit 0"
	qm, qg := remote.Quote(meta), remote.Quote(gate)
	return "set -eu\numask 077\n" + safepath.Gate() + lockShellHelpers +
		"yoho_gate_info=" + remote.Quote(string(info)) + "\n" +
		"yoho_gate_info_optional=1\n" +
		"[ -d " + qm + " ] || mkdir -p " + qm + "\n" +
		"yoho_gate_body() {\n" + body + "\n}\n" +
		"yoho_gt_rc=0\n" +
		"yoho_gate_take " + qg + " || yoho_gt_rc=$?\n" +
		"if [ \"$yoho_gt_rc\" -eq 0 ]; then\n" +
		" yoho_gate_body\n" +
		"elif [ \"$yoho_gt_rc\" -eq 1 ]; then\n" +
		" " + held + "\n" +
		"else\n" +
		" case \"${yoho_gate_error:-}\" in\n" +
		"  *'No space left on device'*)\n" +
		"   if [ -d " + qm + " ] && command -v flock >/dev/null 2>&1; then\n" +
		"    (\n" +
		"     flock -x 9 || exit 1\n" +
		"     if [ -e " + qg + " ] || [ -L " + qg + " ]; then " + held + "; fi\n" +
		"     yoho_gate_body\n" +
		"    ) 9<" + qm + "\n" +
		"   else\n" +
		"    exit 1\n" +
		"   fi\n" +
		"   ;;\n" +
		"  *) exit 1 ;;\n" +
		" esac\n" +
		"fi\n"
}

// ReadLock returns a gate-consistent snapshot of the App Destination lock
// (including single-generation lease ownership, Server clock, expiry, writer
// state, and commit pin).
func ReadLock(ctx context.Context, host remote.Host, app, destination string) (LockStatus, error) {
	var st LockStatus
	dir := LockDir(app, destination)
	q := remote.Quote(dir)
	body := "yoho_now=$(date +%s)\n" +
		"if [ -d " + q + " ] && [ ! -L " + q + " ]; then\n" +
		" yoho_read_lease " + q + "\n" +
		" yoho_writers_state " + q + "\n" +
		" yoho_com=0; [ -e " + q + "/committing ] && yoho_com=1\n" +
		" printf 'held\\t%s\\t%s\\t%s\\t%s\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\" \"$yoho_lop\" \"$yoho_lman\" \"$yoho_ws\" \"$yoho_com\"\n" +
		" cat " + q + "/info.json 2>/dev/null || true\n" +
		"else\n" +
		" printf 'free\\t%s\\n' \"$yoho_now\"\n" +
		"fi"
	script := gateCleanupScript(app, destination, "lock status", body)
	out, err := host.Output(ctx, remote.Cmd{Script: script, ReadOnly: true})
	if err != nil {
		return st, fmt.Errorf("read lock on %s: %w", host.Name(), err)
	}
	status, rest, _ := strings.Cut(out, "\n")
	status = strings.TrimSpace(status)
	if strings.HasPrefix(status, safepath.HeldLine+"\t") {
		le := &LockedError{Dir: strings.TrimPrefix(status, safepath.HeldLine+"\t")}
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &le.Holder)
		return st, le
	}
	parts := strings.Split(status, "\t")
	if parts[0] != "held" {
		if len(parts) >= 2 {
			st.ServerNow, _ = strconv.ParseInt(parts[1], 10, 64)
		}
		return st, nil
	}
	st.Held = true
	if len(parts) >= 2 {
		st.ServerNow, _ = strconv.ParseInt(parts[1], 10, 64)
	}
	if len(parts) >= 3 {
		st.ExpiresAtUnix, _ = strconv.ParseInt(parts[2], 10, 64)
	}
	if len(parts) >= 4 {
		st.LeaseOperationID = parts[3]
	}
	if len(parts) >= 5 {
		st.LeaseManual = parts[4] == "1"
	}
	if len(parts) >= 6 {
		st.ActiveWriter = parts[5] == "active"
		st.InterruptedWriter = parts[5] == "interrupted"
	}
	if len(parts) >= 7 {
		st.Committing = parts[6] == "1"
	}
	_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &st.Info)
	return st, nil
}

// ReleaseLock removes the App Destination lock atomically under the
// Destination gate (never breaking a held gate). Unless force, it removes only
// a lock taken by `yoho lock acquire` and returns *LockedError for one a
// running (or killed) command holds. Even with force, it refuses to retire a
// lock whose Server writer process is actively running right now.
func ReleaseLock(ctx context.Context, host remote.Host, app, destination string, force bool) (holder LockInfo, held bool, err error) {
	dir := LockDir(app, destination)
	q := remote.Quote(dir)
	forceFlag := "0"
	if force {
		forceFlag = "1"
	}
	body := "yoho_now=$(date +%s)\n" +
		"if [ ! -e " + q + " ] && [ ! -L " + q + " ]; then echo free; exit 0; fi\n" +
		"if [ ! -d " + q + " ] || [ -L " + q + " ]; then echo 'Destination lock is not a regular directory' >&2; exit 1; fi\n" +
		"yoho_read_lease " + q + "\n" +
		"yoho_writers_state " + q + "\n" +
		"yoho_info=$(cat " + q + "/info.json 2>/dev/null || true)\n" +
		"if [ " + forceFlag + " -eq 0 ]; then\n" +
		" yoho_is_man=$yoho_lman\n" +
		" if [ \"$yoho_is_man\" -eq 0 ]; then case \"$yoho_info\" in *'\"command\":\"lock\"'*) yoho_is_man=1 ;; esac; fi\n" +
		" if [ \"$yoho_is_man\" -ne 1 ]; then\n" +
		"  printf 'refused\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\"\n" +
		"  printf '%s\\n' \"$yoho_info\"\n" +
		"  exit 0\n" +
		" fi\n" +
		"fi\n" +
		"if [ \"$yoho_ws\" = active ]; then\n" +
		" printf 'active\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\"\n" +
		" printf '%s\\n' \"$yoho_info\"\n" +
		" exit 0\n" +
		"fi\n" +
		"yoho_lock_retire " + q + "\n" +
		"echo released\n" +
		"printf '%s\\n' \"$yoho_info\""
	script := gateCleanupScript(app, destination, "lock release", body)

	out, err := host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return holder, false, fmt.Errorf("release lock on %s: %w", host.Name(), err)
	}
	status, rest, _ := strings.Cut(out, "\n")
	status = strings.TrimSpace(status)
	if strings.HasPrefix(status, safepath.HeldLine+"\t") {
		le := &LockedError{Dir: strings.TrimPrefix(status, safepath.HeldLine+"\t")}
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &le.Holder)
		return holder, false, le
	}
	parts := strings.Split(status, "\t")
	_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &holder)
	switch parts[0] {
	case "free":
		return LockInfo{}, false, nil
	case "released":
		return holder, true, nil
	case "active":
		le := &LockedError{Dir: dir, Holder: holder, ActiveWriter: true}
		parseNowExp(parts[1:], &le.ServerNow, &le.ExpiresAtUnix)
		return holder, true, le
	default:
		le := &LockedError{Dir: dir, Holder: holder}
		parseNowExp(parts[1:], &le.ServerNow, &le.ExpiresAtUnix)
		return holder, true, le
	}
}

// AcquireLock takes the App Destination lock using crash-safe staged atomic
// publication under the per-Destination coordination gate.
//
// When info.TTLSeconds > 0 (and info.Command != ManualLockCommand), the Server
// computes expires_at from its own clock and records it in <lock>/lease along
// with a fresh ownership token, operation_id, and manual flag. An expired lock
// is automatically retired and replaced only when its writers/ directory is
// completely empty and <lock>/committing is absent.
func AcquireLock(ctx context.Context, host remote.Host, app, destination string, info LockInfo) (*Lock, error) {
	return acquireLockWithToken(ctx, host, app, destination, info, newLockToken())
}

func acquireLockWithToken(ctx context.Context, host remote.Host, app, destination string, info LockInfo, token string) (*Lock, error) {
	if info.Time.IsZero() {
		info.Time = time.Now().UTC()
	}
	if info.Command == ManualLockCommand {
		info.TTLSeconds = 0
	}
	if info.TTLSeconds < 0 {
		info.TTLSeconds = 0
	}
	data, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	dir := LockDir(app, destination)
	canon := release.AppDir(app, destination)
	q, qc := remote.Quote(dir), remote.Quote(canon)
	manualFlag := "0"
	if info.Command == ManualLockCommand {
		manualFlag = "1"
	}
	opID := sanitizeSingleLine(info.OperationID)

	script := safepath.AppLink(app, destination) + safepath.Script("App directory") +
		safepath.LockTaker(app, destination, string(data), true) +
		lockShellHelpers +
		"yoho_tmp=\n" +
		"yoho_lock_cleanup() { if [ -n \"${yoho_tmp:-}\" ]; then rm -rf \"$yoho_tmp\" 2>/dev/null || true; fi; yoho_gate_drop; }\n" +
		"trap 'yoho_lock_cleanup' EXIT\n" +
		"if [ -L " + qc + " ]; then yoho_private " + qc + "\n" +
		"elif [ -e " + qc + " ]; then [ -d " + qc + " ] || yoho_bad " + qc + "\n" +
		"else mkdir -p " + qc + "; fi\n" +
		acquireDirectoryScript(q, token, info.TTLSeconds, opID, manualFlag, true)

	acquireStart := time.Now()
	l, err := runAcquireScript(ctx, host, app, destination, dir, script, data, token, info.TTLSeconds, acquireStart, true)
	if err != nil {
		return nil, err
	}
	return l, nil
}

// AcquirePreviewLock serializes preview admission across all Destinations of an
// App. It is held only while counting previews and writing their markers.
func AcquirePreviewLock(ctx context.Context, host remote.Host, app string, info LockInfo) (*Lock, error) {
	if info.Time.IsZero() {
		info.Time = time.Now().UTC()
	}
	info.TTLSeconds = 0
	data, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	token := newLockToken()
	dir := path.Join(release.AppDir(app, ""), "preview.lock")
	q := remote.Quote(dir)
	script := safepath.Script("preview lock") + safepath.Creation + safepath.MkdirExcl + lockShellHelpers +
		"yoho_tmp=\n" +
		"yoho_lock_cleanup() { if [ -n \"${yoho_tmp:-}\" ]; then rm -rf \"$yoho_tmp\" 2>/dev/null || true; fi; }\n" +
		"trap 'yoho_lock_cleanup' EXIT\n" +
		"yoho_make " + remote.Quote(path.Dir(dir)) + "\n" +
		"yoho_path " + q + "\n" +
		acquirePreviewDirectoryScript(q, token, sanitizeSingleLine(info.OperationID))

	return runAcquireScript(ctx, host, app, "", dir, script, data, token, 0, time.Now(), false)
}

// acquireDirectoryScript stages info.json, lease, and writers/ into a sibling
// temp directory and publishes atomically via mv while the Destination gate is
// held. Expired locks are retired atomically only when writers/ is empty and
// committing is absent.
func acquireDirectoryScript(q, token string, ttlSeconds int64, opID, manualFlag string, allowTakeover bool) string {
	takeoverBlock := `yoho_writers_state ` + q + `
  yoho_com=0; [ -e ` + q + `/committing ] && yoho_com=1
  printf 'held\t%s\t%s\t%s\t%s\n' "$yoho_now" "$yoho_lexp" "$yoho_ws" "$yoho_com"
  cat ` + q + `/info.json 2>/dev/null || true`
	if allowTakeover {
		takeoverBlock = `yoho_writers_state ` + q + `
  yoho_com=0; [ -e ` + q + `/committing ] && yoho_com=1
  if [ "$yoho_lexp" -gt 0 ] && [ "$yoho_now" -ge "$yoho_lexp" ] && [ "$yoho_com" -eq 0 ] && [ "$yoho_ws" = empty ]; then
   yoho_old_info=$(cat ` + q + `/info.json 2>/dev/null || true)
   yoho_lock_stage
   yoho_lock_retire ` + q + `
   if yoho_mv_err=$(LC_ALL=C mv "$yoho_tmp" ` + q + ` 2>&1); then
    yoho_tmp=
    printf 'acquired_expired\t%s\t%s\t%s\n' "$yoho_now" "$yoho_new_exp" "$yoho_lexp"
    printf '%s\n' "$yoho_old_info"
   else
    printf '%s\n' "$yoho_mv_err" >&2
    echo 'cannot publish Destination lock; check free disk space and permissions' >&2
    exit 1
   fi
  else
   printf 'held\t%s\t%s\t%s\t%s\n' "$yoho_now" "$yoho_lexp" "$yoho_ws" "$yoho_com"
   cat ` + q + `/info.json 2>/dev/null || true
  fi`
	}

	return "for yoho_d in " + q + ".tmp-* " + q + ".old-*; do [ -d \"$yoho_d\" ] && [ ! -L \"$yoho_d\" ] && rm -rf \"$yoho_d\" 2>/dev/null || true; done\n" +
		"yoho_now=$(date +%s)\n" +
		"yoho_ttl=" + strconv.FormatInt(ttlSeconds, 10) + "\n" +
		"yoho_new_exp=0\n" +
		"if [ \"$yoho_ttl\" -gt 0 ]; then yoho_new_exp=$((yoho_now + yoho_ttl)); fi\n" +
		"yoho_lock_stage() {\n" +
		" yoho_tmp=$(mktemp -d " + q + ".tmp-XXXXXX) || { echo 'cannot stage Destination lock; check free disk space and permissions' >&2; exit 1; }\n" +
		" mkdir -m 0700 \"$yoho_tmp/writers\" || { echo 'cannot stage Destination lock; check free disk space and permissions' >&2; exit 1; }\n" +
		" if ! cat > \"$yoho_tmp/info.json\"; then echo 'cannot record Destination lock; check free disk space and permissions' >&2; exit 1; fi\n" +
		" if ! printf '%s\\n%s\\n%s\\n%s\\n' " + remote.Quote(token) + " \"$yoho_new_exp\" " + remote.Quote(opID) + " " + remote.Quote(manualFlag) + " > \"$yoho_tmp/lease\"; then echo 'cannot record Destination lock; check free disk space and permissions' >&2; exit 1; fi\n" +
		"}\n" +
		"if [ ! -e " + q + " ] && [ ! -L " + q + " ]; then\n" +
		" yoho_lock_stage\n" +
		" if yoho_mv_err=$(LC_ALL=C mv \"$yoho_tmp\" " + q + " 2>&1); then\n" +
		"  yoho_tmp=\n" +
		"  printf 'acquired\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_new_exp\"\n" +
		" else\n" +
		"  printf '%s\\n' \"$yoho_mv_err\" >&2\n" +
		"  echo 'cannot publish Destination lock; check free disk space and permissions' >&2\n" +
		"  exit 1\n" +
		" fi\n" +
		"else\n" +
		" if [ ! -d " + q + " ] || [ -L " + q + " ]; then\n" +
		"  echo 'Destination lock path is not a regular directory' >&2\n" +
		"  exit 1\n" +
		" fi\n" +
		" yoho_read_lease " + q + "\n" +
		" " + takeoverBlock + "\n" +
		"fi\n"
}

// acquirePreviewDirectoryScript uses atomic mkdir (preview lock has no
// Destination gate) and writes info.json + lease.
func acquirePreviewDirectoryScript(q, token, opID string) string {
	return "yoho_lock_write() {\n" +
		" if cat > \"$1/info.json\" && printf '%s\\n0\\n%s\\n0\\n' " + remote.Quote(token) + " " + remote.Quote(opID) + " > \"$1/lease\"; then return 0; fi\n" +
		" rm -f \"$1/info.json\" \"$1/lease\"; rmdir \"$1\"\n" +
		" echo 'cannot record Destination lock; check free disk space and permissions' >&2; return 1\n" +
		"}\n" +
		"if yoho_lock_error=$(yoho_mkdir_excl " + q + " 2>&1); then yoho_lock_write " + q + "; echo acquired; else echo held; " +
		"case \"$yoho_lock_error\" in *\": File exists\") ;; *) printf '%s\\n' \"$yoho_lock_error\" >&2; echo 'cannot create Destination lock; check free disk space and permissions' >&2; exit 1 ;; esac; " +
		"cat " + q + "/info.json 2>/dev/null || true; fi\n"
}

func runAcquireScript(ctx context.Context, host remote.Host, app, destination, dir, script string, data []byte, token string, ttlSeconds int64, acquireStart time.Time, useGate bool) (*Lock, error) {
	out, err := host.Output(ctx, remote.Cmd{Script: script, Stdin: bytes.NewReader(data)})
	if err != nil {
		return nil, fmt.Errorf("acquire lock on %s: %w", host.Name(), err)
	}
	status, rest, _ := strings.Cut(out, "\n")
	status = strings.TrimSpace(status)
	switch {
	case status == "acquired" || strings.HasPrefix(status, "acquired\t"):
		parts := strings.Split(status, "\t")
		l := newLockHandle(host, app, destination, dir, token, ttlSeconds, acquireStart, useGate)
		parseNowExp(parts[1:], &l.ServerNow, &l.ExpiresAtUnix)
		return l, nil
	case strings.HasPrefix(status, "acquired_expired\t"):
		parts := strings.Split(status, "\t")
		l := newLockHandle(host, app, destination, dir, token, ttlSeconds, acquireStart, useGate)
		parseNowExp(parts[1:], &l.ServerNow, &l.ExpiresAtUnix)
		var oldExp int64
		if len(parts) >= 4 {
			oldExp, _ = strconv.ParseInt(parts[3], 10, 64)
		}
		var oldHolder LockInfo
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &oldHolder)
		l.Replaced = []ExpiredLock{{
			Server:        host.Name(),
			Holder:        oldHolder,
			ExpiredAtUnix: oldExp,
			ServerNow:     l.ServerNow,
		}}
		return l, nil
	case strings.HasPrefix(status, safepath.HeldLine+"\t"):
		le := &LockedError{Dir: strings.TrimPrefix(status, safepath.HeldLine+"\t")}
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &le.Holder)
		return nil, le
	case strings.HasPrefix(status, safepath.JournalLine+"\t"):
		return nil, &MigrationPendingError{Journal: strings.TrimPrefix(status, safepath.JournalLine+"\t"), Content: rest}
	default:
		parts := strings.Split(status, "\t")
		le := &LockedError{
			Dir:               dir,
			ActiveWriter:      parts[0] == "held_active",
			InterruptedWriter: parts[0] == "held_interrupted",
			Committing:        parts[0] == "held_committing",
		}
		parseNowExp(parts[1:], &le.ServerNow, &le.ExpiresAtUnix)
		if len(parts) >= 4 {
			le.ActiveWriter = le.ActiveWriter || parts[3] == "active"
			le.InterruptedWriter = le.InterruptedWriter || parts[3] == "interrupted"
		}
		if len(parts) >= 5 {
			le.Committing = le.Committing || parts[4] == "1"
		}
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &le.Holder)
		return nil, le
	}
}

func newLockHandle(host remote.Host, app, destination, dir, token string, ttlSeconds int64, acquireStart time.Time, useGate bool) *Lock {
	l := &Lock{
		App:         app,
		Destination: destination,
		Token:       token,
		TTLSeconds:  ttlSeconds,
		AcquiredAt:  acquireStart,
	}
	curToken := token
	recoveryRotated := false
	l.unlock = func(ctx context.Context) error {
		return unlockOne(context.WithoutCancel(ctx), host, app, destination, dir, curToken, useGate)
	}
	l.verify = func(ctx context.Context, minHeadroom time.Duration) (time.Duration, error) {
		if !useGate {
			return 0, nil
		}
		return verifyOne(ctx, host, app, destination, dir, curToken, ttlSeconds, minHeadroom)
	}
	l.pinCommit = func(ctx context.Context) error {
		if !useGate || l.ExpiresAtUnix <= 0 {
			return nil
		}
		err := pinCommitOne(ctx, host, app, destination, dir, curToken, ttlSeconds)
		if err != nil {
			// Best-effort unwind on the host itself in case the pin was written
			// before an SSH reply was lost.
			if uerr := unpinCommitOne(context.WithoutCancel(ctx), host, app, destination, dir, curToken); uerr != nil {
				return fmt.Errorf("%w (unconfirmed commit-pin cleanup on %s: %v; run `yoho lock release --force` once reachable)", err, host.Name(), uerr)
			}
			return err
		}
		return nil
	}
	l.unpinCommit = func(ctx context.Context) error {
		if !useGate || l.ExpiresAtUnix <= 0 {
			return nil
		}
		return unpinCommitOne(context.WithoutCancel(ctx), host, app, destination, dir, curToken)
	}
	l.beginRecovery = func(ctx context.Context, target remote.Host) (remote.Host, bool) {
		if !useGate || l.ExpiresAtUnix <= 0 {
			return target, true
		}
		raw := remote.UnwrapHost(target)
		if recoveryRotated {
			// Already fenced forward writers on this host; verify writers/ is
			// still empty under the current recovery token before proceeding.
			st, err := ReadLock(ctx, raw, app, destination)
			if err != nil || !st.Held || st.ActiveWriter || st.InterruptedWriter {
				return nil, false
			}
			return GuardedHost(raw, app, destination, curToken), true
		}
		nextToken := newLockToken()
		if err := rotateTokenForRecovery(ctx, raw, app, destination, dir, curToken, nextToken); err != nil {
			return nil, false
		}
		curToken = nextToken
		l.Token = nextToken
		recoveryRotated = true
		return GuardedHost(raw, app, destination, curToken), true
	}
	return l
}

// rotateTokenForRecovery atomically verifies under the Destination gate that
// the lock belongs to oldToken and writers/ is completely empty, then rotates
// <lock>/lease line 1 to newToken via temp-file + mv -f so no late forward
// command holding oldToken can enter after recovery starts.
func rotateTokenForRecovery(ctx context.Context, host remote.Host, app, destination, dir, oldToken, newToken string) error {
	q := remote.Quote(dir)
	script := gateOnlyPrelude(app, destination, "lock recovery") + lockShellHelpers +
		"if [ ! -d " + q + " ] || [ -L " + q + " ]; then echo missing; exit 0; fi\n" +
		"yoho_read_lease " + q + "\n" +
		"if [ \"$yoho_ltok\" != " + remote.Quote(oldToken) + " ]; then echo stolen; exit 0; fi\n" +
		"yoho_writers_state " + q + "\n" +
		"if [ \"$yoho_ws\" != empty ]; then printf 'busy_%s\\n' \"$yoho_ws\"; exit 0; fi\n" +
		"printf '%s\\n%s\\n%s\\n%s\\n' " + remote.Quote(newToken) + " \"$yoho_lexp\" \"$yoho_lop\" \"$yoho_lman\" > " + q + "/lease.tmp\n" +
		"mv -f " + q + "/lease.tmp " + q + "/lease\n" +
		"echo rotated\n"

	out, err := host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return err
	}
	status, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if status != "rotated" {
		return fmt.Errorf("cannot enter recovery on %s: %s", host.Name(), status)
	}
	return nil
}

func unlockOne(ctx context.Context, host remote.Host, app, destination, dir, token string, useGate bool) error {
	q := remote.Quote(dir)
	body := "yoho_now=$(date +%s)\n" +
		"if [ ! -e " + q + " ] && [ ! -L " + q + " ]; then echo missing; exit 0; fi\n" +
		"if [ ! -d " + q + " ] || [ -L " + q + " ]; then echo 'Destination lock is not a regular directory' >&2; exit 1; fi\n" +
		"yoho_read_lease " + q + "\n" +
		"if [ \"$yoho_ltok\" != " + remote.Quote(token) + " ]; then\n" +
		" printf 'stolen\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\"\n" +
		" cat " + q + "/info.json 2>/dev/null || true\n" +
		" exit 0\n" +
		"fi\n" +
		"if [ -e " + q + "/committing ]; then\n" +
		" printf 'busy_committing\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\"\n" +
		" cat " + q + "/info.json 2>/dev/null || true\n" +
		" exit 0\n" +
		"fi\n" +
		"yoho_writers_state " + q + "\n" +
		"if [ \"$yoho_ws\" != empty ]; then\n" +
		" printf 'busy_%s\\t%s\\t%s\\n' \"$yoho_ws\" \"$yoho_now\" \"$yoho_lexp\"\n" +
		" cat " + q + "/info.json 2>/dev/null || true\n" +
		" exit 0\n" +
		"fi\n" +
		"yoho_lock_retire " + q + "\n" +
		"echo released"
	var script string
	if useGate {
		script = gateCleanupScript(app, destination, "lock unlock", body)
	} else {
		script = "set -eu\n" + lockShellHelpers + body + "\n"
	}

	out, err := host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return fmt.Errorf("release lock on %s: %w", host.Name(), err)
	}
	status, rest, _ := strings.Cut(out, "\n")
	status = strings.TrimSpace(status)
	switch {
	case status == "" || status == "released" || status == "missing":
		return nil
	case strings.HasPrefix(status, safepath.HeldLine+"\t"):
		le := &LockedError{Dir: strings.TrimPrefix(status, safepath.HeldLine+"\t")}
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &le.Holder)
		return le
	case strings.HasPrefix(status, "stolen"):
		parts := strings.Split(status, "\t")
		ll := &LockLostError{Server: host.Name(), Dir: dir, Reason: "replaced"}
		parseNowExp(parts[1:], &ll.ServerNow, &ll.ExpiresAtUnix)
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &ll.Holder)
		return ll
	case strings.HasPrefix(status, "busy_"):
		parts := strings.Split(status, "\t")
		le := &LockedError{
			Dir:               dir,
			ActiveWriter:      parts[0] == "busy_active",
			InterruptedWriter: parts[0] == "busy_interrupted",
			Committing:        parts[0] == "busy_committing",
		}
		parseNowExp(parts[1:], &le.ServerNow, &le.ExpiresAtUnix)
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &le.Holder)
		return le
	default:
		return nil
	}
}

func verifyOne(ctx context.Context, host remote.Host, app, destination, dir, token string, ttlSeconds int64, minHeadroom time.Duration) (time.Duration, error) {
	q := remote.Quote(dir)
	headSec := int64(minHeadroom / time.Second)
	if headSec < 0 {
		headSec = 0
	}
	script := gateOnlyPrelude(app, destination, "lock verify") + lockShellHelpers +
		"yoho_now=$(date +%s)\n" +
		"if [ ! -d " + q + " ] || [ -L " + q + " ]; then printf 'released\\t%s\\n' \"$yoho_now\"; exit 0; fi\n" +
		"yoho_read_lease " + q + "\n" +
		"if [ \"$yoho_ltok\" != " + remote.Quote(token) + " ]; then\n" +
		" printf 'replaced\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\"\n" +
		" cat " + q + "/info.json 2>/dev/null || true\n" +
		" exit 0\n" +
		"fi\n" +
		"if [ ! -e " + q + "/committing ] && [ \"$yoho_lexp\" -gt 0 ]; then\n" +
		" if [ \"$yoho_now\" -ge \"$yoho_lexp\" ]; then\n" +
		"  printf 'expired\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\"\n" +
		"  exit 0\n" +
		" fi\n" +
		" yoho_rem=$((yoho_lexp - yoho_now))\n" +
		" if [ \"$yoho_rem\" -lt " + strconv.FormatInt(headSec, 10) + " ]; then\n" +
		"  printf 'insufficient_ttl\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\"\n" +
		"  exit 0\n" +
		" fi\n" +
		"fi\n" +
		"printf 'ok\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\"\n"

	out, err := host.Output(ctx, remote.Cmd{Script: script, ReadOnly: true})
	if err != nil {
		return 0, fmt.Errorf("verify lock on %s: %w", host.Name(), err)
	}
	status, rest, _ := strings.Cut(out, "\n")
	status = strings.TrimSpace(status)
	if strings.HasPrefix(status, safepath.HeldLine+"\t") {
		le := &LockedError{Dir: strings.TrimPrefix(status, safepath.HeldLine+"\t")}
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &le.Holder)
		return 0, le
	}
	parts := strings.Split(status, "\t")
	var srvNow, exp int64
	parseNowExp(parts[1:], &srvNow, &exp)
	switch parts[0] {
	case "ok", "acquired", "":
		if exp > 0 && srvNow > 0 && exp > srvNow {
			return time.Duration(exp-srvNow) * time.Second, nil
		}
		return 0, nil
	default:
		ll := &LockLostError{
			Server:        host.Name(),
			Dir:           dir,
			Reason:        parts[0],
			TTLSeconds:    ttlSeconds,
			ServerNow:     srvNow,
			ExpiresAtUnix: exp,
		}
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &ll.Holder)
		return 0, ll
	}
}

func pinCommitOne(ctx context.Context, host remote.Host, app, destination, dir, token string, ttlSeconds int64) error {
	q := remote.Quote(dir)
	script := gateOnlyPrelude(app, destination, "lock pin") + lockShellHelpers +
		"yoho_now=$(date +%s)\n" +
		"if [ ! -d " + q + " ] || [ -L " + q + " ]; then printf 'released\\t%s\\n' \"$yoho_now\"; exit 0; fi\n" +
		"yoho_read_lease " + q + "\n" +
		"if [ \"$yoho_ltok\" != " + remote.Quote(token) + " ]; then\n" +
		" printf 'replaced\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\"\n" +
		" cat " + q + "/info.json 2>/dev/null || true\n" +
		" exit 0\n" +
		"fi\n" +
		"if [ ! -e " + q + "/committing ] && [ \"$yoho_lexp\" -gt 0 ] && [ \"$yoho_now\" -ge \"$yoho_lexp\" ]; then\n" +
		" printf 'expired\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\"\n" +
		" exit 0\n" +
		"fi\n" +
		"printf '%s\\n' \"$yoho_now\" > " + q + "/committing\n" +
		"printf 'pinned\\t%s\\t%s\\n' \"$yoho_now\" \"$yoho_lexp\"\n"

	out, err := host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return fmt.Errorf("pin lock on %s: %w", host.Name(), err)
	}
	status, rest, _ := strings.Cut(out, "\n")
	status = strings.TrimSpace(status)
	if strings.HasPrefix(status, safepath.HeldLine+"\t") {
		le := &LockedError{Dir: strings.TrimPrefix(status, safepath.HeldLine+"\t")}
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &le.Holder)
		return le
	}
	parts := strings.Split(status, "\t")
	if parts[0] == "pinned" || parts[0] == "acquired" || parts[0] == "" {
		return nil
	}
	var srvNow, exp int64
	parseNowExp(parts[1:], &srvNow, &exp)
	ll := &LockLostError{
		Server:        host.Name(),
		Dir:           dir,
		Reason:        parts[0],
		TTLSeconds:    ttlSeconds,
		ServerNow:     srvNow,
		ExpiresAtUnix: exp,
	}
	_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &ll.Holder)
	return ll
}

func unpinCommitOne(ctx context.Context, host remote.Host, app, destination, dir, token string) error {
	q := remote.Quote(dir)
	body := "if [ ! -d " + q + " ] || [ -L " + q + " ]; then echo missing; exit 0; fi\n" +
		"yoho_read_lease " + q + "\n" +
		"if [ \"$yoho_ltok\" != " + remote.Quote(token) + " ]; then echo stolen; exit 0; fi\n" +
		"rm -f " + q + "/committing\n" +
		"echo unpinned"
	script := gateCleanupScript(app, destination, "lock unpin", body)

	out, err := host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return fmt.Errorf("unpin lock on %s: %w", host.Name(), err)
	}
	status, rest, _ := strings.Cut(out, "\n")
	status = strings.TrimSpace(status)
	if strings.HasPrefix(status, safepath.HeldLine+"\t") {
		le := &LockedError{Dir: strings.TrimPrefix(status, safepath.HeldLine+"\t")}
		_ = json.Unmarshal([]byte(strings.TrimSpace(rest)), &le.Holder)
		return le
	}
	return nil
}

func parseNowExp(fields []string, now, exp *int64) {
	if len(fields) >= 1 {
		*now, _ = strconv.ParseInt(fields[0], 10, 64)
	}
	if len(fields) >= 2 {
		*exp, _ = strconv.ParseInt(fields[1], 10, 64)
	}
}

// AcquireLocks is the single multi-Server lock coordinator. On refusal it
// releases every acquired lock, and cleanup uses an uncancelled context.
// take permits the CLI's existing --lock-wait policy without duplicating order.
func AcquireLocks(ctx context.Context, hosts []plan.NamedHost, app, dest string, info LockInfo, take func(context.Context, plan.NamedHost, LockInfo) (*Lock, error)) (*Lock, error) {
	hosts = slices.Clone(hosts)
	slices.SortFunc(hosts, func(a, b plan.NamedHost) int { return strings.Compare(a.Name, b.Name) })
	token := newLockToken()
	var held []*Lock
	var heldHosts []plan.NamedHost
	unlockAll := func(ctx context.Context) error {
		var errs []error
		for i := len(held) - 1; i >= 0; i-- {
			errs = append(errs, held[i].Unlock(context.WithoutCancel(ctx)))
		}
		return errors.Join(errs...)
	}
	for _, h := range hosts {
		var l *Lock
		var e error
		if take != nil {
			l, e = take(ctx, h, info)
		} else {
			l, e = acquireLockWithToken(ctx, h.Host, app, dest, info, token)
		}
		if e != nil {
			return nil, errors.Join(e, unlockAll(ctx))
		}
		held = append(held, l)
		heldHosts = append(heldHosts, h)
	}
	if len(held) == 1 {
		return held[0], nil
	}
	agg := &Lock{
		App:         app,
		Destination: dest,
		TTLSeconds:  info.TTLSeconds,
		unlock:      unlockAll,
	}
	// Each host may have its own token if acquired via custom take; keep per-host
	// locks for Guard, Verify, PinCommit, UnpinCommit.
	hostLock := make(map[string]*Lock, len(held))
	for i, l := range held {
		hostLock[heldHosts[i].Name] = l
		if agg.Token == "" {
			agg.Token = l.Token
		}
		agg.Replaced = append(agg.Replaced, l.Replaced...)
		if dl, ok := l.Deadline(); ok {
			if agg.deadline.IsZero() || dl.Before(agg.deadline) {
				agg.deadline = dl
				agg.ExpiresAtUnix = l.ExpiresAtUnix
				agg.ServerNow = l.ServerNow
				agg.AcquiredAt = l.AcquiredAt
			}
		}
	}
	agg.verify = func(ctx context.Context, minHeadroom time.Duration) (time.Duration, error) {
		var minRem time.Duration
		for i, l := range held {
			rem, err := l.Verify(ctx, minHeadroom)
			if err != nil {
				return 0, err
			}
			if i == 0 || (rem > 0 && (minRem == 0 || rem < minRem)) {
				minRem = rem
			}
		}
		return minRem, nil
	}
	agg.pinCommit = func(ctx context.Context) error {
		for k, l := range held {
			if err := l.PinCommit(ctx); err != nil {
				// Unwind earlier hosts 0..k-1 (host k already unwound itself).
				var unconfirmed []string
				for j := k - 1; j >= 0; j-- {
					if uerr := held[j].UnpinCommit(context.WithoutCancel(ctx)); uerr != nil {
						unconfirmed = append(unconfirmed, heldHosts[j].Name)
					}
				}
				if len(unconfirmed) > 0 {
					return fmt.Errorf("%w (unconfirmed commit-pin cleanup on %s; run `yoho lock release --force` once reachable)", err, strings.Join(unconfirmed, ", "))
				}
				return err
			}
		}
		return nil
	}
	agg.unpinCommit = func(ctx context.Context) error {
		var errs []error
		for i := len(held) - 1; i >= 0; i-- {
			errs = append(errs, held[i].UnpinCommit(context.WithoutCancel(ctx)))
		}
		return errors.Join(errs...)
	}
	agg.hostLocks = hostLock
	return agg, nil
}
