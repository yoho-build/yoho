package cli

import (
	"context"
	"fmt"
	"maps"
	"os/exec"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/audit"
	"github.com/yoho-build/yoho/internal/build"
	"github.com/yoho-build/yoho/internal/composefile"
	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/deploy"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/roles"
	"github.com/yoho-build/yoho/internal/safepath"
	"github.com/yoho-build/yoho/internal/schedule"
	"github.com/yoho-build/yoho/internal/setup"
	"github.com/yoho-build/yoho/internal/transport"
)

func init() {
	extraCommands = append(extraCommands, doctorCmd)
}

const (
	severityError   = "error"
	severityWarning = "warning"
	severityInfo    = "info"

	// drillStaleAge is how old a successful restore drill may be before doctor warns.
	drillStaleAge = 90 * 24 * time.Hour

	gib = 1024 * 1024 * 1024
	mib = 1024 * 1024
)

type doctorFinding struct {
	Check    string
	Severity string
	Subject  string
	Message  string
	Hint     string
}

type doctorOptions struct {
	validationErr error
	maxAge        time.Duration
	connect       func(ctx context.Context, a *app) ([]plan.NamedHost, func(), error)
	localExec     transport.Exec
	now           func() time.Time
	// connectBuilder dials the remote Builder. Nil uses defaultConnectBuilder.
	// On error nothing needs closing: the host and close func are ignored
	// (defaultConnectBuilder already closes). On success, runDoctor calls close.
	connectBuilder func(ctx context.Context, a *app) (remote.Host, func(), error)
	directProbe    func(ctx context.Context, src, dst remote.Host) error
}

