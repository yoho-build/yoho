package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/backup"
	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/deploy"
	"github.com/yoho-build/yoho/internal/hooks"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/secrets"
	"github.com/yoho-build/yoho/internal/ui"
)

func init() {
	extraCommands = append(extraCommands, backupCmd)
}

// backupJob is a Backup job resolved against the Yoho file and compose
// file: which Services, which Backup Target, and the target's secrets.
type backupJob struct {
	name       string // empty for an ad-hoc job (single Backup Target, no jobs)
	cfg        config.BackupJob
	targetName string
	target     config.BackupTarget
	services   map[string]config.ServiceBackup
	password   string
	env        map[string]string
	rcloneConf string         // resolved rclone_config_secret; never stored on the Server as a secret file
	store      *secrets.Store // nil when the target needs no secrets
	// local is the restored Destination's own store when store is another
	// Destination's (restore --from): output is redacted with both.
	local *secrets.Store
	// generatedOwners maps x-yoho.generate keys to the Services declaring
	// them (set by resolveServices).
	generatedOwners map[string][]string
}

func (j *backupJob) label() string {
	if j.name == "" {
		return "target " + j.targetName
	}
	return j.name
}

// loadForJob loads the App for Backup job name (any job when empty). A job
// pins its Destination, so -d may be omitted when the job names it.
func (g *globals) loadForJob(cmd *cobra.Command, name string) (*app, error) {
	if name != "" && g.destination == "" {
		p := g.configPath
		if p == "" {
			if wd, err := os.Getwd(); err == nil {
				p, _ = config.Find(wd)
			}
		}
		if p != "" {
			if cfg, err := config.Load(p); err == nil {
				if j, ok := cfg.Backups.Jobs[name]; ok {
					g.destination = j.Destination
				}
			}
		}
	}
	return g.load(cmd)
}

// selectBackupJob picks job name, the only job of the Destination, or,
// with no jobs at all, the only Backup Target.
func (a *app) selectBackupJob(name string) (*backupJob, error) {
	return a.selectBackupJobFor(name, a.destName)
}

// selectBackupJobFor is selectBackupJob for the Backups of Destination dest
// (restore --from selects the source Destination's job and Backup Target).
func (a *app) selectBackupJobFor(name, dest string) (*backupJob, error) {
	jobs := a.cfg.Backups.Jobs
	if name != "" {
		jc, ok := jobs[name]
		if !ok {
			return nil, fmt.Errorf("no Backup job %q in %s%s", name, a.path, jobList(jobs))
		}
		if jc.Destination != dest {
			if dest != a.destName {
				return nil, fmt.Errorf("Backup job %s belongs to Destination %s, not %s (the --from Destination)", name, jc.Destination, dest)
			}
			return nil, fmt.Errorf("Backup job %s belongs to Destination %s, not %s\nhint: pass -d %s", name, jc.Destination, dest, jc.Destination)
		}
		return a.newBackupJob(name, jc)
	}
	var mine []string
	for _, n := range sortedKeys(jobs) {
		if jobs[n].Destination == dest {
			mine = append(mine, n)
		}
	}
	switch {
	case len(mine) == 1:
		return a.newBackupJob(mine[0], jobs[mine[0]])
	case len(mine) > 1:
		return nil, fmt.Errorf("several Backup jobs for %s; name one: %s", dest, strings.Join(mine, ", "))
	case len(a.cfg.Backups.Targets) == 1:
		for tn := range a.cfg.Backups.Targets {
			return a.newBackupJob("", config.BackupJob{Destination: dest, Target: tn})
		}
	}
	return nil, fmt.Errorf("no Backup job for Destination %s\nhint: add backups.targets and backups.jobs to %s", dest, a.path)
}

func jobList(jobs map[string]config.BackupJob) string {
	if len(jobs) == 0 {
		return " (no jobs defined)"
	}
	return "; jobs: " + strings.Join(sortedKeys(jobs), ", ")
}

func (a *app) newBackupJob(name string, jc config.BackupJob) (*backupJob, error) {
	t, ok := a.cfg.Backups.Targets[jc.Target]
	if !ok {
		return nil, fmt.Errorf("Backup job %s: no Backup Target %q", name, jc.Target)
	}
	return &backupJob{name: name, cfg: jc, targetName: jc.Target, target: t}, nil
}

// resolveServices fills j.services from x-yoho.backup in the compose file.
func (a *app) resolveServices(ctx context.Context, j *backupJob) error {
	r, err := a.compose(ctx)
	if err != nil {
		return err
	}
	all := map[string]config.ServiceBackup{}
	j.generatedOwners = map[string][]string{}
	for _, svc := range sortedKeys(r.Ext) {
		ext := r.Ext[svc]
		if ext.Backup != nil {
			all[svc] = *ext.Backup
		}
		for key := range ext.Generate {
			j.generatedOwners[key] = append(j.generatedOwners[key], svc)
		}
	}
	j.services = map[string]config.ServiceBackup{}
	if len(j.cfg.Services) == 0 {
		j.services = all
	}
	for _, svc := range j.cfg.Services {
		sb, ok := all[svc]
		if !ok {
			return fmt.Errorf("Service %s of job %s has no x-yoho.backup in the compose file", svc, j.label())
		}
		j.services[svc] = sb
	}
	if len(j.services) == 0 {
		return errors.New("no Service has x-yoho.backup; add e.g. `x-yoho: {backup: {volumes: [data]}}` to a Service")
	}
	if j.cfg.Retries > 0 {
		for _, svc := range sortedKeys(j.services) {
			sb := j.services[svc]
			if len(sb.Dump) > 0 || len(sb.PreBackup) > 0 {
				return fmt.Errorf("Scheduled Backup retries require volume-only Services without dump or pre_backup commands (Service %s)", svc)
			}
		}
	}
	return nil
}

