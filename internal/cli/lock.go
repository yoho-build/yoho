package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/deploy"
	"github.com/yoho-build/yoho/internal/hooks"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/remote"
)

func init() { extraCommands = append(extraCommands, lockCmd) }

// lockWaitFlag is --lock-wait[=DURATION] on the commands that take the
// Destination lock.
const lockWaitFlag = "lock-wait"

// defaultLockWait is --lock-wait without a value (15m > 10m default lock_ttl
// so a bare --lock-wait outlasts and automatically takes over a dead run).
const defaultLockWait = 15 * time.Minute

// lockPollInterval is how often --lock-wait checks the lock (tests shorten
// it).
var lockPollInterval = 15 * time.Second

// addLockWaitFlag adds --lock-wait to c.
func addLockWaitFlag(c *cobra.Command) {
	c.Flags().Duration(lockWaitFlag, 0, "Wait for a held Destination lock instead of refusing (bare flag: 15m), checking every 15s")
	c.Flags().Lookup(lockWaitFlag).NoOptDefVal = defaultLockWait.String()
}

// lockedRuntime is the runtime for a caller that holds the Destination
// lock itself.
func (a *app) lockedRuntime() plan.Runtime {
	if a.dest.Runtime == "swarm" && swarmRuntime != nil {
		return swarmRuntime(true)
	}
	if a.dest.Roles != nil {
		return deploy.Roles{LockHeld: true}
	}
	return deploy.Compose{LockHeld: true}
}

func (a *app) hooksDir() string {
	dir := a.cfg.Hooks.Path
	if dir == "" {
		dir = hooks.DefaultDir
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(a.dir, dir)
	}
	return dir
}

// lockTTL returns the Server-clock TTL in seconds for info.Command on a.dest,
// returning 0 for exempt operations whose writes cannot be Server-fenced or
// legitimately exceed the deploy lock default.
func (a *app) lockTTL(info deploy.LockInfo) int64 {
	cmd := info.Command
	if cmd == deploy.ManualLockCommand ||
		cmd == "backup" ||
		cmd == "restore" ||
		strings.HasPrefix(cmd, "backup ") ||
		strings.HasPrefix(cmd, "restore ") ||
		cmd == "app start" ||
		cmd == "db promote" ||
		cmd == "service move" ||
		cmd == "tunnel route" ||
		cmd == "deploy --cutover" ||
		cmd == "rollback --cutover" ||
		cmd == "remove" ||
		cmd == "preview down" ||
		cmd == "preview prune" {
		return 0
	}
	if a.dest.Runtime == "swarm" || a.dest.Migrate != nil {
		return 0
	}
	if a.cfg.Network.Mesh == "wireguard" {
		return 0
	}
	if cmd == "deploy" || cmd == "preview up" {
		if a.cfg.Registry != nil || a.cfg.Transport.Mode == "pussh" || a.cfg.Builder.Location == "remote" || a.cfg.Builder.Location == "server" {
			return 0
		}
	}
	if cmd == "deploy" || cmd == "rollback" || cmd == "secrets rotate" || cmd == "preview up" {
		if hooks.HasAny(a.hooksDir(), hooks.LockedNames...) {
			return 0
		}
	}
	d := a.cfg.ResolveLockTTL(a.dest)
	if d <= 0 {
		return 0
	}
	return int64(d / time.Second)
}

// acquireLock takes the Destination lock on h (the first Server), waiting
// up to --lock-wait while someone else holds it.
func (a *app) acquireLock(ctx context.Context, h remote.Host, info deploy.LockInfo) (*deploy.Lock, error) {
	if a.rolesLocksHeld {
		return &deploy.Lock{}, nil
	}
	if info.Performer == "" {
		info.Performer = performer()
	}
	if info.OperationID == "" {
		info.OperationID = operationID(ctx)
	}
	if info.TTLSeconds == 0 && info.Command != deploy.ManualLockCommand {
		info.TTLSeconds = a.lockTTL(info)
	}
	lock, err := a.waitLock(ctx, func(ctx context.Context) (*deploy.Lock, error) {
		return deploy.AcquireLock(ctx, h, a.cfg.App, a.destName, info)
	})
	if err != nil {
		return nil, err
	}
	if len(lock.Replaced) > 0 {
		a.reportReplacedLocks(ctx, lock.Replaced)
	}
	return lock, nil
}

