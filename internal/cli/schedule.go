package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/backup"
	"github.com/yoho-build/yoho/internal/build"
	"github.com/yoho-build/yoho/internal/deploy"
	"github.com/yoho-build/yoho/internal/dist"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/schedule"
	"github.com/yoho-build/yoho/internal/secrets"
	"github.com/yoho-build/yoho/internal/ui"
)

func init() {
	extraCommands = append(extraCommands, scheduleCmd)
}

func scheduleCmd(g *globals) *cobra.Command {
	c := &cobra.Command{
		Use:   "schedule",
		Short: "Install Scheduled Jobs (Backups) as systemd timers on the Server",
		Long: `Scheduled Jobs run Backup jobs that have a schedule (systemd OnCalendar)
on the Server itself, without the operator's machine. Install uploads a
Linux yoho binary, the job spec and the Backup Target's secrets (0600 files
under <root>/apps/<app>/<destination>/scheduled/) and enables one timer per
job. Without sudo, user timers (systemctl --user) are used; they need
linger to run while logged out; "yoho setup" enables it (or run
sudo loginctl enable-linger <user>).`,
	}
	c.AddCommand(scheduleInstallCmd(g), scheduleStatusCmd(g), scheduleRemoveCmd(g), scheduleRunCmd(g))
	return c
}

// scheduleMode picks system units with sudo, user units otherwise.
func (a *app) scheduleMode() schedule.Mode {
	srv := a.cfg.Servers[a.dest.Servers[0]]
	m := schedule.Mode{Sudo: srv.Sudo, User: a.cfg.Setup.User}
	// The SSH user runs deploys and owns the Server root, so it runs jobs too.
	if user, _, _, err := remote.ParseTarget(srv.SSH); err == nil && user != "" && user != "root" {
		m.User = user
	}
	return m
}

func scheduleInstallCmd(g *globals) *cobra.Command {
	var binary string
	c := &cobra.Command{
		Use:   "install [JOB...]",
		Short: "Install timers for Backup jobs with a schedule (default: all of the Destination)",
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			a, err := g.load(cmd)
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
			names, err := a.scheduledJobNames(args)
			if err != nil {
				return err
			}
			u.Title("Installing Scheduled Jobs of %s (%s): %s", a.cfg.App, a.destName, strings.Join(names, ", "))
			var store *secrets.Store
			if len(a.cfg.Secrets.Nonempty) > 0 {
				for _, name := range names {
					target := a.cfg.Backups.Targets[a.cfg.Backups.Jobs[name].Target]
					if targetNeedsSecrets(target) {
						step := u.Step("", "Resolve Scheduled Job secrets")
						store, err = a.loadSecrets(ctx, step)
						if err != nil {
							step.Fail(err, secretsHint(err, "check the declared source keys in .yoho/secrets and secrets.values"))
							return &silentError{err}
						}
						step.Done()
						break
					}
				}
				if store == nil {
					// Credentialless jobs do not resolve local secrets, but invalid
					// generated-key contracts must still fail before opening SSH.
					step := u.Step("", "Check Scheduled Job compose contract")
					if _, err := a.compose(ctx); err != nil {
						step.Fail(err, "run `yoho config check`")
						return &silentError{err}
					}
					step.Done()
				}
			}
			hosts, closeHosts, err := a.connect(ctx)
			if err != nil {
				return err
			}
			defer closeHosts()
			if err := a.ensureAppDirs(ctx, hosts); err != nil {
				return err
			}
			if err := a.installJobs(ctx, hosts, names, binary, store); err != nil {
				return err
			}
			u.Finished(nil, fmt.Sprintf("Installed %d Scheduled Job(s); check them with `yoho schedule status`", len(names)))
			return nil
		},
	}
	c.Flags().StringVar(&binary, "binary", "", "yoho binary for the Server's OS/arch (default: this binary, a release download, or a cross-build from source)")
	return c
}