// resolveTargetSecrets loads the Backup Target's password and env secrets
// from the secrets of the job's Destination: for `restore --from SRC` that is
// SRC's (.yoho/secrets, .yoho/secrets.SRC, SRC's secrets.values), whose Backups the Target holds, not the
// Destination being restored into.
func (a *app) resolveTargetSecrets(ctx context.Context, j *backupJob) error {
	j.env = map[string]string{}
	if !targetNeedsSecrets(j.target) {
		return nil
	}
	dest := j.cfg.Destination
	if dest == "" {
		dest = a.destName
	}
	var store *secrets.Store
	var err error
	if dest == a.destName {
		store, err = a.loadSecrets(ctx, nil)
	} else {
		store, err = a.loadSourceSecrets(ctx, dest, j.target.SecretKeys())
		if err == nil {
			// The restore runs in this Destination, whose own secrets can
			// show up in its output too.
			j.local, err = a.loadSecrets(ctx, nil)
		}
	}
	if err != nil {
		return err
	}
	j.store = store
	get := func(k string) (string, error) {
		v, ok := store.Get(k)
		if !ok {
			return "", fmt.Errorf("secret %s for Backup Target %s is not defined in .yoho/secrets, .yoho/secrets.%s or secrets.values of Destination %s", k, j.targetName, dest, dest)
		}
		return v, nil
	}
	if k := j.target.PasswordSecret; k != "" {
		if j.password, err = get(k); err != nil {
			return err
		}
	}
	for _, k := range j.target.EnvSecrets {
		if j.env[k], err = get(k); err != nil {
			return err
		}
	}
	if k := j.target.RcloneConfigSecret; k != "" {
		if j.rcloneConf, err = get(k); err != nil {
			return err
		}
	}
	return nil
}

// loadSourceSecrets loads the secrets of another Destination of this App
// (the --from source), with that Destination's own secrets configuration.
// Only Backup Target keys (keys) are read from it, so the source's nonempty
// contract applies to those keys only, not to its App secrets.
func (a *app) loadSourceSecrets(ctx context.Context, dest string, keys []string) (*secrets.Store, error) {
	cfg, _, _, err := config.LoadForDestination(a.path, dest)
	if err != nil {
		return nil, fmt.Errorf("load Destination %s for its Backup Target secrets: %w", dest, err)
	}
	sc := cfg.Secrets
	sc.Nonempty = nil
	for _, k := range cfg.Secrets.Nonempty {
		if contains(keys, k) {
			sc.Nonempty = append(sc.Nonempty, k)
		}
	}
	return secrets.Load(ctx, a.dir, dest, sc, secrets.LoadOptions{
		Warn:    func(msg string) { a.ui.Warn("%s", msg) },
		Retries: resolveSecretsRetries(a.g.secretsRetries, os.Getenv("YOHO_SECRETS_RETRIES"), stdinIsTTY()),
		OnWait: func(ev secrets.WaitEvent) {
			a.ui.Waiting("waiting for secrets provider approval… ("+ev.Provider+")", map[string]any{"provider": ev.Provider, "key": ev.Key, "elapsed_ms": ev.Elapsed.Milliseconds()})
		},
	})
}

// targetNeedsSecrets reports whether the Backup Target references secrets.
func targetNeedsSecrets(t config.BackupTarget) bool { return len(t.SecretKeys()) > 0 }

// redact wraps w in the secrets redactor when secrets were loaded.
func (j *backupJob) redact(w io.Writer) (io.Writer, func()) {
	if j.store == nil {
		return w, func() {}
	}
	if j.local == nil {
		r := j.store.Redactor(w)
		return r, func() { r.Flush() }
	}
	outer := j.local.Redactor(w)
	r := j.store.Redactor(outer)
	return r, func() { r.Flush(); outer.Flush() }
}

// prepareBackup resolves job, Services and secrets with UI steps.
func (a *app) prepareBackup(ctx context.Context, name string, needServices bool) (*backupJob, error) {
	return a.prepareBackupFor(ctx, name, a.destName, needServices)
}