func doctorCmd(g *globals) *cobra.Command {
	var maxAge string
	c := &cobra.Command{
		Use:   "doctor",
		Short: "Check whether a Destination is production-safe (read-only)",
		Long: `Run a read-only health check for a Destination across config, Backups,
restore drills, firewall, exposed ports, disk space, Proxy, pending secret
rotations, image transport and the Gate (a tailnet Gate's tailscaled, Gate
shell and OpenSSH refusal). When a Service builds, a platform that cannot
be chosen is an error, as it is for a deploy. When that build uses a remote
Builder, doctor connects to it (a failure is an error even if direct ship is
off, because the build itself needs it). With direct ship auto or on, it
then applies the same preconditions as a deploy and probes whether the
Builder can ssh to each Server. It never installs keys.

It never resolves secrets from a password manager and never changes the
Server, so it is safe to run from CI or a Scheduled Job.

Each finding has a severity (error, warning, or info) and a one-line fix
hint. With --json, findings are emitted as NDJSON "finding" events followed
by a final "doctor" summary event.

Exit codes: 0 no errors (warnings and info still exit 0), 1 one or more
error findings (or a load/connection failure).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var age time.Duration
			var err error
			if cmd.Flags().Changed("max-age") {
				age, err = time.ParseDuration(maxAge)
				if err != nil || age <= 0 {
					err = fmt.Errorf("--max-age must be a positive duration (e.g. 48h)")
				}
			}
			return runDoctor(cmd, g, doctorOptions{maxAge: age, validationErr: err})
		},
	}
	c.Flags().StringVar(&maxAge, "max-age", "", "Override the Backup freshness threshold for every Scheduled Job (e.g. 48h; default: derived from each job's schedule)")
	return c
}

func runDoctor(cmd *cobra.Command, g *globals, opts doctorOptions) error {
	a, err := g.load(cmd)
	if err != nil {
		u := g.ui(cmd)
		u.DoctorFinding("config", severityError, "", err.Error(), "check yoho.yml and pass -d <destination> if needed")
		u.DoctorSummary(false, 1, 0, 0, g.destination)
		return &exitError{1, &silentError{err}}
	}
	if opts.validationErr != nil {
		return emitDoctorResults(a, []doctorFinding{{Check: "config", Severity: severityError, Message: opts.validationErr.Error(), Hint: "pass --max-age with a positive duration (e.g. 48h)"}})
	}
	ctx := cmd.Context()
	if opts.now == nil {
		opts.now = time.Now
	}
	connectFn := opts.connect
	if connectFn == nil {
		connectFn = func(ctx context.Context, a *app) ([]plan.NamedHost, func(), error) {
			return a.connect(ctx)
		}
	}

	a.ui.Title("Doctor %s (%s)", a.cfg.App, a.destName)

	var findings []doctorFinding

	// 1. Offline config validity & Services with no Backup (Stateful Services first).
	r, cfgFindings := checkDoctorConfig(ctx, a)
	findings = append(findings, cfgFindings...)

	// Connect to the Destination's Servers for live checks.
	hosts, closeHosts, err := connectFn(ctx, a)
	if err != nil {
		findings = append(findings, doctorFinding{
			Check:    "connect",
			Severity: severityError,
			Subject:  a.destName,
			Message:  fmt.Sprintf("could not connect to Server(s): %v", err),
			Hint:     "verify SSH access and Docker on the Destination's Servers (`yoho setup`)",
		})
		return emitDoctorResults(a, findings)
	}
	defer closeHosts()

	needsProxy := appNeedsProxy(a, r)
	hasStateful := appHasStateful(r)
	pusshOK := transport.LocalPusshAvailable(ctx, opts.localExec)

	// 2. Backup freshness and last successful restore drill (first Server).
	if a.dest.Roles != nil {
		for _, h := range hosts {
			b, e := a.rolesJobsApp(ctx, hosts, h)
			if e != nil {
				findings = append(findings, doctorFinding{Check: "roles", Severity: severityError, Subject: h.Name, Message: e.Error(), Hint: "configure Backup jobs per owning Server"})
				continue
			}
			stateful := false
			if r != nil {
				for svc, ext := range r.Ext {
					stateful = stateful || ext.Stateful && slices.Contains(a.dest.ServiceServers(svc), h.Name)
				}
			}
			findings = append(findings, checkDoctorBackups(ctx, b, h, opts.maxAge, stateful, opts.now())...)
			findings = append(findings, checkDoctorPendingRotations(ctx, a, h)...)
		}
	} else if len(hosts) > 0 {
		h0 := hosts[0]
		findings = append(findings, checkDoctorBackups(ctx, a, h0, opts.maxAge, hasStateful, opts.now())...)
		findings = append(findings, checkDoctorPendingRotations(ctx, a, h0)...)
	}

	ship := directShip{probe: opts.directProbe}
	if ship.probe == nil {
		ship.probe = build.DirectProbe
	}
	hasBuild, cacheTo := buildCacheTo(r)
	platform, platformOK := "", false
	if hasBuild && len(hosts) > 0 {
		chosen, perr := deploymentPlatform(ctx, hosts, a.cfg.Builder.Platforms)
		if perr != nil {
			findings = append(findings, doctorFinding{
				Check:    "transport",
				Severity: severityError,
				Subject:  "builder",
				Message:  "cannot choose a build platform: " + perr.Error(),
				Hint:     "use one architecture per Destination, or fix builder.platforms",
			})
		} else {
			platform, platformOK = chosen, true
		}
	}
	// A remote Builder is where the image is built, even when direct ship is
	// off. Skip it only when no Service has a build section. A platform
	// failure still connects, but does not probe direct ship.
	if a.cfg.Builder.Location == "remote" && hasBuild && len(hosts) > 0 {
		closeBuilder, extra := doctorBuilderShip(ctx, a, platform, platformOK, cacheTo, opts, &ship)
		if closeBuilder != nil {
			defer closeBuilder()
		}
		findings = append(findings, extra...)
	}

	// 3–7. Per-Server checks: firewall & public ports, disk, Proxy, transport.
	for _, h := range hosts {
		if a.dest.Roles != nil {
			addresses := privateAddresses(hosts)
			rules, e := roles.FirewallRules(a.cfg.App, a.destName, h.Name, a.dest, addresses)
			if e == nil {
				e = roles.CheckFirewall(ctx, h.Host, rules)
			}
			if e == nil {
				e = roles.CheckBindings(ctx, h.Host, a.cfg.App, a.destName, h.Name, a.doctorBindingDest(ctx, h, &findings), addresses)
			}
			if e != nil {
				findings = append(findings, doctorFinding{Check: "roles", Severity: severityError, Subject: h.Name, Message: e.Error(), Hint: "run yoho apply to reconcile private port bindings and Docker firewall rules"})
			}
		}
		findings = append(findings, checkDoctorRootOwnership(ctx, a, h)...)
		findings = append(findings, checkDoctorFirewall(ctx, a, h)...)
		findings = append(findings, checkDoctorPublishedPorts(ctx, a, h)...)
		findings = append(findings, checkDoctorDisk(ctx, a, h)...)
		if r == nil {
			findings = append(findings, doctorFinding{Check: "proxy", Severity: severityWarning, Subject: h.Name, Message: "Proxy check skipped because compose config failed", Hint: "fix config and rerun `yoho doctor`"})
		} else {
			findings = append(findings, checkDoctorProxy(ctx, a, h, needsProxy && a.serverHasProxy(h.Name, r.Ext))...)
		}
		findings = append(findings, checkDoctorTransport(ctx, a, h, pusshOK, ship)...)
	}
	// 8. The Gate (scoped access), on the Server Members reach.
	if len(hosts) > 0 {
		findings = append(findings, checkDoctorGate(ctx, a, hosts[0])...)
	}

	return emitDoctorResults(a, findings)
}

func emitDoctorResults(a *app, findings []doctorFinding) error {
	var errCount, warnCount, infoCount int
	for _, f := range findings {
		switch f.Severity {
		case severityError:
			errCount++
		case severityWarning:
			warnCount++
		default:
			infoCount++
		}
		a.ui.DoctorFinding(f.Check, f.Severity, f.Subject, f.Message, f.Hint)
	}
	ok := errCount == 0
	a.ui.DoctorSummary(ok, errCount, warnCount, infoCount, a.destName)
	if !ok {
		return &exitError{1, &silentError{fmt.Errorf("doctor found %d error(s)", errCount)}}
	}
	return nil
}

// checkDoctorConfig validates compose and Yoho config offline and reports
// Services with no Backup (Stateful Services first).
func checkDoctorConfig(ctx context.Context, a *app) (*composefile.Result, []doctorFinding) {
	var out []doctorFinding
	r, err := a.compose(ctx)
	if err != nil {
		out = append(out, doctorFinding{
			Check:    "config",
			Severity: severityError,
			Message:  err.Error(),
			Hint:     "fix the compose file and run `yoho config check`",
		})
		return nil, out
	}
	keys, err := a.secretKeys(r)
	if err != nil {
		out = append(out, doctorFinding{
			Check:    "config",
			Severity: severityError,
			Message:  err.Error(),
			Hint:     "check .yoho/secrets and secrets.values, then run `yoho config check`",
		})
	}

	cmd := &cobra.Command{Use: "doctor"}
	cmd.SetContext(ctx)
	raw := a.offlineConfigFindings(cmd, r, keys)
	if len(a.cfg.Secrets.Nonempty) > 0 {
		raw = append(raw, composefile.Finding{Level: composefile.LevelWarning, Message: "secrets.nonempty not verified (--offline)"})
	}
	var backupFindings, otherFindings []doctorFinding
	for _, f := range raw {
		sev := severityWarning
		hint := "review the warning and run `yoho config check`"
		if f.Level == composefile.LevelError {
			sev = severityError
			hint = "fix the error and run `yoho config check`"
		}
		msg := f.Message
		if before, after, ok := strings.Cut(msg, ". Hint: "); ok {
			msg = before
			hint = after
		}
		checkName := "config"
		if strings.Contains(msg, "no Backup job on Destination") {
			checkName = "backup"
		}
		df := doctorFinding{
			Check:    checkName,
			Severity: sev,
			Subject:  f.Service,
			Message:  msg,
			Hint:     hint,
		}
		if checkName == "backup" {
			backupFindings = append(backupFindings, df)
		} else {
			otherFindings = append(otherFindings, df)
		}
	}

	// Non-Stateful Services with x-yoho.backup configured but no covering Backup
	// job on this Destination come after Stateful Services.
	for _, name := range r.Project.ServiceNames() {
		ext := r.Ext[name]
		if ext.Stateful || ext.Backup == nil {
			continue
		}
		if !serviceHasBackupJob(a.destName, name, true, a.cfg.Backups) {
			backupFindings = append(backupFindings, doctorFinding{
				Check:    "backup",
				Severity: severityWarning,
				Subject:  name,
				Message:  fmt.Sprintf("Service %s declares x-yoho.backup but no Backup job covers it on Destination %s", name, a.destName),
				Hint:     fmt.Sprintf("add a backups.jobs entry for Destination %s in %s, then run `yoho schedule install -d %s`", a.destName, path.Base(a.path), a.destName),
			})
		}
	}

	// Non-Stateful, non-proxied Services publishing ports on 0.0.0.0/:: in compose.
	// (Stateful Services' public ports are already warned by composefile.Check.)
	for _, name := range r.Project.ServiceNames() {
		ext := r.Ext[name]
		if ext.Stateful || ext.Proxy != nil {
			continue
		}
		svc, err := r.Project.GetService(name)
		if err != nil {
			continue
		}
		pub := composefile.PublicPorts(svc)
		exposure := "on 0.0.0.0/:: outside the Proxy (bypasses ufw)"
		hint := "bind private ports to 127.0.0.1, or route HTTP traffic through x-yoho.proxy"
		if a.dest.Runtime == "swarm" {
			pub = composefile.PublishedPorts(svc)
			exposure = "on every node and interface via the Swarm ingress mesh (bypasses ufw)"
			hint = "remove published ports and use the stack network, or route HTTP traffic through x-yoho.proxy"
		}
		if len(pub) > 0 {
			otherFindings = append(otherFindings, doctorFinding{
				Check:    "ports",
				Severity: severityWarning,
				Subject:  name,
				Message:  fmt.Sprintf("Service %s publishes port(s) %s %s", name, strings.Join(pub, ", "), exposure),
				Hint:     hint,
			})
		}
	}

	// Report errors/warnings from config first, then backup coverage (Stateful first).
	out = append(out, otherFindings...)
	out = append(out, backupFindings...)
	if len(out) == 0 {
		out = append(out, doctorFinding{
			Check:    "config",
			Severity: severityInfo,
			Message:  fmt.Sprintf("config valid (%d service(s), %d secret key(s), runtime %s)", len(r.Project.Services), len(keys), a.dest.Runtime),
		})
	}
	return r, out
}

func serviceHasBackupJob(destName, svc string, hasExtBackup bool, b config.BackupsConfig) bool {
	for _, j := range b.Jobs {
		if j.Destination != destName {
			continue
		}
		if (len(j.Services) == 0 && hasExtBackup) || slices.Contains(j.Services, svc) {
			return true
		}
	}
	return false
}

func appNeedsProxy(a *app, r *composefile.Result) bool {
	if a.proxyConfig().Tunnel != nil {
		return true
	}
	if r == nil {
		return false
	}
	for _, ext := range r.Ext {
		if ext.Proxy != nil {
			return true
		}
	}
	return false
}

func appHasStateful(r *composefile.Result) bool {
	if r == nil {
		return false
	}
	for _, ext := range r.Ext {
		if ext.Stateful {
			return true
		}
	}
	return false
}

// checkDoctorBackups checks Scheduled Job Backup freshness against each job's
// schedule (or maxAge override) and reports the date of the last successful
// restore drill from the audit log.
func checkDoctorBackups(ctx context.Context, a *app, h plan.NamedHost, maxAge time.Duration, hasStateful bool, now time.Time) []doctorFinding {
	var out []doctorFinding

	// Collect configured Backup jobs for this Destination.
	var destJobs, scheduledJobs []string
	for _, name := range sortedKeys(a.cfg.Backups.Jobs) {
		j := a.cfg.Backups.Jobs[name]
		if j.Destination != a.destName {
			continue
		}
		destJobs = append(destJobs, name)
		if j.Schedule != "" {
			scheduledJobs = append(scheduledJobs, name)
		} else {
			out = append(out, doctorFinding{
				Check:    "backup",
				Severity: severityWarning,
				Subject:  name,
				Message:  fmt.Sprintf("Backup job %s has no schedule; Backups run only by hand", name),
				Hint:     fmt.Sprintf("set backups.jobs.%s.schedule and run `yoho schedule install -d %s`", name, a.destName),
			})
		}
	}

	sts, err := schedule.Status(ctx, h.Host, a.cfg.App, a.destName, a.scheduleMode())
	if err != nil {
		out = append(out, doctorFinding{
			Check:    "backup",
			Severity: severityWarning,
			Subject:  h.Name,
			Message:  fmt.Sprintf("could not read Scheduled Jobs: %v", err),
			Hint:     fmt.Sprintf("run `yoho schedule status -d %s` to inspect timers", a.destName),
		})
	} else {
		installed := map[string]bool{}
		for _, s := range sts {
			installed[s.Job] = true
		}
		for _, name := range scheduledJobs {
			if !installed[name] {
				out = append(out, doctorFinding{
					Check:    "backup",
					Severity: severityError,
					Subject:  name,
					Message:  fmt.Sprintf("Backup job %s (%s) is not installed as a Scheduled Job on %s", name, a.cfg.Backups.Jobs[name].Schedule, h.Name),
					Hint:     fmt.Sprintf("run `yoho schedule install -d %s`", a.destName),
				})
			}
		}

		for _, s := range sts {
			if s.TimerState == "" {
				out = append(out, doctorFinding{Check: "backup", Severity: severityWarning, Subject: s.Job, Message: "timer state unreadable", Hint: fmt.Sprintf("inspect `yoho schedule status -d %s` and systemctl on the Server", a.destName)})
			} else if s.TimerState != "active" {
				out = append(out, doctorFinding{
					Check:    "backup",
					Severity: severityError,
					Subject:  s.Job,
					Message:  fmt.Sprintf("Scheduled Job %s timer is %s (not active)", s.Job, s.TimerState),
					Hint:     fmt.Sprintf("run `yoho schedule install -d %s` to re-enable the timer", a.destName),
				})
			}
		}

		if len(sts) > 0 {
			clockOut, cerr := h.Host.Output(ctx, remote.Cmd{Script: "set -eu\ndate -u +%s.%N\n"})
			var serverNow time.Time
			if cerr == nil {
				serverNow, cerr = parseScheduleServerClock(clockOut)
			}
			if cerr != nil {
				out = append(out, doctorFinding{
					Check:    "backup",
					Severity: severityError,
					Subject:  h.Name,
					Message:  fmt.Sprintf("could not read Server clock for Backup freshness check: %v", cerr),
					Hint:     "check GNU date on the Server and rerun `yoho schedule status --max-age 48h`",
				})
			} else {
				for _, s := range sts {
					window := maxAge
					if window <= 0 {
						var unavailable bool
						var ageErr error
						window, unavailable, ageErr = scheduleMaxAge(ctx, h.Host, s.Schedule)
						if ageErr != nil {
							out = append(out, doctorFinding{Check: "backup", Severity: severityError, Subject: s.Job, Message: ageErr.Error(), Hint: "check the schedule with systemd-analyze calendar on the Server, or pass --max-age"})
							continue
						}
						if unavailable {
							out = append(out, doctorFinding{Check: "backup", Severity: severityInfo, Subject: s.Job, Message: "systemd-analyze unavailable on Server; using conservative 8d Backup freshness threshold", Hint: "install systemd-analyze or pass --max-age"})
						}
					}
					health := schedule.SuccessHealth(s.State, serverNow, window)
					switch health {
					case "healthy":
						age := serverNow.Sub(*s.State.LastSuccess)
						id := s.State.BackupID
						if id != "" {
							id = " (" + id + ")"
						}
						out = append(out, doctorFinding{
							Check:    "backup",
							Severity: severityInfo,
							Subject:  s.Job,
							Message:  fmt.Sprintf("newest successful Backup%s is %s old (within %s for schedule %q)", id, formatAge(age), formatAge(window), s.Schedule),
						})
					case "stale":
						age := serverNow.Sub(*s.State.LastSuccess)
						out = append(out, doctorFinding{
							Check:    "backup",
							Severity: severityError,
							Subject:  s.Job,
							Message:  fmt.Sprintf("newest successful Backup is %s old, older than %s for schedule %q", formatAge(age), formatAge(window), s.Schedule),
							Hint:     fmt.Sprintf("inspect `yoho schedule status -d %s` and run `yoho backup run %s -d %s`", a.destName, s.Job, a.destName),
						})
					case "never-success":
						out = append(out, doctorFinding{
							Check:    "backup",
							Severity: severityError,
							Subject:  s.Job,
							Message:  fmt.Sprintf("Scheduled Job %s has no successful Backup yet (schedule %q)", s.Job, s.Schedule),
							Hint:     fmt.Sprintf("run `yoho backup run %s -d %s` and inspect `yoho schedule status -d %s`", s.Job, a.destName, a.destName),
						})
					case "future-success":
						out = append(out, doctorFinding{
							Check:    "backup",
							Severity: severityError,
							Subject:  s.Job,
							Message:  fmt.Sprintf("Scheduled Job %s last_success timestamp is in the future relative to the Server clock", s.Job),
							Hint:     "check NTP / Server clock and schedule-state.json",
						})
					}
					if s.State.Error != "" {
						out = append(out, doctorFinding{
							Check:    "backup",
							Severity: severityWarning,
							Subject:  s.Job,
							Message:  fmt.Sprintf("Scheduled Job %s last run failed: %s", s.Job, s.State.Error),
							Hint:     fmt.Sprintf("inspect `yoho schedule status -d %s` and rerun `yoho backup run %s -d %s`", a.destName, s.Job, a.destName),
						})
					}
				}
			}
		}
	}

	// Last successful restore drill from the audit log.
	if hasStateful || len(destJobs) > 0 || len(sts) > 0 {
		out = append(out, checkDoctorDrill(ctx, a, h, now))
	}
	return out
}

// rootCheckLabel names doctor's path refusals ("unsafe Yoho root path: ...").
const rootCheckLabel = "Yoho root"

// checkDoctorRootOwnership runs the safepath checks that Backups, audit logs
// and operation records run, on the same paths in the same role: yoho_path
// on the paths they create (missing components skipped, existing parents
// checked as ancestors, so a root-owned <root> symlink is accepted the same
// way) and yoho_private on the directories they require private. It reports
// the first refusal, telling owner problems from mode and link problems.
func checkDoctorRootOwnership(ctx context.Context, a *app, h plan.NamedHost) []doctorFinding {
	root := release.Root
	out, err := h.Host.Output(ctx, remote.Cmd{Script: rootOwnershipScript(a)})
	if err != nil {
		return nil
	}
	line := strings.TrimSpace(out)
	if !strings.HasPrefix(line, "mismatch\t") {
		return nil
	}
	parts := strings.Split(line, "\t")
	field := func(i int, def string) string {
		if len(parts) > i && parts[i] != "" {
			return parts[i]
		}
		return def
	}
	p := rootProblem{cur: field(1, "unknown"), owner: field(2, "unknown"), path: field(3, root), kind: field(4, "owner"), mode: field(5, "unknown"), realRoot: field(6, root)}
	return []doctorFinding{{
		Check:    "root",
		Severity: severityError,
		Subject:  h.Name,
		Message:  p.message(),
		Hint:     rootOwnershipHint(h.Name, h.Server.SSH, p, setupUserOf(a.cfg)),
	}}
}

// rootOwnershipScript prints at most one line:
// mismatch<TAB>ssh user<TAB>owner<TAB>path<TAB>kind<TAB>mode<TAB>physical root.
func rootOwnershipScript(a *app) string {
	root := release.Root
	var checks [][2]string
	if a.cfg.App != "" && a.destName != "" {
		appDir := release.AppDir(a.cfg.App, a.destName)
		backupDir := release.BackupDir(a.cfg.App, a.destName)
		checks = [][2]string{
			{"yoho_path", audit.Dir(a.cfg.App)},            // audit.Append: yoho_make
			{"yoho_path", path.Join(appDir, "operations")}, // operation records: yoho_make
			{"yoho_private", appDir},                       // Backups: safeCurrentFile
			{"yoho_path", backupDir},                       // Backup staging: yoho_make
			{"yoho_private", backupDir},                    // then yoho_private
		}
	} else {
		checks = [][2]string{{"yoho_path", path.Join(root, "audit")}, {"yoho_path", path.Join(root, "apps")}}
	}
	var b strings.Builder
	if a.cfg.App != "" && a.destName != "" {
		b.WriteString(safepath.AppLink(a.cfg.App, a.destName))
	}
	b.WriteString(safepath.Script(rootCheckLabel))
	// Each check runs in a subshell so a refusal (exit 1) is reported, not
	// fatal. yoho_private needs an existing directory; yoho_path does not.
	b.WriteString(`yoho_u=$(id -u)
yoho_report() {
 yoho_l=$(ls -ld "$1" 2>/dev/null || true)
 printf 'mismatch\t%s\t%s\t%s\t%s\t%s\t%s\n' "$(id -un 2>/dev/null || echo "$yoho_u")" "$(printf '%s' "$yoho_l" | awk '{print $3}')" "$1" "$2" "$(printf '%s' "$yoho_l" | awk '{print $1}')" "$(cd -P "$yoho_root" 2>/dev/null && pwd -P || echo "$yoho_root")"
 exit 0
}
# yoho_kind PATH PRIVATE prints the owner/mode problem of an existing path.
yoho_kind() {
 if [ "$2" = 1 ]; then
  [ -n "$(find "$1" -prune -user "$yoho_u" -print 2>/dev/null)" ] || { echo owner-private; return; }
  [ -z "$(find "$1" -prune \( -perm -0040 -o -perm -0020 -o -perm -0010 -o -perm -0004 -o -perm -0002 -o -perm -0001 \) -print 2>/dev/null)" ] || { echo mode-private; return; }
 else
  [ -n "$(find "$1" -prune \( -user 0 -o -user "$yoho_u" \) -print 2>/dev/null)" ] || { echo owner; return; }
  [ -z "$(find "$1" -prune \( -perm -0020 -o -perm -0002 \) -print 2>/dev/null)" ] || { echo mode; return; }
 fi
 echo ok
}
yoho_check() {
 # A directory the SSH user cannot search hides everything below it.
 yoho_d=$2
 while [ -n "$yoho_d" ]; do
  if [ -d "$yoho_d" ] && [ ! -x "$yoho_d" ]; then yoho_report "$yoho_d" inaccessible; fi
  yoho_d=${yoho_d%/*}
 done
 if [ "$1" = yoho_private ] && [ ! -e "$2" ] && [ ! -L "$2" ]; then return 0; fi
 if yoho_e=$( ("$1" "$2") 2>&1 ); then return 0; fi
 # The first refusal is the deepest: a link's physical target before the link.
 yoho_b=$(printf '%s\n' "$yoho_e" | sed -n 's/^unsafe ` + rootCheckLabel + ` path: //p' | head -n 1)
 [ -n "$yoho_b" ] || yoho_b=$2
 yoho_p=0; if [ "$1" = yoho_private ] && [ "$yoho_b" = "$2" ]; then yoho_p=1; fi
 if [ -L "$yoho_b" ] && [ -n "${yoho_applink:-}" ] && [ "$yoho_b" = "$yoho_applink" ]; then
  # The canonical App link stays owned by the deploy user; its target is
  # usually the real problem.
  if [ -z "$(find "$yoho_b" -prune -user "$yoho_u" -print 2>/dev/null)" ]; then yoho_report "$yoho_b" applink-owner; fi
  yoho_t=$(readlink "$yoho_b" 2>/dev/null || true)
  if [ -n "$yoho_t" ] && [ -d "$yoho_t" ] && [ ! -L "$yoho_t" ]; then
   yoho_k=$(yoho_kind "$yoho_t" "$yoho_p")
   [ "$yoho_k" = ok ] || yoho_report "$yoho_t" "$yoho_k"
  fi
  yoho_report "$yoho_b" applink
 fi
 if [ -L "$yoho_b" ]; then yoho_report "$yoho_b" link; fi
 yoho_k=$(yoho_kind "$yoho_b" "$yoho_p")
 [ "$yoho_k" != ok ] || yoho_k=other
 yoho_report "$yoho_b" "$yoho_k"
}
`)
	b.WriteString("yoho_root=" + remote.Quote(root) + "\n")
	for _, c := range checks {
		b.WriteString("yoho_check " + c[0] + " " + remote.Quote(c[1]) + "\n")
	}
	return b.String()
}

// rootProblem is one refused Yoho path: kind is owner, owner-private (must
// be the SSH user), mode, mode-private (must be 0700) or link.
// realRoot is <root> with symlinks resolved: chown -R targets it, never a link.
type rootProblem struct{ cur, owner, path, kind, mode, realRoot string }

func (p rootProblem) message() string {
	const who = "Backups, audit logs, and operation records refuse it"
	switch p.kind {
	case "inaccessible":
		return fmt.Sprintf("%s (%s, owner %s) is not accessible by SSH user %s, so nothing below it can be checked or used; %s", p.path, p.mode, p.owner, p.cur, who)
	case "applink-owner":
		return fmt.Sprintf("the App directory link %s is owned by %s, but it must be owned by the SSH user %s; %s", p.path, p.owner, p.cur, who)
	case "applink":
		return fmt.Sprintf("the App directory link %s does not point at a trusted app_dir with a matching .yoho-app.json marker; %s", p.path, who)
	case "link":
		return fmt.Sprintf("%s is a symlink (owner %s) Yoho does not trust for SSH user %s: only root-owned links are followed above Yoho paths; %s", p.path, p.owner, p.cur, who)
	case "mode":
		return fmt.Sprintf("%s is group- or other-writable (%s); %s", p.path, p.mode, who)
	case "mode-private":
		return fmt.Sprintf("%s must be private (0700) but is %s; %s", p.path, p.mode, who)
	case "owner-private":
		return fmt.Sprintf("%s is owned by %s, but SSH connects as %s and this directory must be owned by the SSH user; %s", p.path, p.owner, p.cur, who)
	case "other":
		return fmt.Sprintf("%s (%s, owner %s) fails the path check for SSH user %s; %s", p.path, p.mode, p.owner, p.cur, who)
	default:
		return fmt.Sprintf("%s is owned by %s, but SSH connects as %s (must be root or the SSH user); %s", p.path, p.owner, p.cur, who)
	}
}

// setupUserOf is setup.user with its default.
func setupUserOf(cfg *config.Config) string {
	if cfg == nil || cfg.Setup.User == "" {
		return "yoho"
	}
	return cfg.Setup.User
}

// rootOwnershipHint never suggests handing a path to a user other than
// setup.user: Scheduled Jobs run as setup.user, so a tree chowned to root
// (because SSH connected as root) breaks them and deploys as setup.user.
// Mode problems get chmod, link problems no chown -R through the link, and
// paths outside <root> no recursive fix at all.
func rootOwnershipHint(server, sshTarget string, p rootProblem, setupUser string) string {
	root := release.Root
	target := func(user string) string {
		if _, host, port, err := remote.ParseTarget(sshTarget); err == nil && host != "" {
			return suggestSSHTarget(user, host, port)
		}
		return user + "@<host>"
	}
	// Connecting as the wrong user explains owner, link and access problems:
	// that is the answer, before any chown advice (never chown the deploy
	// user's directories to the user SSH happens to connect as).
	if p.cur != setupUser && p.kind != "mode" && p.kind != "mode-private" {
		return fmt.Sprintf("connect as setup.user: set servers.%s.ssh to %s, then run `yoho doctor` again. Do not chown Yoho directories to %s: Scheduled Jobs and deploys run as %s", server, target(setupUser), p.cur, setupUser)
	}
	inRoot := p.path == root || strings.HasPrefix(p.path, root+"/")
	realRoot := p.realRoot
	if realRoot == "" {
		realRoot = root
	}
	switch p.kind {
	case "mode":
		return fmt.Sprintf("run `sudo chmod go-w %s`", p.path)
	case "mode-private":
		return fmt.Sprintf("run `sudo chmod 0700 %s`", p.path)
	case "inaccessible":
		if inRoot {
			return fmt.Sprintf("run `sudo chown -R %s %s` (or re-run `yoho setup`)", setupUser, realRoot)
		}
		return fmt.Sprintf("let %s search %s (for example `sudo chmod o+x %s`)", setupUser, p.path, p.path)
	case "applink-owner":
		return fmt.Sprintf("the link must stay owned by setup.user: run `sudo chown -h %s %s`; never chown it to root", setupUser, p.path)
	case "applink":
		return fmt.Sprintf("re-run `yoho apply` to repair the app_dir link and its .yoho-app.json marker; keep %s owned by %s, never root", p.path, setupUser)
	case "link":
		return fmt.Sprintf("make %s a root-owned link (`sudo chown -h root %s`) whose target passes the same checks, or replace it with the real directory; never change ownership recursively through the link", p.path, p.path)
	case "other":
		return fmt.Sprintf("check %s: it must be a real directory owned by root or %s and not group- or other-writable", p.path, setupUser)
	}
	if !inRoot {
		return fmt.Sprintf("%s is outside %s: make it owned by root or %s (not group- or other-writable)", p.path, root, setupUser)
	}
	return fmt.Sprintf("%s is owned by %s, not setup.user %s: run `sudo chown -R %s %s` (or re-run `yoho setup`)", p.path, p.owner, setupUser, setupUser, realRoot)
}

func checkDoctorDrill(ctx context.Context, a *app, h plan.NamedHost, now time.Time) doctorFinding {
	authority, done, err := a.authority(ctx, h)
	if err != nil {
		return doctorFinding{Check: "drill", Severity: severityWarning, Subject: h.Name, Message: err.Error()}
	}
	defer done()
	entries, err := audit.ReadCommand(ctx, authority, a.cfg.App, a.destName, "backup drill")
	if err != nil {
		hint := fmt.Sprintf("run `yoho backup drill -d %s` to prove Backups restore", a.destName)
		if uh := unsafePathHint(err); uh != "" {
			hint = uh
		}
		return doctorFinding{
			Check:    "drill",
			Severity: severityWarning,
			Subject:  h.Name,
			Message:  fmt.Sprintf("could not read audit log for last restore drill: %v", err),
			Hint:     hint,
		}
	}
	var last time.Time
	for _, r := range audit.Pair(entries) {
		first := r.First()
		if dest, ok := a.cfg.Destinations[a.destName]; ok && dest.Roles != nil {
			job := ""
			if args, ok := first.Args["args"].([]any); ok && len(args) > 0 {
				job, _ = args[0].(string)
			}
			if job != "" {
				if _, ok := a.cfg.Backups.Jobs[job]; !ok {
					continue
				}
			} else if len(a.cfg.Backups.Jobs) == 0 {
				continue
			}
		}
		if first.Command != "backup drill" || r.Finished == nil {
			continue
		}
		if cleanup, _ := first.Args["cleanup"].(bool); cleanup {
			continue
		}
		if r.Finished.Exit == nil || *r.Finished.Exit != 0 {
			continue
		}
		if r.Finished.Time.After(last) {
			last = r.Finished.Time
		}
	}
	if last.IsZero() {
		return doctorFinding{
			Check:    "drill",
			Severity: severityWarning,
			Subject:  a.destName,
			Message:  "no successful restore drill recorded",
			Hint:     fmt.Sprintf("run `yoho backup drill -d %s` to prove Backups restore", a.destName),
		}
	}
	age := now.Sub(last)
	if age < 0 {
		age = 0
	}
	date := last.UTC().Format("2006-01-02")
	if age > drillStaleAge {
		return doctorFinding{
			Check:    "drill",
			Severity: severityWarning,
			Subject:  a.destName,
			Message:  fmt.Sprintf("last successful restore drill was on %s (%s ago)", date, formatAge(age)),
			Hint:     fmt.Sprintf("run `yoho backup drill -d %s` to verify Backups still restore", a.destName),
		}
	}
	return doctorFinding{
		Check:    "drill",
		Severity: severityInfo,
		Subject:  a.destName,
		Message:  fmt.Sprintf("last successful restore drill: %s (%s ago)", date, formatAge(age)),
	}
}

// scheduleMaxAge asks the Server's systemd to interpret its own calendar syntax.
// Only a missing systemd-analyze permits the conservative fallback.
func scheduleMaxAge(ctx context.Context, h remote.Host, onCalendar string) (time.Duration, bool, error) {
	out, err := h.Output(ctx, remote.Cmd{Script: "set -eu\nLC_ALL=C; export LC_ALL\nif ! command -v systemd-analyze >/dev/null 2>&1; then echo yoho-systemd-analyze-unavailable; exit 0; fi\nsystemd-analyze calendar --iterations=2 " + remote.Quote(onCalendar) + "\n"})
	if err != nil {
		return 0, false, fmt.Errorf("could not evaluate Backup schedule %q: %w", onCalendar, err)
	}
	if strings.TrimSpace(out) == "yoho-systemd-analyze-unavailable" {
		return 8 * 24 * time.Hour, true, nil
	}
	var elapses []time.Time
	for _, line := range strings.Split(out, "\n") {
		label, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if ok && label == "(in UTC)" && len(elapses) > 0 {
			t, err := time.Parse("Mon 2006-01-02 15:04:05 MST", strings.TrimSpace(value))
			if err != nil {
				return 0, false, fmt.Errorf("could not parse systemd UTC elapse: %w", err)
			}
			elapses[len(elapses)-1] = t
			continue
		}
		if !ok || (label != "Next elapse" && !strings.HasPrefix(label, "Iter. #")) {
			continue
		}
		t, err := time.Parse("Mon 2006-01-02 15:04:05 MST", strings.TrimSpace(value))
		if err != nil {
			return 0, false, fmt.Errorf("could not parse systemd calendar elapse: %w", err)
		}
		elapses = append(elapses, t)
	}
	if len(elapses) != 2 || !elapses[1].After(elapses[0]) {
		return 0, false, fmt.Errorf("systemd calendar returned no two increasing elapses for %q", onCalendar)
	}
	return 2*elapses[1].Sub(elapses[0]) + time.Hour, false, nil
}

// checkDoctorFirewall checks ufw state using setup.CheckFirewall.
func checkDoctorFirewall(ctx context.Context, a *app, h plan.NamedHost) []doctorFinding {
	if a.cfg.Setup.Firewall != nil && !*a.cfg.Setup.Firewall {
		return []doctorFinding{{
			Check:    "firewall",
			Severity: severityInfo,
			Subject:  h.Name,
			Message:  "firewall check skipped (setup.firewall: false)",
		}}
	}
	ports := a.setupProxyPorts()
	if a.dest.Roles != nil {
		r, e := a.compose(ctx)
		if e != nil {
			return []doctorFinding{{Check: "firewall", Severity: severityError, Subject: h.Name, Message: e.Error()}}
		}
		if !a.serverHasProxy(h.Name, r.Ext) {
			ports = nil
		}
	}
	needed, detail, err := setup.CheckFirewall(ctx, h.Host, h.Server.Sudo, ports, a.cfg.Setup.AllowPorts)
	if err != nil {
		return []doctorFinding{{
			Check:    "firewall",
			Severity: severityWarning,
			Subject:  h.Name,
			Message:  fmt.Sprintf("firewall check failed: %v", err),
			Hint:     fmt.Sprintf("check ufw on %s or run `yoho setup --plan -d %s`", h.Name, a.destName),
		}}
	}
	if needed {
		return []doctorFinding{{
			Check:    "firewall",
			Severity: severityWarning,
			Subject:  h.Name,
			Message:  "firewall: " + detail,
			Hint:     fmt.Sprintf("run `yoho setup -d %s` to configure ufw", a.destName),
		}}
	}
	return []doctorFinding{{
		Check:    "firewall",
		Severity: severityInfo,
		Subject:  h.Name,
		Message:  "firewall: " + detail,
	}}
}

// checkDoctorPublishedPorts inspects running containers of this App on h for
// ports published on 0.0.0.0 or :: outside the Proxy.
func checkDoctorPublishedPorts(ctx context.Context, a *app, h plan.NamedHost) []doctorFinding {
	q := remote.Quote
	proj := a.project()
	script := "set -eu\n" +
		"{ docker ps --filter " + q("label=com.docker.compose.project="+proj) + " --format '{{.Names}}\t{{.Ports}}'\n" +
		"  docker ps --filter " + q("label=com.docker.stack.namespace="+proj) + " --format '{{.Names}}\t{{.Ports}}'\n" +
		"} | sort -u\n"
	if a.dest.Runtime == "swarm" {
		script = "set -eu\ndocker service ls --filter " + q("label=com.docker.stack.namespace="+proj) + " --format '{{.Name}}\t{{.Ports}}'\n"
	}
	out, err := h.Host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return []doctorFinding{{
			Check:    "ports",
			Severity: severityWarning,
			Subject:  h.Name,
			Message:  fmt.Sprintf("could not inspect published ports: %v", err),
			Hint:     fmt.Sprintf("run `yoho app ps -d %s` to inspect containers", a.destName),
		}}
	}
	var findings []doctorFinding
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, ports, ok := strings.Cut(line, "\t")
		if !ok || name == proxy.ContainerName || strings.TrimSpace(ports) == "" {
			continue
		}
		pub := parseWildcardPublishedPorts(ports)
		hint := "remove published ports or bind to 127.0.0.1, or route HTTP traffic through x-yoho.proxy"
		exposure := "on 0.0.0.0/:: outside the Proxy (bypasses ufw)"
		if a.dest.Runtime == "swarm" {
			pub = nil
			for _, p := range strings.Split(ports, ",") {
				if strings.Contains(p, "->") {
					pub = append(pub, strings.TrimSpace(p))
				}
			}
			exposure = "on every node and interface via the Swarm ingress mesh (bypasses ufw)"
			hint = "remove published ports and use the stack network, or route HTTP traffic through x-yoho.proxy"
		}
		if len(pub) > 0 {
			findings = append(findings, doctorFinding{
				Check:    "ports",
				Severity: severityWarning,
				Subject:  h.Name + "/" + name,
				Message:  fmt.Sprintf("Service %s publishes %s %s", name, strings.Join(pub, ", "), exposure),
				Hint:     hint,
			})
		}
	}
	return findings
}

// parseWildcardPublishedPorts extracts published port mappings bound to
// 0.0.0.0 or :: from `docker ps --format '{{.Ports}}'`.
func parseWildcardPublishedPorts(ports string) []string {
	var out []string
	for _, part := range strings.Split(ports, ",") {
		p := strings.TrimSpace(part)
		if strings.HasPrefix(p, "0.0.0.0:") || strings.HasPrefix(p, ":::") || strings.HasPrefix(p, "[::]:") {
			out = append(out, p)
		}
	}
	return out
}

type doctorDisk struct {
	Label string
	Path  string
	Mount string
	Total uint64
	Used  uint64
	Avail uint64
}

// checkDoctorDisk checks free space on the Docker data root and Backup cache.
func checkDoctorDisk(ctx context.Context, a *app, h plan.NamedHost) []doctorFinding {
	backupCache := path.Join(release.BackupDir(a.cfg.App, a.destName), ".restic-cache")
	script := `set -eu
LC_ALL=C; export LC_ALL
disk() {
  d=$2
  while [ ! -e "$d" ] && [ "$d" != / ]; do d=$(dirname "$d"); done
  df -Pk "$d" 2>/dev/null | awk -v l="$1" -v p="$2" 'NR==2 {print l "\t" p "\t" $6 "\t" $2 "\t" $3 "\t" $4}' || :
}
dr=$(docker info --format '{{.DockerRootDir}}' 2>/dev/null || echo /var/lib/docker)
[ -n "$dr" ] || dr=/var/lib/docker
disk docker "$dr"
disk backup-cache ` + remote.Quote(backupCache) + `
`
	out, err := h.Host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return []doctorFinding{{
			Check:    "disk",
			Severity: severityWarning,
			Subject:  h.Name,
			Message:  fmt.Sprintf("could not check disk usage: %v", err),
			Hint:     "check `df -h` on " + h.Name,
		}}
	}

	var disks []doctorDisk
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) != 6 {
			continue
		}
		total, _ := strconv.ParseUint(strings.TrimSpace(f[3]), 10, 64)
		used, _ := strconv.ParseUint(strings.TrimSpace(f[4]), 10, 64)
		avail, _ := strconv.ParseUint(strings.TrimSpace(f[5]), 10, 64)
		if total == 0 {
			continue
		}
		d := doctorDisk{
			Label: f[0], Path: f[1], Mount: f[2],
			Total: total * 1024, Used: used * 1024, Avail: avail * 1024,
		}
		merged := false
		for i := range disks {
			if disks[i].Mount == d.Mount {
				disks[i].Label += " & " + d.Label
				merged = true
				break
			}
		}
		if !merged {
			disks = append(disks, d)
		}
	}

	if len(disks) == 0 {
		return []doctorFinding{{
			Check:    "disk",
			Severity: severityWarning,
			Subject:  h.Name,
			Message:  "could not determine free disk on Docker data root or Backup cache",
			Hint:     "check `df -h` on " + h.Name,
		}}
	}

	var findings []doctorFinding
	for _, d := range disks {
		usedPct := 100.0
		if d.Avail > 0 {
			usedPct = float64(d.Used) / (float64(d.Used) + float64(d.Avail)) * 100
		}
		label := diskLabel(d.Label)
		sev := severityInfo
		hint := ""
		switch {
		case d.Avail == 0 || usedPct >= 95 || (d.Total >= 2*gib && d.Avail < 1*gib):
			sev = severityError
			hint = diskHint(d.Label)
		case usedPct >= 85 || (d.Total >= 10*gib && d.Avail < 5*gib):
			sev = severityWarning
			hint = diskHint(d.Label)
		}
		findings = append(findings, doctorFinding{
			Check:    "disk",
			Severity: sev,
			Subject:  h.Name,
			Message:  fmt.Sprintf("%s (mount %s): %s free of %s (%.0f%% used)", label, d.Mount, formatBytes(d.Avail), formatBytes(d.Total), usedPct),
			Hint:     hint,
		})
	}
	return findings
}

func diskLabel(raw string) string {
	switch raw {
	case "docker":
		return "Docker data root"
	case "backup-cache":
		return "Backup cache"
	case "docker & backup-cache":
		return "Docker data root and Backup cache"
	default:
		return raw
	}
}

func diskHint(raw string) string {
	if strings.Contains(raw, "backup-cache") && !strings.Contains(raw, "docker") {
		return "prune old Backups or clear the .restic-cache directory"
	}
	return "free disk space (`docker image prune` or expand the volume)"
}

// checkDoctorProxy checks whether the Proxy is running and compares its
// version against the pinned/configured image.
func checkDoctorProxy(ctx context.Context, a *app, h plan.NamedHost, needsProxy bool) []doctorFinding {
	st, err := proxy.Status(ctx, h.Host, a.proxyConfig())
	if err != nil {
		return []doctorFinding{{
			Check:    "proxy",
			Severity: severityError,
			Subject:  h.Name,
			Message:  fmt.Sprintf("could not inspect Proxy: %v", err),
			Hint:     fmt.Sprintf("run `yoho proxy status -d %s`", a.destName),
		}}
	}
	want := proxy.VersionLabel(st.Want)
	if !st.Exists || !st.Running {
		if !needsProxy {
			if st.Exists {
				return []doctorFinding{{
					Check:    "proxy",
					Severity: severityWarning,
					Subject:  h.Name,
					Message:  fmt.Sprintf("Proxy %s exists but is stopped (no proxied Services in this App)", proxy.ContainerName),
					Hint:     fmt.Sprintf("run `yoho proxy boot -d %s` or remove the stopped container", a.destName),
				}}
			}
			return []doctorFinding{{
				Check:    "proxy",
				Severity: severityInfo,
				Subject:  h.Name,
				Message:  "Proxy not running (no proxied Services in this App)",
			}}
		}
		state := "not installed"
		if st.Exists {
			state = "stopped"
		}
		return []doctorFinding{{
			Check:    "proxy",
			Severity: severityError,
			Subject:  h.Name,
			Message:  fmt.Sprintf("Proxy %s is %s (want %s)", proxy.ContainerName, state, want),
			Hint:     fmt.Sprintf("run `yoho proxy boot -d %s`", a.destName),
		}}
	}
	if st.Kind != "" && st.WantKind != "" && st.Kind != st.WantKind {
		return append(fenceFinding(ctx, h), doctorFinding{
			Check: "proxy", Severity: severityError, Subject: h.Name,
			Message: fmt.Sprintf("Proxy kind drift: running %s, configured %s", st.Kind, st.WantKind),
			Hint:    fmt.Sprintf("run `yoho proxy switch --kind %s`", st.WantKind),
		})
	}
	if st.Image == "" {
		return []doctorFinding{{
			Check:    "proxy",
			Severity: severityWarning,
			Subject:  h.Name,
			Message:  fmt.Sprintf("Proxy %s is running with an unknown image (want %s)", proxy.ContainerName, want),
			Hint:     fmt.Sprintf("run `yoho proxy upgrade -d %s`", a.destName),
		}}
	}
	if adv := proxy.SecurityAdvisory(st.Image); adv != "" {
		hint := fmt.Sprintf("run `yoho proxy upgrade -d %s` (brief proxy downtime; routes are kept)", a.destName)
		if proxy.SecurityAdvisory(st.Want) != "" {
			hint = fmt.Sprintf("update or remove proxy.image (minimum %s) and run `yoho proxy upgrade -d %s`", proxy.MinSafeVersion, a.destName)
		}
		return []doctorFinding{{
			Check:    "proxy",
			Severity: severityError,
			Subject:  h.Name,
			Message:  fmt.Sprintf("Proxy running %s (%s)", proxy.VersionLabel(st.Image), adv),
			Hint:     hint,
		}}
	}
	if st.Image == st.Want {
		return append(fenceFinding(ctx, h), doctorFinding{
			Check:    "proxy",
			Severity: severityInfo,
			Subject:  h.Name,
			Message:  fmt.Sprintf("Proxy running %s (up to date)", proxy.VersionLabel(st.Image)),
		})
	}
	if proxy.CompareImages(st.Image, st.Want) > 0 {
		return append(fenceFinding(ctx, h), doctorFinding{
			Check:    "proxy",
			Severity: severityInfo,
			Subject:  h.Name,
			Message:  fmt.Sprintf("Proxy running %s (newer than pinned %s)", proxy.VersionLabel(st.Image), want),
			Hint:     "run `yoho upgrade` or set proxy.image in yoho.yml",
		})
	}
	return append(fenceFinding(ctx, h), doctorFinding{
		Check:    "proxy",
		Severity: severityWarning,
		Subject:  h.Name,
		Message:  fmt.Sprintf("Proxy running %s; pinned version is %s", proxy.VersionLabel(st.Image), want),
		Hint:     fmt.Sprintf("run `yoho proxy upgrade -d %s`", a.destName),
	})
}

func fenceFinding(ctx context.Context, h plan.NamedHost) []doctorFinding {
	body, err := h.Host.ReadFile(ctx, release.Root+"/proxy/switching", false)
	if err != nil || len(body) == 0 {
		return nil
	}
	var at time.Time
	for _, line := range strings.Split(string(body), "\n") {
		if rest, ok := strings.CutPrefix(line, "at="); ok {
			at, _ = time.Parse(time.RFC3339, rest)
		}
	}
	if at.IsZero() || time.Since(at) < 10*time.Minute {
		return nil
	}
	return []doctorFinding{{
		Check: "proxy", Severity: severityWarning, Subject: h.Name,
		Message: "a Proxy switch fence is older than 10 minutes",
		Hint:    "if no switch is running, `yoho proxy switch --abort`",
	}}
}

// checkDoctorPendingRotations checks for interrupted generated-secret
// rotations (generated/<KEY>.next).
func checkDoctorPendingRotations(ctx context.Context, a *app, h plan.NamedHost) []doctorFinding {
	keys, err := deploy.PendingRotations(ctx, h.Host, a.cfg.App, a.destName)
	if err != nil {
		return []doctorFinding{{
			Check:    "secrets",
			Severity: severityWarning,
			Subject:  h.Name,
			Message:  fmt.Sprintf("could not check pending secret rotations: %v", err),
			Hint:     "check the App's generated/ directory on " + h.Name,
		}}
	}
	if len(keys) == 0 {
		return []doctorFinding{{
			Check:    "secrets",
			Severity: severityInfo,
			Subject:  h.Name,
			Message:  "no pending secret-rotation generation",
		}}
	}
	flags := make([]string, len(keys))
	for i, k := range keys {
		flags[i] = "--generated " + k
	}
	return []doctorFinding{{
		Check:    "secrets",
		Severity: severityError,
		Subject:  h.Name,
		Message:  deploy.PendingRotationWarning(keys),
		Hint:     fmt.Sprintf("run `yoho secrets rotate %s -d %s` to finish the rotation before deploying", strings.Join(flags, " "), a.destName),
	}}
}

// directShip is what doctorRemoteTransport needs to probe one Server.
// precondition is build.DirectPrecondition's reason; non-empty means do not
// probe. A nil builder also skips the probe (direct off, connect failed, or
// the deployment platform could not be chosen).
type directShip struct {
	builder      remote.Host
	probe        func(ctx context.Context, src, dst remote.Host) error
	precondition string
}

// doctorBuilderShip connects to the remote Builder once. A connect failure is
// an error whatever builder.direct is. When direct ship is not off and
// platformOK is set, it runs the same preconditions as deploy and leaves ship
// ready to probe. platform is the deployment platform runDoctor already chose;
// when platformOK is false the precondition and the probe are skipped.
// The returned close runs after the per-Server probes; nil means nothing to
// close. On error the connectBuilder contract already closed the host.
func doctorBuilderShip(ctx context.Context, a *app, platform string, platformOK bool, cacheTo []string, opts doctorOptions, ship *directShip) (func(), []doctorFinding) {
	connectBuilder := opts.connectBuilder
	if connectBuilder == nil {
		connectBuilder = defaultConnectBuilder
	}
	bh, closeBuilder, berr := connectBuilder(ctx, a)
	if berr != nil {
		return nil, []doctorFinding{{
			Check:    "transport",
			Severity: severityError,
			Subject:  "builder",
			Message:  fmt.Sprintf("could not connect to Builder %s: %v", a.cfg.Builder.Remote, berr),
			Hint:     "check `" + sshCommand(a.cfg.Builder.Remote) + "` works without a password; run `yoho builder check`",
		}}
	}
	if closeBuilder == nil {
		closeBuilder = func() { _ = bh.Close() }
	}
	if a.cfg.Builder.Direct.Mode() == config.DirectOff || !platformOK {
		return closeBuilder, nil
	}
	platforms := a.cfg.Builder.Platforms
	if len(platforms) == 0 {
		platforms = []string{platform}
	}
	why := build.DirectPrecondition(ctx, a.cfg.Builder, a.cfg.Transport.Mode, platforms, cacheTo, bh)
	ship.precondition = why
	if why == "" {
		ship.builder = bh
		return closeBuilder, nil
	}
	if a.cfg.Builder.Direct.Mode() == config.DirectOn {
		return closeBuilder, []doctorFinding{{
			Check:    "transport",
			Severity: severityError,
			Subject:  "builder",
			Message:  "builder.direct is true but " + why,
			Hint:     "run yoho builder check, or set builder.direct: auto",
		}}
	}
	return closeBuilder, []doctorFinding{{
		Check:    "transport",
		Severity: severityInfo,
		Subject:  "builder",
		Message:  "direct ship off: " + why + "; images ship through this machine",
	}}
}

// defaultConnectBuilder mirrors yoho builder check: dial the Builder and
// confirm ssh runs `true`. On error the connection is already closed and the
// close func is nil. On success the close func calls Close.
func defaultConnectBuilder(ctx context.Context, a *app) (remote.Host, func(), error) {
	h, err := remote.NewSSH("builder", a.cfg.Builder.Remote, false, remote.SSHOptions{})
	if err != nil {
		return nil, nil, err
	}
	if _, err = h.Output(ctx, remote.Cmd{Script: "true"}); err != nil {
		_ = h.Close()
		return nil, nil, err
	}
	return h, func() { _ = h.Close() }, nil
}

// checkDoctorTransport reports which image transport path is in use (pussh or
// full archive) and why, reusing internal/transport detection. For a remote
// Builder, ship probes direct ship and is otherwise left unused.
func checkDoctorTransport(ctx context.Context, a *app, h plan.NamedHost, pusshOK bool, ship directShip) []doctorFinding {
	switch a.cfg.Builder.Location {
	case "server":
		return []doctorFinding{{
			Check:    "transport",
			Severity: severityInfo,
			Subject:  h.Name,
			Message:  "transport: built on Server (no image shipping)",
		}}
	case "remote":
		return doctorRemoteTransport(ctx, a, h, ship)
	}

	engine, _ := build.ResolveEngine(a.cfg.Builder, runtime.GOOS, runtime.GOARCH, exec.LookPath, func() error {
		return exec.CommandContext(ctx, "container", "system", "status").Run()
	})
	if err := transport.ValidateEngineMode(engine, a.cfg.Transport.Mode); err != nil {
		return []doctorFinding{{Check: "transport", Severity: severityError, Subject: h.Name, Message: err.Error(), Hint: "set transport.mode: auto or load, or builder.engine: docker"}}
	}
	if engine == build.EngineContainer {
		if a.cfg.Transport.Mode == transport.MethodLoad {
			return []doctorFinding{{Check: "transport", Severity: severityInfo, Subject: h.Name, Message: "transport: full archive (Apple container; configured transport.mode: load)", Hint: "set transport.mode: auto for layer-aware pull over SSH tunnel"}}
		}
		return []doctorFinding{{Check: "transport", Severity: severityInfo, Subject: h.Name, Message: "transport: layer-aware pull over SSH tunnel (Apple container)"}}
	}
	mode := a.cfg.Transport.Mode
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case transport.MethodRegistry:
		return []doctorFinding{{
			Check:    "transport",
			Severity: severityInfo,
			Subject:  h.Name,
			Message:  "transport: registry (configured transport.mode: registry)",
		}}
	case transport.MethodLoad:
		return []doctorFinding{{
			Check:    "transport",
			Severity: severityInfo,
			Subject:  h.Name,
			Message:  "transport: full archive (docker save | docker load; configured transport.mode: load)",
			Hint:     "set transport.mode: auto to use pussh when available",
		}}
	}

	if err := transport.PusshTarget(h.Host); err != nil {
		sev := severityInfo
		if mode == transport.MethodPussh {
			sev = severityError
		}
		return []doctorFinding{{Check: "transport", Severity: sev, Subject: h.Name, Message: "transport: full archive (docker save | docker load); pussh unavailable: " + err.Error(), Hint: "use transport.mode: auto or load for a local Server"}}
	}
	containerdOK, err := transport.ServerContainerdImageStore(ctx, h.Host)
	if err != nil {
		return []doctorFinding{{
			Check:    "transport",
			Severity: severityWarning,
			Subject:  h.Name,
			Message:  fmt.Sprintf("could not inspect Server Docker image store: %v", err),
			Hint:     "check Docker on " + h.Name,
		}}
	}

	if pusshOK && containerdOK {
		return []doctorFinding{{
			Check:    "transport",
			Severity: severityInfo,
			Subject:  h.Name,
			Message:  "transport: pussh (layer delta push; local docker pussh plugin and Server containerd image store available)",
		}}
	}

	var reasons []string
	var hints []string
	if !pusshOK {
		reasons = append(reasons, "local `docker pussh` plugin not installed")
		hints = append(hints, "install docker-pussh locally")
	}
	if !containerdOK {
		reasons = append(reasons, "Server Docker does not use the containerd image store")
		hints = append(hints, fmt.Sprintf("run `yoho setup --containerd-image-store -d %s`", a.destName))
	}
	why := strings.Join(reasons, " and ")
	hint := strings.Join(hints, " and ") + " for faster layer-only pushes"

	if mode == transport.MethodPussh {
		return []doctorFinding{{
			Check:    "transport",
			Severity: severityError,
			Subject:  h.Name,
			Message:  fmt.Sprintf("transport: transport.mode is pussh but unavailable (%s)", why),
			Hint:     strings.Join(hints, " and ") + ", or set transport.mode: auto",
		}}
	}
	return []doctorFinding{{
		Check:    "transport",
		Severity: severityInfo,
		Subject:  h.Name,
		Message:  fmt.Sprintf("transport: full archive (docker save | docker load) because %s", why),
		Hint:     hint,
	}}
}

// doctorRemoteTransport reports the remote Builder shipping mode and, unless
// direct ship is off, probes it. The probe only runs ssh on the Builder.
func doctorRemoteTransport(ctx context.Context, a *app, h plan.NamedHost, ship directShip) []doctorFinding {
	msg := "transport: remote Builder (direct ship auto)"
	switch a.cfg.Builder.Direct.Mode() {
	case config.DirectOn:
		msg = "transport: remote Builder (direct ship to Server)"
	case config.DirectOff:
		msg = "transport: remote Builder (relayed through local machine)"
	}
	info := doctorFinding{Check: "transport", Severity: severityInfo, Subject: h.Name, Message: msg}
	if a.cfg.Builder.Direct.Mode() == config.DirectOff || ship.precondition != "" || ship.builder == nil || ship.probe == nil {
		return []doctorFinding{info}
	}
	if err := ship.probe(ctx, ship.builder, h.Host); err != nil {
		sev := severityWarning
		text := fmt.Sprintf("direct ship from %s to %s unavailable: %v; deploys ship every Server's images through this machine", a.cfg.Builder.Remote, h.Name, err)
		if a.cfg.Builder.Direct.Mode() == config.DirectOn {
			sev = severityError
			text = fmt.Sprintf("direct ship from %s to %s unavailable: %v", a.cfg.Builder.Remote, h.Name, err)
		}
		return []doctorFinding{info, {
			Check:    "transport",
			Severity: sev,
			Subject:  h.Name,
			Message:  text,
			Hint:     "run yoho builder check for setup steps",
		}}
	}
	info.Message += "; probe ok"
	return []doctorFinding{info}
}

func formatAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func formatBytes(b uint64) string {
	switch {
	case b >= gib:
		return fmt.Sprintf("%.1f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	default:
		return fmt.Sprintf("%d KiB", b/1024)
	}
}

// doctorBindingDest is the Destination whose Connection bindings doctor
// checks on h: a provider `yoho app stop` stopped there has none, so it is
// a warning instead of a binding error.
func (a *app) doctorBindingDest(ctx context.Context, h plan.NamedHost, findings *[]doctorFinding) config.Destination {
	stopped, e := deploy.ReadStopped(ctx, h.Host, a.cfg.App, a.destName)
	if e != nil || len(stopped) == 0 {
		return a.dest
	}
	d := a.dest
	d.Connections = maps.Clone(a.dest.Connections)
	for _, n := range sortedKeys(d.Connections) {
		c := d.Connections[n]
		if _, ok := stopped[c.Service]; ok && slices.Contains(d.ServiceServers(c.Service), h.Name) {
			delete(d.Connections, n)
			*findings = append(*findings, doctorFinding{Check: "roles", Severity: severityWarning, Subject: h.Name, Message: fmt.Sprintf("connection %s provider %s is stopped (`yoho app stop`): %s", n, c.Service, stopped[c.Service].Describe()), Hint: "`yoho app start " + c.Service + "` runs it, or switch the Connection"})
		}
	}
	return d
}