// installJobs uploads the yoho binary and installs timers for names.
// store supplies Backup Target secrets when non-nil; otherwise they are loaded.
// It prints steps and does not print a title or a finished line.
func (a *app) installJobs(ctx context.Context, hosts []plan.NamedHost, names []string, binaryFlag string, store *secrets.Store) error {
	if a.dest.Roles != nil {
		l, e := a.operationLocks(ctx, hosts, deploy.LockInfo{Command: "schedule install"}, false)
		if e != nil {
			return e
		}
		defer func() { _ = l.Unlock(context.WithoutCancel(ctx)) }()
		hosts = l.GuardHosts(hosts)

		for _, h := range hosts {
			b, e := a.rolesJobsApp(ctx, hosts, h)
			if e != nil {
				return e
			}
			var selected []string
			for _, n := range names {
				if _, ok := b.cfg.Backups.Jobs[n]; ok {
					selected = append(selected, n)
				}
			}
			b.rolesLocksHeld = true
			if e = b.installJobs(ctx, []plan.NamedHost{h}, selected, binaryFlag, store); e != nil {
				return e
			}
		}
		return nil
	}

	if len(names) == 0 {
		return nil
	}
	if len(hosts) == 0 {
		return errors.New("no Servers for Scheduled Jobs")
	}
	u := a.ui
	var jobs []schedule.Job
	// Jobs with Backup Target credentials record fingerprints keyed by
	// hmac.key, which is written under the deploy lock below.
	needKey := map[int]*backupJob{}
	// Jobs whose rclone config is seeded on the Server instead of stored as
	// a job secret: the Scheduled Job keeps the tokens rclone refreshes.
	var seeds []*backupJob
	var loaded bool
	for _, n := range names {
		jc, ok := a.cfg.Backups.Jobs[n]
		if !ok {
			return fmt.Errorf("no Backup job %q%s", n, jobList(a.cfg.Backups.Jobs))
		}
		j, jerr := a.newBackupJob(n, jc)
		if jerr == nil && !loaded {
			step := u.Step("", "Load compose")
			if jerr = a.resolveServices(ctx, j); jerr != nil {
				step.Fail(jerr, "run `yoho config check`")
				return &silentError{jerr}
			}
			step.Done()
			loaded = true
		} else if jerr == nil {
			jerr = a.resolveServices(ctx, j)
		}
		if jerr == nil && targetNeedsSecrets(j.target) {
			step := u.Step("", "Resolve secrets of %s", j.targetName)
			if store != nil {
				jerr = secretsFromStore(j, store)
			} else {
				jerr = a.resolveTargetSecrets(ctx, j)
			}
			if jerr != nil {
				step.Fail(jerr, secretsHint(jerr, "check .yoho/secrets and that op / bw / bws are signed in"))
				return &silentError{jerr}
			}
			step.Done()
		}
		if jerr != nil {
			return jerr
		}
		sec := map[string]string{}
		if k := j.target.PasswordSecret; k != "" {
			sec[k] = j.password
		}
		for k, v := range j.env {
			sec[k] = v
		}
		if len(sec) > 0 || j.rcloneConf != "" {
			needKey[len(jobs)] = j
		}
		if j.rcloneConf != "" {
			seeds = append(seeds, j)
		}
		jobs = append(jobs, schedule.Job{
			App: a.cfg.App, Destination: a.destName, Name: n, Project: a.project(),
			Services: j.services, TargetName: j.targetName, Target: j.target,
			Schedule: j.cfg.Schedule, Secrets: sec, Runtime: a.dest.Runtime,
			Retries: j.cfg.Retries, RetryDelaySec: j.cfg.RetryDelaySec,
		})
	}

	h := hosts[0]
	if len(hosts) > 1 {
		u.Info("Scheduled Jobs run only on %s (the first Server of %s)", h.Name, a.destName)
	}
	step := u.Step(h.Name, "Prepare yoho binary")
	platform, err := build.ServerPlatform(ctx, h.Host)
	var binary string
	var detail string
	if err == nil {
		sw := &sourceWriter{w: step.Output()}
		binary, err = linuxBinary(ctx, binaryFlag, platform, sw)
		if ferr := sw.flush(); err == nil && ferr != nil {
			err = ferr
		}
		detail = sw.detail
	}
	if err != nil {
		step.Fail(err, "pass --binary with a yoho binary built for the Server (e.g. `make dist`)")
		return &silentError{err}
	}
	if detail == "" {
		detail = platform
	}
	step.Done(detail)

	mode := a.scheduleMode()
	step = u.Step(h.Name, "Install timers (%s)", map[bool]string{true: "system units, sudo", false: "user units"}[mode.Sudo])
	// Every App directory write (hmac.key, scheduled/, credentials, the job
	// spec) happens under the deploy lock, which passes through the app_dir
	// gate, so a migration can never move the directory mid-install.
	lock, err := a.acquireLock(ctx, h.Host, deploy.LockInfo{Performer: performer(), Command: "schedule install"})
	if err != nil {
		step.Fail(err, appDirHint(err))
		return &silentError{err}
	}
	h.Host = lock.Guard(h.Host)
	defer func() {
		if uerr := lock.Unlock(ctx); uerr != nil {
			u.Warn("%v", uerr)
		}
	}()
	if err = beginOperation(ctx); err != nil {
		return err
	}
	if len(needKey) > 0 {
		// Created on first use so even a never-deployed Destination records
		// fingerprints; later plans compare against them.
		key, kerr := deploy.EnsureHMACKey(ctx, h.Host, release.AppDir(a.cfg.App, a.destName))
		if kerr != nil {
			kerr = fmt.Errorf("credential fingerprint key: %w", kerr)
			step.Fail(kerr, "check the App directory on the Server")
			return &silentError{kerr}
		}
		for i, j := range needKey {
			jobs[i].SecretFingerprints = targetFingerprints(key, j)
		}
	}
	for _, j := range seeds {
		seed := func() (bool, error) {
			return backup.SeedRcloneConfig(ctx, h.Host, a.cfg.App, a.destName, j.target, j.rcloneConf)
		}
		if mode.Sudo {
			user := mode.User
			if user == "" {
				user = "yoho"
			}
			seed = func() (bool, error) {
				return backup.SeedRcloneConfigAsUser(ctx, h.Host, a.cfg.App, a.destName, j.target, j.rcloneConf, user)
			}
		}
		if _, serr := seed(); serr != nil {
			step.Fail(serr, "check the Backup directory on the Server")
			return &silentError{serr}
		}
	}
	res, err := schedule.Install(ctx, h.Host, schedule.InstallOptions{
		Jobs: jobs, YohoBinaryLocalPath: binary, Mode: mode, Out: step.Output(),
	})
	if err != nil {
		step.Fail(err, hintFor(err, "check that systemd runs on the Server; without sudo the user needs a systemd user session (loginctl)"))
		return &silentError{err}
	}
	step.Done(strings.Join(res.Timers, ", "))
	for _, w := range res.Warnings {
		u.Warn("%s", w)
	}
	return nil
}