// prepareBackupFor is prepareBackup for the Backup job of Destination dest.
func (a *app) prepareBackupFor(ctx context.Context, name, dest string, needServices bool) (*backupJob, error) {
	j, err := a.selectBackupJobFor(name, dest)
	if err != nil {
		return nil, err
	}
	if needServices {
		step := a.ui.Step("", "Load compose")
		if err := a.resolveServices(ctx, j); err != nil {
			step.Fail(err, "run `yoho config check`")
			return nil, &silentError{err}
		}
		step.Done(strings.Join(sortedKeys(j.services), ", "))
	}
	if targetNeedsSecrets(j.target) {
		step := a.ui.Step("", "Resolve Backup Target secrets")
		if err := a.resolveTargetSecrets(ctx, j); err != nil {
			step.Fail(err, secretsHint(err, "check .yoho/secrets and that op / bw / bws are signed in"))
			return nil, &silentError{err}
		}
		step.Done()
	} else {
		j.env = map[string]string{}
	}
	return j, nil
}

func (a *app) backupLock(h remote.Host, command string) backup.LockFunc {
	return func(ctx context.Context) (func(context.Context) error, error) {
		if a.dest.Roles != nil {
			hosts, closeHosts, e := a.connect(ctx)
			if e != nil {
				return nil, e
			}
			l, e := a.operationLocks(ctx, hosts, deploy.LockInfo{Command: command}, false)
			if e != nil {
				closeHosts()
				return nil, e
			}
			if e = beginOperation(ctx); e != nil {
				_ = l.Unlock(ctx)
				closeHosts()
				return nil, e
			}
			return func(ctx context.Context) error { defer closeHosts(); return l.Unlock(ctx) }, nil
		}
		lock, err := a.acquireLock(ctx, h, deploy.LockInfo{Command: command})
		if err != nil {
			return nil, err
		}
		if err = beginOperation(ctx); err != nil {
			_ = lock.Unlock(context.WithoutCancel(ctx))
			return nil, err
		}
		return lock.Unlock, nil
	}
}

// serverVersion reads the current Release version on the Server for Hooks.
func (a *app) serverVersion(ctx context.Context, h remote.Host) string {
	b, err := h.ReadFile(ctx, path.Join(release.AppDir(a.cfg.App, a.destName), "current", "release.json"), false)
	if err != nil {
		return ""
	}
	var r release.Release
	if json.Unmarshal(b, &r) != nil {
		return ""
	}
	auditNoteVersion(ctx, r.Version)
	return r.Version
}

func backupCmd(g *globals) *cobra.Command {
	c := &cobra.Command{
		Use:   "backup",
		Short: "Take, list and restore Backups of Stateful Services",
		Long: `Backups copy the volumes and dumps declared in x-yoho.backup to a Backup
Target defined in the Yoho file (backups.targets / backups.jobs).`,
	}
	run, restore, drill := backupRunCmd(g), backupRestoreCmd(g), backupDrillCmd(g)
	for _, s := range []*cobra.Command{run, restore, drill} {
		addLockWaitFlag(s)
	}
	c.AddCommand(run, backupListCmd(g), backupPullCmd(g), restore, backupCheckCmd(g), drill)
	return c
}

func backupRunCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "run [JOB]",
		Short: "Take a Backup now (default: the Destination's only Backup job)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			a, err := g.loadForJob(cmd, name)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			u := a.ui
			start := time.Now()
			defer func() {
				if err != nil {
					u.Finished(err, "")
				}
			}()
			if sel, serr := a.selectBackupJob(name); serr == nil {
				u.Title("Backing up %s (%s) to %s", a.cfg.App, a.destName, sel.targetName)
			}
			j, err := a.prepareBackup(ctx, name, true)
			if err != nil {
				return err
			}
			hosts, closeHosts, err := a.connect(ctx)
			if err != nil {
				return err
			}
			defer closeHosts()
			h, ownerErr := a.backupOwner(hosts, j)
			if ownerErr != nil {
				return ownerErr
			}
			if len(hosts) > 1 && a.dest.Roles == nil {
				u.Info("Backup runs only on %s (the first Server of %s)", h.Name, a.destName)
			}
			// A half-finished rotation means the database may already use a
			// value generated/KEY does not hold: the Backup's copy of it would
			// not match the data. Warn; the Backup itself is still useful.
			if keys, err := deploy.PendingRotations(ctx, h.Host, a.cfg.App, a.destName); err == nil && len(keys) > 0 {
				u.Warn("%s", deploy.PendingRotationWarning(keys))
			}
			hook := a.hookFunc(a.serverVersion(ctx, h.Host), "backup", hosts)
			hookEnv := map[string]string{"YOHO_SUBCOMMAND": "run", "YOHO_BACKUP_JOB": j.name, "YOHO_BACKUP_TARGET": j.targetName}
			if err = hook(ctx, "pre-backup", hookEnv); err != nil {
				return err
			}
			step := u.Step(h.Name, "Back up %s", strings.Join(sortedKeys(j.services), ", "))
			out, flush := j.redact(step.Output())
			var left backup.Leftovers
			res, err := backup.Run(ctx, backup.RunOptions{
				App: a.cfg.App, Destination: a.destName, Project: a.project(),
				Services: j.services, Target: j.target, Password: j.password, TargetEnv: j.env, RcloneConfig: j.rcloneConf,
				TargetName: j.targetName,
				Host:       h.Host, Out: out, Lock: a.backupLock(h.Host, "backup"), YohoVersion: Version,
				Runtime:   a.dest.Runtime,
				Leftovers: func(l backup.Leftovers) { left = l },
			})
			flush()
			if err != nil {
				step.Fail(err, backupHint(err))
				warnLeftovers(u, a.destName, left)
				return &silentError{err}
			}
			step.Done(fmt.Sprintf("%s · %s · %s", res.ID, humanBytes(res.Size), res.Method))
			warnLeftovers(u, a.destName, left)
			hookEnv["YOHO_BACKUP_ID"] = res.ID
			if err = hook(ctx, "post-backup", hookEnv); err != nil {
				return err
			}
			u.Finished(nil, fmt.Sprintf("Backup %s of %s (%s) stored in %s in %s", res.ID, a.cfg.App, a.destName, j.targetName, time.Since(start).Round(100*time.Millisecond)))
			return nil
		},
	}
}