func (a *app) reportReplacedLocks(ctx context.Context, replaced []deploy.ExpiredLock) {
	for _, r := range replaced {
		ago := r.ExpiredAgo().Round(time.Second)
		who := describeHolder(r.Holder)
		a.ui.Warn("cleared expired lock on %s: %s (expired %s ago)", r.Server, who, ago)
		f := map[string]any{
			"server":        r.Server,
			"destination":   a.destName,
			"holder":        lockFields(r.Holder, true),
			"expired_ago_s": int(ago.Seconds()),
		}
		if r.ExpiredAtUnix > 0 {
			f["expired_at"] = time.Unix(r.ExpiredAtUnix, 0).UTC().Format(time.RFC3339)
		}
		a.ui.Event("lock_expired_cleared", "", f)
	}
	auditNoteClearedExpiredLock(ctx, replaced)
}

// waitLock calls take until it does not fail with *deploy.LockedError, for
// at most a.lockWait, printing who holds the lock on every check.
func (a *app) waitLock(ctx context.Context, take func(context.Context) (*deploy.Lock, error)) (*deploy.Lock, error) {
	deadline := time.Now().Add(a.lockWait)
	waited := false
	for {
		lock, err := take(ctx)
		var le *deploy.LockedError
		if err == nil || a.lockWait <= 0 || !errors.As(err, &le) {
			if err == nil && waited {
				a.ui.Event("lock_acquired", "  lock acquired", map[string]any{"destination": a.destName})
			}
			return lock, err
		}
		// An interrupted Server mutation cannot auto-expire; stop waiting so
		// the operator sees the inspection hint right away instead of polling 15m.
		if le.InterruptedWriter {
			return nil, err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, fmt.Errorf("gave up after waiting %s for the Destination lock: %w", a.lockWait, err)
		}
		waited = true
		hf := lockFieldsWithMeta(le.Holder, true, le.ServerNow, le.ExpiresAtUnix, le.ActiveWriter, le.InterruptedWriter, le.Committing)
		f := map[string]any{"holder": hf, "waited_s": int((a.lockWait - left).Seconds()), "left_s": int(left.Seconds())}
		a.ui.Waiting(fmt.Sprintf("waiting for the lock of %s (%s left): %s", a.destName, roundDur(left), describeHolderWithMeta(le.Holder, le.ServerNow, le.ExpiresAtUnix, le.ActiveWriter, le.InterruptedWriter, le.Committing, false)), f)
		t := time.NewTimer(min(lockPollInterval, left))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// describeHolder is one line about a lock holder.
func describeHolder(h deploy.LockInfo) string {
	who := h.Performer
	if who == "" {
		who = "unknown"
	}
	s := "held by " + who
	switch {
	case h.Command == deploy.ManualLockCommand:
		s += " (yoho lock acquire)"
	case h.Command != "":
		s += " (" + strings.TrimSpace(h.Command+" "+h.Version) + ")"
	}
	if !h.Time.IsZero() {
		s += " since " + h.Time.Local().Format("2006-01-02 15:04:05")
	}
	if h.Message != "" {
		s += ": " + h.Message
	}
	return s
}

func describeHolderWithMeta(h deploy.LockInfo, serverNow, expiresAtUnix int64, activeWriter, interruptedWriter, committing, forStatus bool) string {
	s := describeHolder(h)
	switch {
	case activeWriter:
		s += " (active Server command finishing)"
	case committing:
		if expiresAtUnix > 0 && serverNow >= expiresAtUnix {
			s += " (expired; rollout/commit in progress or interrupted)"
		} else {
			s += " (rollout/commit in progress)"
		}
	case interruptedWriter:
		s += " (interrupted Server mutation; run `yoho lock release --force` after inspecting)"
	case expiresAtUnix > 0 && serverNow > 0:
		if serverNow < expiresAtUnix {
			rem := (time.Duration(expiresAtUnix-serverNow) * time.Second).Round(time.Second)
			s += " (expires in " + rem.String() + ")"
		} else {
			ago := (time.Duration(serverNow-expiresAtUnix) * time.Second).Round(time.Second)
			if forStatus {
				s += " (expired " + ago.String() + " ago; next command will take over automatically)"
			} else {
				s += " (expired " + ago.String() + " ago)"
			}
		}
	}
	return s
}

// lockFields are the --json fields of a lock holder.
func lockFields(h deploy.LockInfo, locked bool) map[string]any {
	return lockFieldsWithMeta(h, locked, 0, 0, false, false, false)
}

func lockFieldsWithMeta(h deploy.LockInfo, locked bool, serverNow, expiresAtUnix int64, activeWriter, interruptedWriter, committing bool) map[string]any {
	f := map[string]any{"locked": locked}
	if !locked {
		return f
	}
	f["performer"], f["command"] = h.Performer, h.Command
	if h.Version != "" {
		f["version"] = h.Version
	}
	if h.Message != "" {
		f["message"] = h.Message
	}
	if !h.Time.IsZero() {
		f["since"] = h.Time.UTC().Format(time.RFC3339)
	}
	if h.OperationID != "" {
		f["operation_id"] = h.OperationID
	}
	if h.TTLSeconds > 0 {
		f["ttl_seconds"] = h.TTLSeconds
	}
	if expiresAtUnix > 0 {
		f["expires_at"] = time.Unix(expiresAtUnix, 0).UTC().Format(time.RFC3339)
		if serverNow > 0 {
			f["expired"] = serverNow >= expiresAtUnix
		}
	}
	if activeWriter {
		f["active_writer"] = true
	}
	if interruptedWriter {
		f["interrupted_writer"] = true
	}
	if committing {
		f["committing"] = true
	}
	f["manual"] = h.Command == deploy.ManualLockCommand
	return f
}

func lockCmd(g *globals) *cobra.Command {
	c := &cobra.Command{
		Use:   "lock",
		Short: "Hold, inspect or release the Destination lock",
		Long: `Every deploy, apply, rollback, secrets rotate, Backup, restore and drill
takes the Destination lock on its (first) Server; a second one refuses
while it is held (or waits with --lock-wait).

By default, automatic deploy locks expire after 10 minutes (configurable via
lock_ttl in yoho.yml) once no Server mutation is running or interrupted.

'yoho lock acquire -m MESSAGE' holds it by hand, e.g. during maintenance:
deploys, rollbacks and Scheduled Backups refuse with your message until
'yoho lock release' (manual locks never expire automatically).
'yoho lock status' shows who holds it and when it expires.
'yoho lock release --force' also removes a lock a killed command left.`,
	}
	var message string
	acquire := &cobra.Command{
		Use:   "acquire -m MESSAGE",
		Short: "Hold the Destination lock until `yoho lock release`",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := g.load(cmd)
			if err != nil {
				return err
			}
			if strings.TrimSpace(message) == "" {
				return a.fail(&hintError{"a lock needs a message", "say why, e.g. `yoho lock acquire -m \"database maintenance\"`"})
			}
			if a.dest.Roles != nil {
				return a.rolesManualLock(cmd.Context(), "acquire", message, false)
			}
			return a.lockRun(cmd.Context(), func(ctx context.Context, h remote.Host) error {
				info := deploy.LockInfo{Performer: performer(), Command: deploy.ManualLockCommand, Message: message, Time: time.Now().UTC()}
				step := a.ui.Step(a.dest.Servers[0], "Acquire lock")
				if _, err := a.acquireLock(ctx, h, info); err != nil {
					step.Fail(err, hintFor(err, "check that the Server is reachable"))
					return &silentError{err}
				}
				if err := beginOperation(ctx); err != nil {
					return err
				}
				step.Done()
				a.ui.Event("lock", "Locked "+a.cfg.App+"/"+a.destName+": "+message+"\n  release with `yoho lock release`",
					withAction(lockFields(info, true), "acquire"))
				return nil
			})
		},
	}
	acquire.Flags().StringVarP(&message, "message", "m", "", "Why the Destination is locked (shown to everyone it blocks)")
	addLockWaitFlag(acquire)

	status := &cobra.Command{
		Use:   "status",
		Short: "Show who holds the Destination lock",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := g.load(cmd)
			if err != nil {
				return err
			}
			if a.dest.Roles != nil {
				return a.rolesManualLock(cmd.Context(), "status", "", false)
			}
			return a.lockRun(cmd.Context(), func(ctx context.Context, h remote.Host) error {
				st, err := deploy.ReadLock(ctx, h, a.cfg.App, a.destName)
				if err != nil {
					a.ui.Error(err, hintFor(err, "check that the Server is reachable"))
					return &silentError{err}
				}
				human := a.cfg.App + "/" + a.destName + " is not locked"
				if st.Held {
					human = a.cfg.App + "/" + a.destName + " is locked: " + describeHolderWithMeta(st.Info, st.ServerNow, st.ExpiresAtUnix, st.ActiveWriter, st.InterruptedWriter, st.Committing, true)
				}
				a.ui.Event("lock", human, withAction(lockFieldsWithMeta(st.Info, st.Held, st.ServerNow, st.ExpiresAtUnix, st.ActiveWriter, st.InterruptedWriter, st.Committing), "status"))
				return nil
			})
		},
	}

	var force bool
	release := &cobra.Command{
		Use:   "release [--force]",
		Short: "Release a lock taken with `yoho lock acquire` (--force: any lock)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := g.load(cmd)
			if err != nil {
				return err
			}
			if a.dest.Roles != nil {
				return a.rolesManualLock(cmd.Context(), "release", "", force)
			}
			return a.lockRun(cmd.Context(), func(ctx context.Context, h remote.Host) error {
				step := a.ui.Step(a.dest.Servers[0], "Release lock")
				stBefore, e := deploy.ReadLock(ctx, h, a.cfg.App, a.destName)
				if e != nil {
					step.Fail(e, hintFor(e, "check that the Server is reachable"))
					return &silentError{e}
				}
				if stBefore.Held && (force || stBefore.Info.Command == deploy.ManualLockCommand) {
					if e = beginOperation(ctx); e != nil {
						return e
					}
				}
				info, held, err := deploy.ReleaseLock(ctx, h, a.cfg.App, a.destName, force)
				var le *deploy.LockedError
				if errors.As(err, &le) {
					if le.Gate() {
						step.Fail(err, lockHint(le))
						return &silentError{err}
					}
					if le.ActiveWriter {
						err = fmt.Errorf("the lock is %s and an active Server command is still running", describeHolder(info))
						step.Fail(err, "wait for the active Server command to finish before releasing the lock")
						return &silentError{err}
					}
					err = fmt.Errorf("the lock is %s, not by `yoho lock acquire`", describeHolder(info))
					step.Fail(err, "wait for it to finish; if that run was killed (nothing is running), rerun with --force")
					return &silentError{err}
				}
				if err != nil {
					step.Fail(err, "check that the Server is reachable")
					return &silentError{err}
				}
				if !held {
					step.Skip("not locked")
					a.ui.Event("lock", "", withAction(lockFields(info, false), "release"))
					return nil
				}
				step.Done(describeHolder(info))
				f := withAction(lockFields(info, true), "release")
				f["locked"], f["released"] = false, true
				a.ui.Event("lock", "Released the lock of "+a.cfg.App+"/"+a.destName, f)
				return nil
			})
		},
	}
	release.Flags().BoolVar(&force, "force", false, "Also remove a lock a running or killed command holds")
	c.AddCommand(acquire, status, release)
	return c
}

func withAction(f map[string]any, action string) map[string]any {
	f["action"] = action
	return f
}

// lockRun connects to the Destination's first Server (the lock lives
// there) and runs f.
func (a *app) lockRun(ctx context.Context, f func(context.Context, remote.Host) error) error {
	name := a.dest.Servers[0]
	srv := a.cfg.Servers[name]
	step := a.ui.Step(name, "Connect %s", srv.SSH)
	h, err := remote.NewSSH(name, srv.SSH, srv.Sudo, a.sshOptions())
	if err != nil {
		step.Fail(err, "check `ssh "+srv.SSH+"` works without a password")
		return &silentError{err}
	}
	defer h.Close()
	step.Done()
	return f(ctx, h)
}