// secretsFromStore fills the Backup Target password and env from store.
func secretsFromStore(j *backupJob, store *secrets.Store) error {
	j.env = map[string]string{}
	j.store = store
	if !targetNeedsSecrets(j.target) {
		return nil
	}
	if store == nil {
		return fmt.Errorf("secret store is required for Backup Target %s", j.targetName)
	}
	get := func(k string) (string, error) {
		v, ok := store.Get(k)
		if !ok {
			return "", fmt.Errorf("secret %s for Backup Target %s is not defined in .yoho/secrets or secrets.values", k, j.targetName)
		}
		return v, nil
	}
	var err error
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

// scheduledJobNames returns the named jobs, or every job of the
// Destination with a schedule.
func (a *app) scheduledJobNames(args []string) ([]string, error) {
	jobs := a.cfg.Backups.Jobs
	if len(args) > 0 {
		for _, n := range args {
			j, ok := jobs[n]
			if !ok {
				return nil, fmt.Errorf("no Backup job %q%s", n, jobList(jobs))
			}
			if j.Destination != a.destName {
				return nil, fmt.Errorf("Backup job %s belongs to Destination %s\nhint: pass -d %s", n, j.Destination, j.Destination)
			}
			if j.Schedule == "" {
				return nil, fmt.Errorf("Backup job %s has no schedule\nhint: set backups.jobs.%s.schedule, e.g. \"*-*-* 03:00:00\"", n, n)
			}
		}
		return args, nil
	}
	var names []string
	for _, n := range sortedKeys(jobs) {
		if jobs[n].Destination == a.destName && jobs[n].Schedule != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no Backup job with a schedule for Destination %s\nhint: set backups.jobs.<name>.schedule, e.g. \"*-*-* 03:00:00\"", a.destName)
	}
	return names, nil
}