func backupHint(err error) string {
	var le *deploy.LockedError
	switch {
	case errors.As(err, &le):
		return "wait for the running deploy or Backup to finish"
	case unsafePathHint(err) != "":
		return unsafePathHint(err)
	case strings.Contains(err.Error(), "no running container"):
		return "deploy the App first (`yoho deploy`), then check `yoho app ps`"
	case strings.Contains(err.Error(), "restic"):
		return "check the repository string, password_secret and env_secrets of the Backup Target; rerun with -v"
	}
	return "rerun with -v to see the remote output"
}

func backupListCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "list [JOB]",
		Short: "List stored Backups, newest first",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			a, err := g.loadForJob(cmd, name)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			j, err := a.prepareBackup(ctx, name, a.dest.Roles != nil)
			if err != nil {
				return err
			}
			hosts, closeHosts, err := a.connect(ctx)
			if err != nil {
				return err
			}
			defer closeHosts()
			h, ownerErr := a.backupOwner(hosts, j)
			if ownerErr != nil {
				return ownerErr
			}
			step := a.ui.Step(h.Name, "List Backups in %s", j.targetName)
			entries, err := backup.List(ctx, backup.ListOptions{
				App: a.cfg.App, Destination: a.destName, Project: a.project(),
				Target: j.target, Password: j.password, TargetEnv: j.env, RcloneConfig: j.rcloneConf, Host: h.Host,
			})
			if err != nil {
				step.Fail(err, backupHint(err))
				return &silentError{err}
			}
			step.Done(plural(len(entries), "Backup", "Backups"))
			rows := make([][]string, 0, len(entries))
			for _, e := range entries {
				rows = append(rows, []string{e.ID, e.Time.Local().Format("2006-01-02 15:04:05"), humanBytes(e.Size)})
			}
			if len(rows) == 0 {
				a.ui.Info("no Backups yet; take one with `%s`", strings.TrimSpace("yoho backup run "+name))
				return nil
			}
			a.ui.Table([]string{"ID", "CREATED", "SIZE"}, rows)
			return nil
		},
	}
}

// pullRoot resolves the local mirror directory: --to, $YOHO_BACKUP_PULL_DIR,
// then ~/yoho-backups.
func pullRoot(flag string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	if v := os.Getenv("YOHO_BACKUP_PULL_DIR"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("no home directory for the default --to: %w", err)
	}
	return path.Join(home, "yoho-backups"), nil
}

// reportPull emits one backup_pull event per archive and a summary event.
func reportPull(u *ui.UI, results []backup.PulledArchive) (copied, skipped, conflicts, failed int, bytes int64) {
	for _, r := range results {
		switch r.Status {
		case backup.PullCopied:
			copied++
			bytes += r.Size
		case backup.PullSkipped:
			skipped++
		case backup.PullConflict:
			conflicts++
		default:
			failed++
		}
		f := map[string]any{"id": r.ID, "server": r.Server, "status": r.Status, "size": r.Size, "sha256": r.SHA256, "path": r.Path}
		if r.Error != "" {
			f["error"] = r.Error
		}
		u.Event("backup_pull", fmt.Sprintf("%s %s (%s)", r.Status, r.Path, humanBytes(r.Size)), f)
	}
	return
}