// linuxBinary returns a yoho binary for platform (linux/<arch>). Order:
// explicit --binary, the running binary when it matches, a release download
// when Version is not "dev", then a cross-build from source.
// It writes "yoho-binary-source <detail>" for the step detail.
func linuxBinary(ctx context.Context, explicit, platform string, out interface{ Write([]byte) (int, error) }) (string, error) {
	osName, arch, _ := strings.Cut(platform, "/")
	if osName != "linux" {
		return "", fmt.Errorf("Scheduled Jobs need a Linux Server, not %s", platform)
	}
	if explicit != "" {
		noteBinarySource(out, explicit)
		return explicit, nil
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == arch {
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		noteBinarySource(out, "this binary")
		return exe, nil
	}
	var dlErr error
	if Version != "" && Version != "dev" {
		fmt.Fprintf(out, "downloading release %s for %s\n", Version, platform)
		p, err := dist.Download(ctx, Version, platform, "")
		if err == nil {
			noteBinarySource(out, "release "+Version)
			return p, nil
		}
		dlErr = err
		fmt.Fprintf(out, "release download failed: %v\n", err)
		if errors.Is(err, dist.ErrProvenance) {
			fmt.Fprintf(out, "hint: releases before v0.1.5 have no signed provenance; pass --binary with a yoho binary you trust\n")
		}
	}
	src := yohoSourceDir()
	gobin, gerr := exec.LookPath("go")
	if src == "" || gerr != nil {
		hint := "pass --binary with a yoho binary built for the Server (e.g. `make dist`)"
		if dlErr != nil {
			return "", fmt.Errorf("no yoho binary for %s: %w\nhint: %s", platform, dlErr, hint)
		}
		return "", fmt.Errorf("this yoho is not built for %s\nhint: %s", platform, hint)
	}
	tmp := filepath.Join(os.TempDir(), fmt.Sprintf("yoho-%s-%s", osName, arch))
	if dlErr != nil {
		fmt.Fprintf(out, "cross-building %s from %s after release download failed\n", platform, src)
	} else {
		fmt.Fprintf(out, "cross-building %s from %s\n", platform, src)
	}
	c := exec.CommandContext(ctx, gobin, "build", "-trimpath", "-ldflags", "-s -w -X github.com/yoho-build/yoho/internal/cli.Version="+Version, "-o", tmp, "./cmd/yoho")
	c.Dir = src
	c.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	c.Stdout, c.Stderr = out, out
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("cross-build yoho for %s: %w", platform, err)
	}
	noteBinarySource(out, "cross-built from source")
	return tmp, nil
}

func noteBinarySource(out interface{ Write([]byte) (int, error) }, detail string) {
	if out == nil {
		return
	}
	fmt.Fprintf(out, "yoho-binary-source %s\n", detail)
}