func backupPullCmd(g *globals) *cobra.Command {
	var to string
	var limit int
	c := &cobra.Command{
		Use:   "pull [JOB]",
		Short: "Copy new archives of an archive Backup Target to a local directory",
		Long: `Mirror the archives of an archive Backup Target from the Destination's
Servers to a local directory: Dir/<app>/<destination>[/<server>]/. It reads
over plain SSH (no rsync on the Server), writes to a .part file, verifies size
and SHA-256 against the Server's copy, and renames it into place. It never
deletes anything and skips archives already present. Encrypted archives are
copied as they are; no password is read. restic repositories and rclone
remotes are not files on the Server and are refused.

--to defaults to $YOHO_BACKUP_PULL_DIR, then ~/yoho-backups.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			if limit < 0 {
				return errors.New("--limit cannot be negative")
			}
			a, err := g.loadForJob(cmd, name)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			u := a.ui
			defer func() {
				if err != nil {
					u.Finished(err, "")
				}
			}()
			j, err := a.selectBackupJob(name)
			if err != nil {
				return err
			}
			if perr := backup.CheckPullable(j.target); perr != nil {
				u.Error(perr, "backup pull mirrors archive targets whose repository is a directory on the Server")
				return &silentError{perr}
			}
			root, err := pullRoot(to)
			if err != nil {
				return err
			}
			u.Title("Pulling Backups of %s (%s) from %s to %s", a.cfg.App, a.destName, j.targetName, root)
			hosts, closeHosts, err := a.connect(ctx)
			if err != nil {
				return err
			}
			defer closeHosts()
			var all []backup.PulledArchive
			var errs []error
			for _, h := range hosts {
				step := u.Step(h.Name, "Pull Backups from %s", j.targetName)
				res, perr := backup.Pull(ctx, backup.PullOptions{
					App: a.cfg.App, Destination: a.destName, Project: a.project(),
					Target: j.target, Host: h.Host, Server: h.Name, Dir: root,
					ServerSubdir: len(hosts) > 1, Limit: limit,
				})
				all = append(all, res...)
				if perr != nil {
					step.Fail(perr, "rerun `yoho backup pull` (finished archives are skipped); see `yoho backup list`")
					errs = append(errs, perr)
					continue
				}
				step.Done(plural(len(res), "archive", "archives"))
			}
			copied, skipped, conflicts, failed, n := reportPull(u, all)
			u.Event("summary", fmt.Sprintf("copied %d (%s), skipped %d, conflicts %d, failed %d", copied, humanBytes(n), skipped, conflicts, failed),
				map[string]any{"copied": copied, "skipped": skipped, "conflicts": conflicts, "failed": failed, "bytes": n, "dir": root})
			if len(errs) > 0 {
				return &silentError{errors.Join(errs...)}
			}
			u.Finished(nil, fmt.Sprintf("Pulled %s of %s (%s) to %s", plural(copied, "new archive", "new archives"), a.cfg.App, a.destName, root))
			return nil
		},
	}
	c.Flags().StringVar(&to, "to", "", "local directory (default $YOHO_BACKUP_PULL_DIR, else ~/yoho-backups)")
	c.Flags().IntVar(&limit, "limit", 0, "pull only the newest N archives (default all)")
	return c
}

func backupRestoreCmd(g *globals) *cobra.Command {
	var jobName, from string
	var yes, copyGenerated, cleanup, report bool
	c := &cobra.Command{
		Use:   "restore ID",
		Short: "Restore a Backup, replacing the Services' volume data",
		Long: `Restore interrupts this App's availability by stopping its deployed Services,
replaces selected volume contents, loads restore_dump and runs post_restore and
post-restore Hooks with consumers stopped. Only private restore targets start
before success. Previously stopped Services stay stopped on success.
Failure or interruption keeps Services stopped; data is not rolled back. Inspect
and repair the data before manually resuming. Current volume data is lost.
Use "latest" as ID for the newest Backup.

--from DESTINATION restores a Backup taken by another Destination of the same
App (for example production into staging, with -d staging or
YOHO_DESTINATION=staging). The Backup job and Backup Target are the source
Destination's, and so are the Target's secrets: password_secret, env_secrets
and rclone_config_secret are resolved as for the source Destination
(.yoho/secrets, .yoho/secrets.<source>, secrets.values). The Target must be
reachable from this Destination's Server. The source's generated secrets are not copied unless
--copy-generated-secrets is given. Another App's Backup is always refused.

A restore keeps prior-state.json (the Services that ran before it) in a
restore-* staging directory under the Destination's Backup directory until it
succeeds. Rerunning an interrupted or failed restore resumes the Services that
ran before the first attempt once it succeeds, then removes the old staging.
--cleanup (without ID) takes the Destination lock, so it refuses while a
restore, drill, deploy or Backup runs, and removes the restore staging
directories that Yoho can prove it created, including their prior-state.json,
plus stale run-* and check-* staging of an interrupted backup run or check.
Services that an interrupted restore stopped are not resumed afterwards.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if cleanup {
				if len(args) > 0 {
					return errors.New("--cleanup takes no Backup ID; run `yoho backup restore --cleanup` alone")
				}
				return nil
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			if cleanup {
				if from != "" || copyGenerated || yes || report {
					return errors.New("--cleanup cannot be combined with --from, --copy-generated-secrets, --yes or --report")
				}
				return restoreCleanup(cmd, g, jobName)
			}
			// The Destination to restore into must be named explicitly (-d
			// or $YOHO_DESTINATION), never a default: restore replaces data.
			if from != "" && g.destination == "" && os.Getenv("YOHO_DESTINATION") == "" {
				return errors.New("--from needs -d (or $YOHO_DESTINATION) to name the Destination to restore into")
			}
			if copyGenerated && from == "" {
				return errors.New("--copy-generated-secrets only applies with --from")
			}
			a, err := g.loadForJob(cmd, jobName)
			if err != nil {
				return err
			}
			source := a.destName
			if from != "" {
				if _, ok := a.cfg.Destinations[from]; !ok {
					return fmt.Errorf("--from: unknown Destination %q (have: %s)", from, strings.Join(sortedKeys(a.cfg.Destinations), ", "))
				}
				if from == a.destName {
					return errors.New("--from names the restore Destination itself; drop --from")
				}
				source = from
			}
			cross := source != a.destName
			ctx := cmd.Context()
			u := a.ui
			start := time.Now()
			defer func() {
				if err != nil {
					u.Finished(err, "")
				}
			}()
			if cross {
				u.Title("Restoring %s (%s) from a Backup of %s", a.cfg.App, a.destName, source)
			}
			j, err := a.prepareBackupFor(ctx, jobName, source, true)
			if err != nil {
				return err
			}
			hosts, closeHosts, err := a.connect(ctx)
			if err != nil {
				return err
			}
			defer closeHosts()
			h, ownerErr := a.backupOwner(hosts, j)
			if ownerErr != nil {
				return ownerErr
			}
			id := args[0]

			step := u.Step(h.Name, "Find Backup %s of %s in %s", id, source, j.targetName)
			entries, err := backup.List(ctx, backup.ListOptions{
				App: a.cfg.App, Destination: a.destName, Project: a.project(), From: source,
				Target: j.target, Password: j.password, TargetEnv: j.env, RcloneConfig: j.rcloneConf, Host: h.Host,
			})
			if err != nil {
				step.Fail(err, backupHint(err))
				return &silentError{err}
			}
			var found *backup.Entry
			for i, e := range entries {
				if e.ID == id || (id == "latest" && i == 0) {
					found = &entries[i]
					break
				}
			}
			if found == nil {
				err = fmt.Errorf("no Backup %q of %s in %s", id, source, j.targetName)
				hint := "see `yoho backup list`"
				if cross {
					hint = fmt.Sprintf("see `yoho backup list -d %s`; the Backup Target must be reachable from the Server of %s", source, a.destName)
				}
				step.Fail(err, hint)
				return &silentError{err}
			}
			step.Done(found.Time.Local().Format("2006-01-02 15:04:05"))

			if !yes {
				if err = confirmRestore(cmd, a, j, h.Host, h.Name, found, source, copyGenerated); err != nil {
					return err
				}
			}

			hook := a.hookFunc(a.serverVersion(ctx, h.Host), "backup", hosts)
			hookEnv := map[string]string{"YOHO_SUBCOMMAND": "restore", "YOHO_BACKUP_JOB": j.name, "YOHO_BACKUP_TARGET": j.targetName, "YOHO_BACKUP_ID": found.ID, "YOHO_BACKUP_FROM": source}
			if err = hook(ctx, "pre-restore", hookEnv); err != nil {
				return err
			}
			step = u.Step(h.Name, "Restore %s", found.ID)
			out, flush := j.redact(step.Output())
			var left backup.Leftovers
			res, err := backup.Restore(ctx, backup.RestoreOptions{
				App: a.cfg.App, Destination: a.destName, Project: a.project(), From: source, CopyGenerated: copyGenerated,
				Services: j.services, Target: j.target, Password: j.password, TargetEnv: j.env, RcloneConfig: j.rcloneConf,
				Host: h.Host, Out: out, Lock: a.backupLock(h.Host, "restore"), ID: found.ID, Confirm: true,
				Runtime: a.dest.Runtime, GeneratedOwners: j.generatedOwners,
				AfterRestore: func(ctx context.Context) error {
					// Runs under the restore's Destination lock.
					env := map[string]string{"YOHO_LOCK": hooks.LockHeld}
					for k, v := range hookEnv {
						env[k] = v
					}
					return hook(ctx, "post-restore", env)
				},
				Leftovers: func(l backup.Leftovers) { left = l },
			})
			flush()
			if err != nil {
				step.Fail(err, restoreHint(err))
				warnLeftovers(u, a.destName, left)
				return &silentError{err}
			}
			var detail []string
			if len(res.Volumes) > 0 {
				detail = append(detail, "volumes "+strings.Join(res.Volumes, ", "))
			}
			if len(res.Dumps) > 0 {
				detail = append(detail, "dumps "+strings.Join(res.Dumps, ", "))
			}
			step.Done(strings.Join(detail, " · "))
			// Restore staging this restore applied and removed is not a leftover.
			left.Staging = slices.DeleteFunc(left.Staging, func(d backup.StagingDir) bool { return slices.Contains(res.RemovedStaging, d.Path) })
			warnLeftovers(u, a.destName, left)
			if len(res.Revived) > 0 {
				u.Info("resumed %s, stopped by an interrupted restore (they ran before its first attempt)", strings.Join(res.Revived, ", "))
			}
			if len(res.StillStopped) > 0 {
				u.Warn("stopped by an interrupted restore and still stopped: %s (%s); start them with `yoho deploy -d %s`", plural(len(res.StillStopped), "Service", "Services"), strings.Join(res.StillStopped, ", "), a.destName)
			}
			u.Event("restore", "", map[string]any{
				"backup_id": found.ID, "from": source, "volumes": res.Volumes, "dumps": res.Dumps,
				"revived": res.Revived, "still_stopped": res.StillStopped, "removed_staging": res.RemovedStaging,
			})
			for _, s := range res.Skipped {
				u.Warn("Service %s is not in this Backup; left unchanged", s)
			}
			if len(res.DumpFiles) > 0 {
				u.Warn("dumps not loaded (no x-yoho.backup.restore_dump); they are on the Server: %s", strings.Join(res.DumpFiles, " "))
			}
			if len(res.GeneratedSkipped) > 0 {
				u.Warn("generated secrets %s of %s were not copied; %s keeps its own. If the restored volume data needs the source's values, rerun with --copy-generated-secrets", strings.Join(res.GeneratedSkipped, ", "), source, a.destName)
			}
			warnIfGeneratedChanged(u, res.GeneratedChanged)
			noteGeneratedKept(u, res.GeneratedKept)
			what := found.ID
			if cross {
				what = found.ID + " of " + source
			}
			if report {
				reportRecovery(u, found, time.Since(start))
			}
			u.Finished(nil, fmt.Sprintf("Restored %s (%s) from %s in %s", a.cfg.App, a.destName, what, time.Since(start).Round(100*time.Millisecond)))
			return nil
		},
	}
	c.Flags().StringVar(&jobName, "job", "", "Backup job whose Backup Target holds the Backup (default: the only one)")
	c.Flags().BoolVarP(&yes, "yes", "y", false, "Skip the confirmation prompt")
	c.Flags().StringVar(&from, "from", "", "restore a Backup taken by another Destination of this App (e.g. --from production -d staging)")
	c.Flags().BoolVar(&copyGenerated, "copy-generated-secrets", false, "with --from: also replace this Destination's generated secrets with the source's copies from the Backup")
	c.Flags().BoolVar(&report, "report", false, "Emit recovery point and restore timing; full recovery and Scheduled Jobs must be verified after apply")
	c.Flags().BoolVar(&cleanup, "cleanup", false, "remove leftover restore, backup run and check staging (and restore prior-state.json) of this Destination and exit")
	return c
}