// sourceWriter records a yoho-binary-source line and forwards the rest.
// go build writes stdout and stderr concurrently, so the buffer is locked.
type sourceWriter struct {
	mu     sync.Mutex
	w      interface{ Write([]byte) (int, error) }
	detail string
	buf    []byte
}

func (s *sourceWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf = append(s.buf, p...)
	for {
		i := bytes.IndexByte(s.buf, '\n')
		if i < 0 {
			break
		}
		line := string(s.buf[:i])
		s.buf = s.buf[i+1:]
		if err := s.emit(line); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (s *sourceWriter) flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) == 0 {
		return nil
	}
	line := string(s.buf)
	s.buf = nil
	return s.emit(line)
}

func (s *sourceWriter) emit(line string) error {
	const pfx = "yoho-binary-source "
	if rest, ok := strings.CutPrefix(line, pfx); ok {
		s.detail = rest
		return nil
	}
	if s.w == nil {
		return nil
	}
	_, err := s.w.Write([]byte(line + "\n"))
	return err
}

// yohoSourceDir finds the yoho module source: $YOHO_SOURCE, or the
// directory this file was compiled from (non -trimpath dev builds).
func yohoSourceDir() string {
	isModule := func(dir string) bool {
		b, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		return err == nil && strings.Contains(string(b), "module github.com/yoho-build/yoho\n")
	}
	if d := os.Getenv("YOHO_SOURCE"); d != "" && isModule(d) {
		return d
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		return ""
	}
	d := filepath.Dir(filepath.Dir(filepath.Dir(file))) // internal/cli/schedule.go -> module root
	if isModule(d) {
		return d
	}
	return ""
}

func scheduleStatusCmd(g *globals) *cobra.Command {
	var maxAge time.Duration
	c := &cobra.Command{
		Use:   "status",
		Short: "Show installed Scheduled Jobs, their timers and last runs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("max-age") && maxAge <= 0 {
				return errors.New("--max-age must be a positive duration (e.g. 48h)")
			}
			a, err := g.load(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			hosts, closeHosts, err := a.connect(ctx)
			if err != nil {
				return err
			}
			defer closeHosts()
			if a.dest.Roles != nil {
				var errs []error
				for _, h := range hosts {
					b := *a
					b.dest.Servers = []string{h.Name}
					sts, now, e := readScheduleStatus(ctx, h.Host, a.cfg.App, a.destName, b.scheduleMode(), maxAge)
					if e != nil {
						return e
					}
					a.ui.Info("Server %s", h.Name)
					if len(sts) > 0 {
						errs = append(errs, writeScheduleStatus(a.ui, sts, maxAge, now))
					}
				}
				return errors.Join(errs...)
			}
			step := a.ui.Step(hosts[0].Name, "Read Scheduled Jobs")
			sts, now, err := readScheduleStatus(ctx, hosts[0].Host, a.cfg.App, a.destName, a.scheduleMode(), maxAge)
			if err != nil {
				step.Fail(err, "rerun with -v")
				return &silentError{err}
			}
			step.Done(fmt.Sprintf("%d jobs", len(sts)))
			return writeScheduleStatus(a.ui, sts, maxAge, now)
		},
	}
	c.Flags().DurationVar(&maxAge, "max-age", 0, "Explicit last-success freshness check; fail for stale, never-success or future-success jobs (e.g. 48h; no schedule period inferred)")
	return c
}

// readScheduleStatus samples the Server clock after reading Server-written
// state, avoiding operator/Server clock skew and subsecond truncation. Normal
// informational status makes no clock query; explicit checks fail closed.
func readScheduleStatus(ctx context.Context, h remote.Host, app, dest string, mode schedule.Mode, maxAge time.Duration) ([]schedule.JobStatus, time.Time, error) {
	sts, err := schedule.Status(ctx, h, app, dest, mode)
	if err != nil {
		return nil, time.Time{}, err
	}
	if maxAge <= 0 {
		return sts, time.Time{}, nil
	}
	out, err := h.Output(ctx, remote.Cmd{Script: "set -eu\ndate -u +%s.%N\n"})
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("read Server clock for last-success check: %w", errors.Join(err, ctx.Err()))
	}
	now, err := parseScheduleServerClock(out)
	if err != nil {
		return nil, time.Time{}, err
	}
	return sts, now, nil
}