// withPathHint appends the unsafe path hint, when err has one, to hint.
func withPathHint(err error, hint string) string {
	if ph := unsafePathHint(err); ph != "" {
		return hint + "; also: " + ph
	}
	return hint
}

func restoreHint(err error) string {
	var le *deploy.LockedError
	switch {
	case errors.As(err, &le):
		return "wait for the running deploy or Backup to finish"
	case strings.Contains(err.Error(), "isolation cleanup failed"):
		// Emergency recovery comes first; a path problem is appended.
		return withPathHint(err, "verify and manually stop this App's Services immediately; repair or rerun the restore before resuming (data was not rolled back)")
	case strings.Contains(err.Error(), "Services left stopped"):
		return withPathHint(err, "Services stay stopped: fix the cause and rerun the restore, which resumes the Services that ran before the first attempt once it succeeds; or inspect and repair the data and start them by hand from prior-state.json (`yoho deploy` starts every Service and does not roll back volume data)")
	case unsafePathHint(err) != "":
		return unsafePathHint(err)
	case strings.Contains(err.Error(), "restore isolation"):
		return "check deployed ownership and isolate the restore target's published ports, Proxy/Tunnel access and shared networks before retrying; no routes were removed"
	case strings.Contains(err.Error(), "deploy the App"):
		return "deploy the App first so its volumes exist, then restore"
	case strings.Contains(err.Error(), "restore dump"):
		return "add a healthcheck to the Service so Yoho waits for it, or load the dump by hand with `yoho app exec`"
	}
	return "rerun with -v to see the remote output"
}

// confirmRestore shows what a restore overwrites and asks on a TTY.
func confirmRestore(cmd *cobra.Command, a *app, j *backupJob, h remote.Host, server string, e *backup.Entry, source string, copyGenerated bool) error {
	if a.g.json || !stdinIsTTY() {
		return errors.New("restore replaces volume data; pass --yes to confirm non-interactively")
	}
	n := 0
	cross := source != a.destName
	showGenerated := backup.TargetEncrypts(j.target, j.password) && (!cross || copyGenerated)
	if cross {
		fmt.Fprintf(cmd.OutOrStdout(), "\nThis Backup was taken by Destination %s of %s.", source, a.cfg.App)
		if !copyGenerated {
			fmt.Fprintf(cmd.OutOrStdout(), " %s keeps its own generated secrets.", a.destName)
		}
		fmt.Fprintln(cmd.OutOrStdout())
	}
	if showGenerated {
		names, err := backup.ListGenerated(cmd.Context(), h, a.cfg.App, a.destName)
		if err != nil {
			return fmt.Errorf("list generated secrets: %w", err)
		}
		n = len(names)
	}
	w := cmd.OutOrStdout()
	writeRestoreSummary(w, a.cfg.App, a.destName, server, e, j.services, n, showGenerated)
	ans, err := promptLine(w, "Restore? [y/N] ")
	if err != nil {
		return err
	}
	if ans != "y" && ans != "yes" {
		return errors.New("restore cancelled")
	}
	return nil
}