func parseScheduleServerClock(out string) (time.Time, error) {
	seconds, nanos, ok := strings.Cut(strings.TrimSpace(out), ".")
	if !ok || seconds == "" || len(nanos) != 9 {
		return time.Time{}, errors.New("last-success check: malformed Server clock; require GNU date seconds.nanoseconds")
	}
	for _, digit := range seconds + nanos {
		if digit < '0' || digit > '9' {
			return time.Time{}, errors.New("last-success check: malformed Server clock; require GNU date seconds.nanoseconds")
		}
	}
	sec, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("last-success check: invalid Server clock seconds: %w", err)
	}
	ns, err := strconv.ParseInt(nanos, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("last-success check: invalid Server clock nanoseconds: %w", err)
	}
	return time.Unix(sec, ns).UTC(), nil
}

func writeScheduleStatus(u *ui.UI, sts []schedule.JobStatus, maxAge time.Duration, now time.Time) error {
	if len(sts) == 0 {
		u.Info("no Scheduled Jobs installed; run `yoho schedule install`")
		if maxAge > 0 {
			return errors.New("last-success check: no Scheduled Jobs installed")
		}
		return nil
	}
	header := []string{"JOB", "SCHEDULE", "TIMER", "NEXT RUN", "LAST RUN", "LAST BACKUP", "RESULT"}
	if maxAge > 0 {
		header = append(header, "LAST SUCCESS", "SUCCESS HEALTH", "MAX AGE")
	}
	rows := make([][]string, 0, len(sts))
	unhealthy := 0
	for _, s := range sts {
		last, backupID := "-", s.State.BackupID
		if !s.State.LastRun.IsZero() {
			last = s.State.LastRun.Local().Format("2006-01-02 15:04:05")
			if s.State.Error != "" {
				last += " FAILED"
			} else {
				last += " ok"
			}
		}
		if backupID == "" {
			backupID = "-"
		}
		row := []string{s.Job, s.Schedule, s.TimerState, orDash(s.NextRun), last, backupID, orDash(s.ServiceResult)}
		if maxAge > 0 {
			health := schedule.SuccessHealth(s.State, now, maxAge)
			success := "-"
			if s.State.LastSuccess != nil && !s.State.LastSuccess.IsZero() {
				success = s.State.LastSuccess.UTC().Format(time.RFC3339Nano)
			}
			row = append(row, success, health, maxAge.String())
			if health != "healthy" {
				unhealthy++
			}
		}
		rows = append(rows, row)
	}
	u.Table(header, rows)
	for _, s := range sts {
		if s.State.Error != "" {
			u.Warn("%s: last run failed: %s", s.Job, s.State.Error)
		}
	}
	if unhealthy > 0 {
		return fmt.Errorf("last-success check: %d Scheduled Job(s) unhealthy (max age %s)", unhealthy, maxAge)
	}
	return nil
}

func orDash(s string) string {
	if s == "" || s == "n/a" {
		return "-"
	}
	return s
}

func scheduleRemoveCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "remove [JOB...]",
		Short: "Disable and delete Scheduled Jobs (default: all of the Destination)",
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := g.load(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			hosts, closeHosts, err := a.connect(ctx)
			if err != nil {
				return err
			}
			defer closeHosts()
			return a.removeJobs(ctx, hosts, args)
		},
	}
}