// writeRestoreSummary prints the interactive restore checklist.
func writeRestoreSummary(w io.Writer, appName, dest, server string, e *backup.Entry, services map[string]config.ServiceBackup, generated int, showGenerated bool) {
	fmt.Fprintf(w, "\nRestore Backup %s (taken %s) into %s (%s) on %s.\nThis overwrites:\n",
		e.ID, e.Time.Local().Format("2006-01-02 15:04:05"), appName, dest, server)
	for _, svc := range sortedKeys(services) {
		sb := services[svc]
		for _, v := range sb.Volumes {
			fmt.Fprintf(w, "  - %s: volume %s (Service stopped during the restore)\n", svc, v)
		}
		if len(sb.Dump) > 0 {
			if len(sb.RestoreDump) > 0 {
				fmt.Fprintf(w, "  - %s: dump loaded with `%s`\n", svc, strings.Join(sb.RestoreDump, " "))
			} else {
				fmt.Fprintf(w, "  - %s: dump kept on the Server (no restore_dump)\n", svc)
			}
		}
	}
	if showGenerated {
		fmt.Fprintf(w, "  - generated secrets: %d\n", generated)
	}
	fmt.Fprintln(w, "Data written since the Backup is lost.")
	fmt.Fprintln(w, "This App's deployed Services (including Web/workers) stop during restore. Prior running state resumes only after success.")
	fmt.Fprintln(w, "Failure/interruption leaves the App stopped; no automatic data rollback. Inspect and repair data before manual recovery.")
}

// warnIfGeneratedChanged tells the operator that running Services still
// read the previous release's secrets/<generation> copies.
func warnIfGeneratedChanged(u *ui.UI, changed []string) {
	if len(changed) == 0 {
		return
	}
	u.Warn("generated secrets %s changed; run `yoho deploy` so Services use the restored values", strings.Join(changed, ", "))
}

// noteGeneratedKept names generated secrets left at their current value
// because their database was restored from a dump (no roles in it).
func noteGeneratedKept(u *ui.UI, kept []string) {
	if len(kept) == 0 {
		return
	}
	u.Info("kept the current value of generated secrets %s: their Services were restored from a dump, which has no database roles, so the database still uses the current password", strings.Join(kept, ", "))
}

func humanBytes(n int64) string {
	if n <= 0 {
		return "-"
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

func backupCheckCmd(g *globals) *cobra.Command {
	var id string
	var readData bool
	c := &cobra.Command{
		Use:   "check [JOB]",
		Short: "Read-only Backup integrity check (not a restore proof)",
		Long: `Check restic repository structure (optionally all data packs with --read-data),
 or the selected owned archive Backup (--id, default latest), its manifest and
 referenced files/volume archives in private staging. Never initializes a
 repository, changes App volumes, loads dumps, restores or prunes. Coordinate
 external writers to the Backup Target: only the Yoho Destination lock is held.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			if cmd.Flags().Changed("id") && id == "" {
				return errors.New("--id must name an archive Backup (or latest)")
			}
			if readData && cmd.Flags().Changed("id") {
				return errors.New("--id and --read-data cannot be combined")
			}
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			a, err := g.loadForJob(cmd, name)
			if err != nil {
				return err
			}
			defer func() {
				if err != nil {
					a.ui.Finished(err, "")
				}
			}()
			ctx := cmd.Context()
			j, err := a.prepareBackup(ctx, name, a.dest.Roles != nil)
			if err != nil {
				return err
			}
			if (j.target.Type == "" || j.target.Type == "restic") && id != "" {
				return errors.New("--id is only supported for archive targets")
			}
			if j.target.Type == "archive" && readData {
				return errors.New("--read-data is only supported for restic targets")
			}
			hosts, closeHosts, err := a.connect(ctx)
			if err != nil {
				return err
			}
			defer closeHosts()
			h, ownerErr := a.backupOwner(hosts, j)
			if ownerErr != nil {
				return ownerErr
			}
			step := a.ui.Step(h.Name, "Check Backup integrity in %s", j.targetName)
			res, err := backup.Check(ctx, backup.CheckOptions{
				ListOptions: backup.ListOptions{App: a.cfg.App, Destination: a.destName, Project: a.project(), Target: j.target, Password: j.password, TargetEnv: j.env, RcloneConfig: j.rcloneConf, Host: h.Host},
				ID:          id, ReadData: readData, Lock: a.backupLock(h.Host, "backup check"),
			})
			if err != nil {
				step.Fail(err, "check the existing Backup Target credentials and stored Backups; integrity checking is not a restore drill")
				return &silentError{err}
			}
			step.Done(res.Method + " · " + res.ID)
			a.ui.Table([]string{"METHOD", "BACKUP ID", "VERIFIED", "RESTORE PROVEN"}, [][]string{{res.Method, res.ID, res.Verified, "false"}})
			if res.RcloneConfig != "" {
				a.ui.Info("rclone config: %s", res.RcloneConfig)
			}
			a.ui.Finished(nil, "Backup integrity check passed; application restore has not been proven")
			return nil
		},
	}
	c.Flags().StringVar(&id, "id", "", "Archive Backup ID (default latest); not supported by restic repository checks")
	c.Flags().BoolVar(&readData, "read-data", false, "Restic only: read and verify all data packs, not just repository structure")
	return c
}