// removeJobs disables and deletes Scheduled Jobs. Empty names removes every
// job of the Destination. It prints a step and does not print a title.
func (a *app) removeJobs(ctx context.Context, hosts []plan.NamedHost, names []string) error {
	if a.dest.Roles != nil {
		if !a.rolesLocksHeld {
			l, e := a.operationLocks(ctx, hosts, deploy.LockInfo{Command: "schedule remove"}, false)
			if e != nil {
				return e
			}
			defer func() { _ = l.Unlock(context.WithoutCancel(ctx)) }()
			hosts = l.GuardHosts(hosts)
		}
		for _, h := range hosts {
			b := *a
			b.dest.Roles = nil
			b.dest.Servers = []string{h.Name}
			b.rolesLocksHeld = true
			if e := b.removeJobs(ctx, []plan.NamedHost{h}, names); e != nil {
				return e
			}
		}
		return nil
	}

	if len(hosts) == 0 {
		return errors.New("no Servers for Scheduled Jobs")
	}
	h := hosts[0]
	step := a.ui.Step(h.Name, "Remove Scheduled Jobs")
	if !a.rolesLocksHeld {
		lock, err := a.acquireLock(ctx, h.Host, deploy.LockInfo{Performer: performer(), Command: "schedule remove"})
		if err != nil {
			step.Fail(err, appDirHint(err))
			return &silentError{err}
		}
		h.Host = lock.Guard(h.Host)
		defer func() {
			if uerr := lock.Unlock(context.WithoutCancel(ctx)); uerr != nil {
				a.ui.Warn("%v", uerr)
			}
		}()
	}
	if err := beginOperation(ctx); err != nil {
		return err
	}
	removed, err := schedule.Remove(ctx, h.Host, schedule.RemoveOptions{
		App: a.cfg.App, Destination: a.destName, Jobs: names, Mode: a.scheduleMode(),
	})
	if err != nil {
		step.Fail(err, "rerun with -v")
		return &silentError{err}
	}
	if len(removed) == 0 {
		step.Skip("none installed")
		return nil
	}
	step.Done(strings.Join(removed, ", "))
	return nil
}

// scheduleRunCmd is what the systemd service executes on the Server.
func scheduleRunCmd(g *globals) *cobra.Command {
	var specPath string
	c := &cobra.Command{
		Use:    "run --job SPEC",
		Short:  "Run a Scheduled Job on this Server (used by the systemd unit)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if specPath == "" {
				return errors.New("--job is required")
			}
			b, err := os.ReadFile(specPath)
			if err != nil {
				return fmt.Errorf("read job spec: %w", err)
			}
			var s schedule.Spec
			if err := json.Unmarshal(b, &s); err != nil {
				return fmt.Errorf("parse job spec: %w", err)
			}
			h := &remote.Local{}
			host, _ := os.Hostname()
			lock := func(ctx context.Context) (func(context.Context) error, error) {
				lock, err := deploy.AcquireLock(ctx, h, s.App, s.Destination, deploy.LockInfo{
					Performer: "schedule@" + host, Command: "backup " + s.Job,
				})
				if err != nil {
					return nil, scheduledLockError(err)
				}
				return lock.Unlock, nil
			}
			start := time.Now()
			out := cmd.OutOrStdout()
			err = schedule.RunJob(cmd.Context(), specPath, schedule.RunJobOptions{
				Host: h, Out: out, Lock: lock, YohoVersion: Version,
			})
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Scheduled Job %s failed after %s: %v\n", s.Job, time.Since(start).Round(time.Second), err)
				return &silentError{err}
			}
			fmt.Fprintf(out, "Scheduled Job %s finished in %s\n", s.Job, time.Since(start).Round(time.Second))
			return nil
		},
	}
	c.Flags().StringVar(&specPath, "job", "", "Job spec path on this Server")
	return c
}

// scheduledLockError explains a Scheduled Backup refused by a lock taken
// with `yoho lock acquire`: it is skipped, not retried, until the lock is
// released.
func scheduledLockError(err error) error {
	var le *deploy.LockedError
	if errors.As(err, &le) && le.Manual() {
		return fmt.Errorf("skipped: the Destination is locked by hand (%w); this Scheduled Backup runs again at its next time after `yoho lock release`", err)
	}
	return err
}
