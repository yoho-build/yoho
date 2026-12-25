package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/build"
	"github.com/yoho-build/yoho/internal/composefile"
	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/deploy"
	"github.com/yoho-build/yoho/internal/migrate"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/transport"
	"github.com/yoho-build/yoho/internal/ui"
	"github.com/yoho-build/yoho/internal/version"
)

func init() { extraCommands = append(extraCommands, planCmd, applyCmd) }

// Overridable in tests.
var (
	applyInput io.Reader = stdinReader
	isTTY                = stdinIsTTY
	exitFunc             = os.Exit
)

type applyOptions struct {
	PlanFile    string
	Version     string
	SkipBuild   bool
	Refresh     bool
	Scan        bool
	AutoApprove bool
	ForceProxy  bool
	// ShowPlan prints the plan first and skips work when nothing changes
	// (`yoho apply`). `yoho deploy` leaves it false.
	ShowPlan bool
	// CutoverResume continues an unfinished migration cutover;
	// CutoverAllowEmpty accepts a migrate.stop that matches nothing.
	CutoverResume     bool
	CutoverAllowEmpty bool
}

func planCmd(g *globals) *cobra.Command {
	var ver string
	var detailed bool
	var forceProxy bool
	var out string
	var ttl time.Duration
	c := &cobra.Command{
		Use:   "plan",
		Short: "Show what apply would change on the Servers (read-only)",
		Long: `Compare the Yoho file and compose files with what runs on the Servers
(containers, Proxy routes, Tunnel, Scheduled Jobs) and show what 'yoho apply'
would create, update, replace or delete. Nothing is built or changed.

With scoped access the Gate plans: it vets and hardens the compose as a
scoped deploy does and shows the Services and routes that deploy would
change (Tunnel and Scheduled Jobs are the operator's). It needs the deploy
grant.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := g.load(cmd)
			if err != nil {
				return err
			}
			if a.scoped && forceProxy {
				return a.fail(&hintError{"--force requires operator access", "ask the operator to run `yoho proxy upgrade` or `yoho proxy boot`"})
			}
			if out != "" {
				if err := a.savePlan(cmd.Context(), ver, out, ttl, forceProxy); err != nil {
					return planOutputError(err)
				}
				if detailed {
					p, err := readSavedPlan(out)
					if err != nil {
						return planOutputError(err)
					}
					if ui.HasChanges(p.Changes) {
						exitFunc(2)
					}
				}
				return nil
			}
			var changes []plan.Change
			if a.scoped {
				changes, err = a.scopedPlan(cmd.Context(), ver)
			} else {
				changes, err = a.plan(cmd.Context(), ver, forceProxy)
			}
			if err != nil {
				return err
			}
			if detailed && ui.HasChanges(changes) {
				a.ui.Finished(nil, "")
				exitFunc(2)
			}
			return nil
		},
	}
	c.Flags().StringVar(&out, "out", "", "Write a versioned approval plan file")
	c.Flags().DurationVar(&ttl, "ttl", time.Hour, "Saved plan validity")
	c.Flags().StringVar(&ver, "version", "", "Version to plan for (default: git SHA)")
	c.Flags().BoolVar(&detailed, "detailed-exitcode", false, "Exit with code 2 when there are changes (0: none, 1: error)")
	c.Flags().BoolVar(&forceProxy, "force", false, "Plan recreating the shared Proxy when its image or configuration differs")
	return c
}

func applyCmd(g *globals) *cobra.Command {
	var o applyOptions
	c := &cobra.Command{
		Use:   "apply",
		Short: "Converge the Servers to the configuration after showing the plan",
		Long: `Show the plan, ask for confirmation, then build, ship and deploy what
changed, converge the Tunnel and Scheduled Jobs, and remove what was deleted
from the configuration.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := g.load(cmd)
			if err != nil {
				return err
			}
			if a.scoped && o.ForceProxy {
				return a.fail(&hintError{"--force requires operator access", "ask the operator to run `yoho proxy upgrade` or `yoho proxy boot`"})
			}
			o.ShowPlan = true
			return a.apply(cmd.Context(), o)
		},
	}
	c.Flags().StringVar(&o.PlanFile, "plan", "", "Apply a saved approval plan after verification under the lock")
	c.Flags().StringVar(&o.Version, "version", "", "Version to deploy (default: git SHA)")
	c.Flags().BoolVar(&o.SkipBuild, "skip-build", false, "Use images already built for this version")
	c.Flags().BoolVar(&o.AutoApprove, "auto-approve", false, "Apply without asking for confirmation")
	c.Flags().BoolVar(&o.ForceProxy, "force", false, "Recreate the shared Proxy when its image or configuration differs (brief proxy downtime)")
	addBuildFlags(c, &o)
	c.MarkFlagsMutuallyExclusive("plan", "version")
	c.MarkFlagsMutuallyExclusive("plan", "refresh")
	c.MarkFlagsMutuallyExclusive("plan", "skip-build")
	c.MarkFlagsMutuallyExclusive("plan", "force")
	addCutoverFlags(c, &o)
	addLockWaitFlag(c)
	return c
}

// plan connects read-only, prints the plan and returns the changes.
func (a *app) plan(ctx context.Context, ver string, forceProxy bool) (changes []plan.Change, err error) {
	u := a.ui
	defer func() {
		if err != nil {
			u.Finished(err, "")
		}
	}()
	if ver, err = a.resolveDeployVersion(ver); err != nil {
		return nil, err
	}
	u.Title("Planning %s@%s on %s", a.cfg.App, shortVersion(ver), a.destName)
	a.meshPlanned = true
	s, err := a.openSession(ctx, ver, true, false)
	a.meshPlanned = false
	if err != nil {
		return nil, err
	}
	defer s.close()
	changes, _, err = a.collectChanges(ctx, s, false, forceProxy)
	if err != nil {
		return nil, err
	}
	u.Plan(changes)
	return changes, nil
}

// collectChanges gathers changes from the runtime, Tunnel and Scheduled
// Jobs. deployNeeded reports whether the runtime has anything to roll out
// (always true when the runtime cannot plan).
func (a *app) collectChanges(ctx context.Context, s *session, refresh, forceProxy bool) (changes []plan.Change, deployNeeded bool, err error) {
	// Image references the Version would produce, without building.
	images := map[string]string{}
	for _, name := range sortedKeys(s.r.Project.Services) {
		if s.r.Project.Services[name].Build != nil {
			images[name] = build.ImageName(a.cfg.Registry, a.cfg.App, a.destName, name, s.ver)
		}
	}
	d, err := a.newDeploy(s, images, true)
	if err != nil {
		return nil, false, err
	}
	if len(images) > 0 && a.cfg.Builder.Location != "server" {
		engine, _ := build.ResolveEngine(a.cfg.Builder, runtime.GOOS, runtime.GOARCH, exec.LookPath, func() error { return exec.CommandContext(ctx, "container", "system", "status").Run() })
		var hosts []remote.Host
		for _, h := range s.hosts {
			hosts = append(hosts, h.Host)
		}
		forceLoad := a.lockTTL(deploy.LockInfo{Command: "deploy"}) > 0
		choices, err := transport.Preview(ctx, transport.PushOptions{Hosts: hosts, Mode: a.cfg.Transport.Mode, Engine: engine, ForceLoad: forceLoad})
		if err != nil {
			return nil, false, err
		}
		for _, h := range s.hosts {
			a.transportDecision(h.Name, choices[h.Name])
		}
		if a.cfg.Builder.Location == "remote" {
			a.ui.Info("remote Builder may stream full archives directly; final transport is selected after Builder checks")
		}
	}
	d.Refreshed = refresh
	d.ForceProxy = forceProxy
	step := a.ui.Step("", "Read state of %s", s.hosts[0].Name)
	ac, err := a.planAppDirs(ctx, s.hosts)
	if err != nil {
		step.Fail(err, "check that the Server is reachable")
		return nil, false, &silentError{err}
	}
	changes = append(changes, ac...)
	mc, meshErr := a.meshChanges(ctx)
	if meshErr != nil {
		step.Fail(meshErr, "check mesh Servers are reachable")
		return nil, false, &silentError{meshErr}
	}
	changes = append(changes, mc...)
	deployNeeded = true
	if p, ok := a.runtime().(plan.Planner); ok {
		rc, perr := p.Diff(ctx, d)
		if perr != nil {
			step.Fail(perr, hintFor(perr, "check that Docker is running on the Server"))
			return nil, false, &silentError{perr}
		}
		changes = append(changes, rc...)
		deployNeeded = false
		for _, c := range rc {
			if c.Action != plan.ActionNoop {
				deployNeeded = true
			}
		}
	}
	token, err := tunnelToken(s.store, a.proxyConfig().Tunnel)
	if err != nil {
		step.Fail(err, "")
		return nil, false, &silentError{err}
	}
	tc, err := a.planTunnelWith(ctx, s.hosts, token, s.r, forceProxy)
	if err != nil {
		step.Fail(err, "check that Docker is running on the Server")
		return nil, false, &silentError{err}
	}
	changes = append(changes, tc...)
	sc, err := a.planSchedules(ctx, s.hosts, s.store)
	if err != nil {
		step.Fail(err, hintFor(err, "check the Scheduled Jobs on the Server"))
		return nil, false, &silentError{err}
	}
	changes = append(changes, sc...)
	cc, err := a.planCutover(ctx, s.hosts[0])
	if err != nil {
		step.Fail(err, "run `yoho migrate status`")
		return nil, false, &silentError{err}
	}
	changes = append(changes, cc...)
	step.Done()
	for _, h := range s.hosts {
		if a.dest.Roles == nil && h.Name != s.hosts[0].Name {
			continue
		}
		pending, e := deploy.PendingRotations(ctx, h.Host, a.cfg.App, a.destName)
		if e != nil {
			return nil, false, e
		}
		if len(pending) > 0 {
			a.ui.Warn("%s: %s", h.Name, deploy.PendingRotationWarning(pending))
		}
	}
	if w := deploy.GateHardeningWarning(changes); w != "" {
		a.ui.Warn("%s", w)
	}
	for _, w := range deploy.ProxyDriftWarnings(changes) {
		a.ui.Warn("%s", w)
	}
	return changes, deployNeeded, nil
}

// planTunnel compares the Cloudflare Tunnel connector with config.
func (a *app) planTunnel(ctx context.Context, hosts []plan.NamedHost, token string) ([]plan.Change, error) {
	return a.planTunnelWith(ctx, hosts, token, nil, false)
}

func (a *app) planTunnelWith(ctx context.Context, hosts []plan.NamedHost, token string, r *composefile.Result, forceProxy bool) ([]plan.Change, error) {
	cfg := a.proxyConfig().Tunnel
	var roleExt map[string]config.ServiceExt
	if r != nil {
		roleExt = r.Ext
	} else if a.dest.Roles != nil {
		loaded, e := a.compose(ctx)
		if e != nil {
			return nil, e
		}
		roleExt = loaded.Ext
	}
	owner := proxy.TunnelOwner(a.cfg.App, a.destName)
	var out []plan.Change
	for _, h := range hosts {
		cfg := cfg
		if !a.serverHasProxy(h.Name, roleExt) {
			cfg = nil
		}
		st, err := proxy.TunnelStatusOf(ctx, h.Host)
		if err != nil {
			return nil, err
		}
		ch := plan.Change{Kind: "tunnel", Name: proxy.TunnelContainer, Server: h.Name}
		switch {
		case cfg == nil && st.OwnedBy(owner):
			// When switching from Tunnel to direct ingress without --force,
			// confirm the retained Proxy publishes the configured ports/bind
			// before planning Tunnel removal.
			if !forceProxy && composeNeedsProxy(r) && a.serverHasProxy(h.Name, roleExt) {
				if err := proxy.CheckDirectIngressIfRunning(ctx, h.Host, a.proxyConfig()); err != nil {
					return nil, err
				}
			}
			ch.Action = plan.ActionDelete
			ch.Reasons = []string{"no longer in config"}
		case cfg == nil:
			// Absent, or managed by another App on this Server: not ours to remove.
			continue
		case !st.Exists():
			ch.Action = plan.ActionCreate
			if cfg.TokenSecret == "" {
				ch.Reasons = []string{"Quick Tunnel"}
			} else {
				ch.Reasons = []string{"token tunnel → " + proxy.TunnelOrigin}
			}
		default:
			var why []string
			wantMode := "quick"
			if cfg.TokenSecret != "" {
				wantMode = "token"
			}
			if st.Mode != wantMode {
				why = append(why, "mode "+st.Mode+" → "+wantMode)
			}
			image := cfg.Image
			if image == "" {
				image = proxy.DefaultTunnelImage
			}
			if st.Containers[0].Image != image {
				why = append(why, "image "+st.Containers[0].Image+" → "+image)
			}
			want := cfg.Replicas
			if want < 1 {
				want = 1
			}
			if len(st.Containers) != want {
				why = append(why, fmt.Sprintf("connectors %d → %d", len(st.Containers), want))
			}
			if wantHash := proxy.TunnelConfigHash(*cfg, token); st.Mode == wantMode && st.Containers[0].Image == image {
				for _, c := range st.Containers {
					// Same image and mode but another hash: the token rotated.
					if c.ConfigHash != "" && c.ConfigHash != wantHash {
						why = append(why, "token changed")
						break
					}
				}
			}
			if !st.Healthy() {
				why = append(why, "connector not running or not registered")
			}
			if len(why) == 0 {
				ch.Action = plan.ActionNoop
			} else {
				ch.Action = plan.ActionUpdate
				ch.Reasons = why
			}
		}
		out = append(out, ch)
	}
	return out, nil
}

// confirmApply asks Terraform-style; only "yes" proceeds.
func (a *app) confirmApply(in io.Reader, tty, auto bool) error {
	if auto {
		return nil
	}
	if a.g.json {
		return errors.New("--json requires --auto-approve (there is no one to confirm)")
	}
	if !tty {
		return errors.New("refusing to apply without confirmation: stdin is not a terminal\nhint: pass --auto-approve")
	}
	a.ui.Info("")
	a.ui.Info("Do you want to perform these actions? Only 'yes' will be accepted:")
	line, _ := bufio.NewReader(in).ReadString('\n')
	if strings.TrimSpace(line) != "yes" {
		return errors.New("apply cancelled")
	}
	return nil
}

// apply converges the Destination to config: plan, confirm, build, ship,
// deploy, Tunnel, Scheduled Jobs.
func (a *app) apply(ctx context.Context, o applyOptions) (err error) {
	u := a.ui
	start := time.Now()
	defer func() {
		if err != nil {
			err = classifyMutation(err, !preMutation(ctx))
			var je *jobsFailedError
			if errors.As(err, &je) {
				u.Event("jobs_failed", je.summary(), je.fields())
				u.Finished(err, je.summary())
				return
			}
			u.Finished(err, "")
		}
	}()
	var approved *savedPlan
	if o.PlanFile != "" {
		if a.scoped {
			return stalePlan("saved plans are unavailable for Members; ask an Operator")
		}
		approved, err = readSavedPlan(o.PlanFile)
		if err != nil {
			return err
		}
		if err = approved.validate(a.cfg.App, a.destName, Version, time.Now()); err != nil {
			return err
		}
		o.Version = approved.Version
		o.ForceProxy = approved.ForceProxy
	}
	if err = o.validate(); err != nil {
		return &validationError{err}
	}
	if o.Refresh && a.dest.Runtime == "swarm" {
		return a.fail(&validationError{&hintError{"cannot refresh a Swarm Destination", "--refresh supports compose Destinations; on Swarm, change the Version"}})
	}
	// Fail before any work when we could not ask.
	if o.ShowPlan && approved == nil {
		if err = a.confirmPrecheck(o); err != nil {
			return &validationError{err}
		}
	}
	ver, err := a.resolveDeployVersion(o.Version)
	if err != nil {
		return err
	}
	if version.IsUncommitted(ver) {
		u.Warn("deploying uncommitted changes as %s", ver)
	}
	if o.ShowPlan {
		u.Title("Applying %s@%s to %s", a.cfg.App, shortVersion(ver), a.destName)
	} else {
		u.Title("Deploying %s@%s to %s", a.cfg.App, shortVersion(ver), a.destName)
	}
	a.meshPlanned = true
	s, err := a.openSession(ctx, ver, approved != nil, o.Refresh)
	a.meshPlanned = false
	if err != nil {
		return err
	}
	defer s.close()

	// Fail before building or changing anything when the managed Tunnel's
	// token cannot be resolved.
	if _, terr := tunnelToken(s.store, a.proxyConfig().Tunnel); terr != nil {
		u.Step("", "Cloudflare Tunnel").Fail(terr, "")
		return &silentError{&validationError{terr}}
	}

	if a.dest.Roles != nil {
		pd, e := a.newDeploy(s, nil, true)
		if e != nil {
			return e
		}
		pd.ForceProxy = o.ForceProxy
		if e = (deploy.Roles{}).Preflight(ctx, pd); e != nil {
			return e
		}
	}
	deployNeeded := true
	if o.ShowPlan && approved == nil {
		var changes []plan.Change
		if changes, deployNeeded, err = a.collectChanges(ctx, s, o.Refresh, o.ForceProxy); err != nil {
			return err
		}
		u.Plan(changes)
		if !ui.HasChanges(changes) && approved == nil {
			u.Finished(nil, "")
			return nil
		}
		if err = a.confirmApply(applyInput, isTTY(), o.AutoApprove); err != nil {
			return err
		}
	}

	if approved != nil {
		ac, e := a.planAppDirs(ctx, s.hosts)
		if e != nil {
			return e
		}
		if ui.HasChanges(ac) {
			return stalePlan("App directory must be converged before using a saved plan")
		}
	}
	// Converge app_dir (and finish an interrupted move) before building:
	// Server builds write into the App directory.
	if err = a.ensureAppDirs(ctx, s.hosts); err != nil {
		return err
	}
	// Take the Destination lock before building and shipping, and hold it
	// through the rollout: a second deploy fails fast, before it retags
	// this Version's images on the Server under a running one.
	rawHosts := s.hosts
	lock, err := a.deployLocks(ctx, rawHosts, ver)
	if err != nil {
		return err
	}
	s.hosts = lock.GuardHosts(rawHosts)
	var finalizePin func(context.Context)
	defer func() {
		if finalizePin != nil {
			finalizePin(ctx)
		}
		if lock != nil {
			if uerr := lock.Unlock(context.WithoutCancel(ctx)); uerr != nil && err == nil {
				err = uerr
			}
		}
	}()
	var approvedProxyServers map[string]bool
	var approvedProxyDowngradeServers map[string]bool
	var approvedProxyImages map[string]string
	if approved != nil {
		// Reload local inputs and resolve secrets again while holding the lock.
		if err = a.reloadPlanConfig(); err != nil {
			return err
		}
		fresh, ferr := a.compose(ctx)
		if ferr != nil {
			return stalePlan("config: %v", ferr)
		}
		s.r = fresh
		store, ferr := a.loadSecrets(ctx, nil)
		if ferr != nil {
			return ferr
		}
		s.replaceStore(store)
		changes, needed, ferr := a.collectChanges(ctx, s, false, o.ForceProxy)
		if ferr != nil {
			return ferr
		}
		current, ferr := a.snapshotPlan(ctx, s, changes, time.Hour)
		if ferr != nil {
			return ferr
		}
		current.ForceProxy = o.ForceProxy
		noop, verifyErr := a.verifyApproval(approved, current, changes)
		if verifyErr != nil {
			return verifyErr
		}
		// Restrict saved-plan Proxy recreation to only the exact Servers whose
		// verified plan approved a Proxy replacement, permit downgrade only on
		// Servers whose approved plan planned a downgrade AND recorded the
		// exact approved source image in approved.ProxyImages.
		approvedProxyServers = map[string]bool{}
		approvedProxyDowngradeServers = map[string]bool{}
		approvedProxyImages = map[string]string{}
		for _, ch := range changes {
			if ch.Kind == "proxy" && ch.Action == plan.ActionReplace {
				approvedProxyServers[ch.Server] = true
				if img := approved.ProxyImages[ch.Server]; img != "" {
					approvedProxyImages[ch.Server] = img
				}
				for _, reason := range ch.Reasons {
					if strings.Contains(reason, "downgrade ") {
						if approved.ProxyImages[ch.Server] == "" {
							return stalePlan("approved plan lacks source proxy image for downgrade on %s", ch.Server)
						}
						approvedProxyDowngradeServers[ch.Server] = true
					}
				}
			}
		}
		deployNeeded = needed
		if noop {
			return nil
		}
		if err = a.hookFunc(ver, "deploy", nil)(ctx, "pre-connect", nil); err != nil {
			return err
		}
	}

	// Refuse before building: the runtime checks again.
	if err = a.refusePendingRotations(ctx, s.hosts, nil); err != nil {
		return err
	}
	if a.dest.Roles != nil {
		pd, e := a.newDeploy(s, nil, true)
		if e != nil {
			return e
		}
		pd.ForceProxy = o.ForceProxy
		if e = (deploy.Roles{}).Preflight(ctx, pd); e != nil {
			return e
		}
	}
	// Preview admission and mesh reconciliation mutate the Server. Verified
	// no-op plans returned above; start the operation before either mutation.
	if a.previewName != "" || a.cfg.Network.Mesh == "wireguard" {
		if err = beginOperation(ctx); err != nil {
			return err
		}
	}
	if a.previewName != "" {
		if err = a.admitPreview(ctx, s.hosts[0].Host, a.previewRecord(s)); err != nil {
			return err
		}
	}
	if err = a.meshRolesAddresses(ctx, s.hosts); err != nil {
		return err
	}
	// A migration cutover is decided (and its tokens resolved) before the
	// build; it stops the old stack only after build and ship (ADR 0012).
	s.hook = a.hookFunc(ver, "deploy", s.hosts)
	co, err := a.beginCutover(ctx, s, o.CutoverResume, o.CutoverAllowEmpty)
	if err != nil {
		return err
	}
	version := ver
	var images map[string]string
	// Build and Ship move the Version's image tags before the runtime has
	// anything to protect; a failure up to the rollout (which restores them
	// itself) must not leave the deployed Release's tags on a new build.
	// The held extra tags keep the old image alive (the containerd image
	// store deletes an image whose last tag moves) until the Release is
	// recorded or the tags are restored.
	preRollout := true
	shipAttempted := false
	pinned := false
	holdUncertain := false
	irreversible := false
	cleanupFailed := false
	committedHosts := map[string]bool{}
	restoreResults := map[string]bool{}
	hostDrops := map[string]func(remote.Host){}
	rolloutNeeded := deployNeeded && (o.Refresh || !co.deployed(ver))
	finalized := false

	pinOnce := func(ctx context.Context) error {
		if pinned || lock == nil {
			return nil
		}
		if perr := lock.PinCommit(ctx); perr != nil {
			return perr
		}
		pinned = true
		return nil
	}

	var (
		swarmPrev       *release.Release
		swarmPrevLoaded bool
	)
	prepareServerShip := func(ctx context.Context) error {
		if err := pinOnce(ctx); err != nil {
			return err
		}
		if deployNeeded && !o.SkipBuild {
			// On Swarm, release.json lives only on the manager (s.hosts[0]), so
			// read it once from the manager to hold and restore tags on workers too.
			if a.dest.Runtime == "swarm" && len(s.hosts) > 1 {
				prev, rerr := deploy.ReadRelease(ctx, s.hosts[0].Host, release.Dir(a.cfg.App, a.destName, ver)+"/release.json")
				if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					return fmt.Errorf("hold images for Release %s on %s: %w", ver, s.hosts[0].Name, rerr)
				}
				swarmPrev = prev
				swarmPrevLoaded = true
			}
			for _, h := range s.hosts {
				var (
					drop      func(remote.Host)
					uncertain bool
					herr      error
				)
				if swarmPrevLoaded {
					drop, uncertain, herr = deploy.HoldReleaseImages(ctx, h.Host, os.Stdout, h.Name, a.cfg.App, a.destName, ver, lock.Token, swarmPrev)
				} else {
					drop, uncertain, herr = deploy.HoldVersionImages(ctx, h.Host, os.Stdout, h.Name, a.cfg.App, a.destName, ver, lock.Token)
				}
				if drop != nil {
					hostDrops[h.Name] = drop
				}
				if herr != nil {
					if uncertain {
						holdUncertain = true
					} else {
						// Pre-tag/read-only refusal: drop any partial holds created on earlier hosts.
						for _, d := range hostDrops {
							d(nil)
						}
						hostDrops = map[string]func(remote.Host){}
					}
					return herr
				}
			}
		}
		// Mark image publication attempted ONLY after all holds succeeded.
		shipAttempted = true
		return nil
	}

	finalizePin = func(ctx context.Context) {
		if finalized {
			return
		}
		finalized = true
		allCommitted := !rolloutNeeded
		if rolloutNeeded {
			allCommitted = len(s.hosts) > 0
			for _, h := range s.hosts {
				if !committedHosts[h.Name] {
					allCommitted = false
					break
				}
			}
		}
		if allCommitted {
			for _, h := range s.hosts {
				if drop := hostDrops[h.Name]; drop != nil {
					drop(lock.Guard(remote.UnwrapHost(h.Host)))
				}
			}
			if pinned && lock != nil {
				if uerr := lock.UnpinCommit(context.WithoutCancel(ctx)); uerr != nil && err == nil {
					err = uerr
				}
			}
			return
		}
		allRestored := !holdUncertain
		var lockLost *deploy.LockLostError
		if preRollout && shipAttempted && deployNeeded {
			if !holdUncertain {
				if errors.As(err, &lockLost) {
					allRestored = false
				} else {
					for _, h := range s.hosts {
						// Atomically fence off any late forward ship command under the
						// Destination gate (confirming writers/ is empty and rotating
						// the lease token) before restoring tags or dropping holds.
						rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
						recHost, ok := lock.BeginRecovery(rctx, h.Host)
						rcancel()
						if !ok {
							allRestored = false
							continue
						}
						var restored bool
						if swarmPrevLoaded {
							restored = deploy.RestoreReleaseImages(ctx, recHost, os.Stdout, h.Name, a.cfg.App, a.destName, ver, swarmPrev)
						} else {
							restored = deploy.RestoreVersionImages(ctx, recHost, os.Stdout, h.Name, a.cfg.App, a.destName, ver)
						}
						if restored {
							if drop := hostDrops[h.Name]; drop != nil {
								drop(recHost)
							}
						} else {
							allRestored = false
						}
					}
				}
			}
		} else if !preRollout {
			for _, h := range s.hosts {
				if committedHosts[h.Name] || restoreResults[h.Name] {
					if drop := hostDrops[h.Name]; drop != nil {
						drop(lock.Guard(remote.UnwrapHost(h.Host)))
					}
				} else {
					allRestored = false
				}
			}
		} else if !holdUncertain {
			for _, h := range s.hosts {
				if drop := hostDrops[h.Name]; drop != nil {
					drop(lock.Guard(remote.UnwrapHost(h.Host)))
				}
			}
		}
		if pinned && lock != nil && !holdUncertain && !irreversible && allRestored && !cleanupFailed {
			if uerr := lock.UnpinCommit(context.WithoutCancel(ctx)); uerr != nil && err == nil {
				err = uerr
			}
		}
	}

	// When running `yoho deploy` (which skips planning), verify direct-ingress
	// readiness before building/shipping if removing an owned Cloudflare Tunnel
	// without --force so a mismatched retained Proxy fails before rollout.
	if !o.ShowPlan && approved == nil && !o.ForceProxy && a.proxyConfig().Tunnel == nil && composeNeedsProxy(s.r) {
		owner := proxy.TunnelOwner(a.cfg.App, a.destName)
		for _, h := range s.hosts {
			if !a.serverHasProxy(h.Name, s.r.Ext) {
				continue
			}
			st, terr := proxy.TunnelStatusOf(ctx, h.Host)
			if terr == nil && st.OwnedBy(owner) {
				if derr := proxy.CheckDirectIngressIfRunning(ctx, h.Host, a.proxyConfig()); derr != nil {
					return derr
				}
			}
		}
	}
	if rolloutNeeded {
		if images, err = a.buildAndShip(ctx, s, o, lock, prepareServerShip); err != nil {
			return err
		}
	}
	if co != nil {
		if err = co.recheck(ctx); err != nil {
			return err
		}
		if co.action == migrate.Skip {
			co = nil
		} else {
			// Verify shared Proxy compatibility and route availability across
			// all Destination Servers before stopping the old stack in
			// co.prepare or resuming an ingress switch in co.finish (even when
			// co.deployed(ver) skipped rollout). Skip when only the post-cutover
			// Hook remains pending (ADR 0012).
			if (rolloutNeeded || !co.j.PostCutoverPending) && composeNeedsProxy(s.r) {
				expectedRoutes, rerr := proxy.ProjectRoutes(a.cfg.App, a.destName, s.r.Project, s.r.Ext, a.dest.Runtime)
				if rerr != nil {
					return rerr
				}
				for _, h := range s.hosts {
					recreate := o.ForceProxy
					allowDown := o.ForceProxy
					expectedImg := ""
					if approved != nil {
						recreate = approvedProxyServers[h.Name]
						allowDown = recreate && approvedProxyDowngradeServers[h.Name]
						expectedImg = approvedProxyImages[h.Name]
					}
					bp, perr := proxy.PlanBoot(ctx, h.Host, a.proxyConfig(), proxy.BootOptions{
						SkipNetwork:    a.dest.Runtime == "swarm",
						Recreate:       recreate,
						AllowDowngrade: allowDown,
						ExpectedImage:  expectedImg,
					})
					if perr != nil {
						return perr
					}
					if !recreate && a.proxyConfig().Tunnel == nil {
						if derr := proxy.CheckDirectIngressIfRunning(ctx, h.Host, a.proxyConfig()); derr != nil {
							return derr
						}
					}
					if !rolloutNeeded && (bp.Create || bp.Need) {
						return fmt.Errorf("%s on %s is not ready (%s); cannot switch migration ingress without a rollout (run `yoho proxy boot` or redeploy)", proxy.ContainerName, h.Name, bp.Reason)
					}
					routes, lerr := proxy.List(ctx, h.Host)
					if errors.Is(lerr, proxy.ErrProxyStopped) {
						return fmt.Errorf("%s is stopped on %s (routes cannot be verified before migration cutover); run `yoho proxy boot` first", proxy.ContainerName, h.Name)
					} else if lerr != nil {
						return fmt.Errorf("verify Proxy routes on %s before migration cutover: %w", h.Name, lerr)
					}
					if rolloutNeeded && len(expectedRoutes) > 0 {
						byName := map[string]proxy.Route{}
						for _, rt := range routes {
							byName[rt.Service] = rt
						}
						keep := map[string]bool{}
						for _, want := range expectedRoutes {
							keep[want.Service] = true
							if rt, ok := byName[want.Service]; ok {
								if oerr := deploy.CheckRouteOwnership(ctx, h.Host, rt, a.cfg.App, a.destName); oerr != nil {
									return oerr
								}
							}
						}
						if cerr := proxy.CheckRouteConflicts(expectedRoutes, routes); cerr != nil {
							return cerr
						}
						gone := map[string]bool{}
						for _, rt := range deploy.StaleRoutes(routes, a.cfg.App, a.destName, keep) {
							gone[rt.Service] = true
						}
						if terr := proxy.CheckInheritedTLS(expectedRoutes, routes, gone); terr != nil {
							return fmt.Errorf("Server %s: %w", h.Name, terr)
						}
					}
					if !rolloutNeeded && len(expectedRoutes) > 0 {
						live := map[string]proxy.Route{}
						for _, rt := range routes {
							live[rt.Service] = rt
						}
						for _, want := range expectedRoutes {
							rt, ok := live[want.Service]
							if !ok || rt.State != "running" {
								state := "missing"
								if ok {
									state = "state " + rt.State
								}
								return fmt.Errorf("%s on %s route %s is not running (%s); cannot switch migration ingress without redeploying", proxy.ContainerName, h.Name, want.Service, state)
							}
							if oerr := deploy.CheckRouteOwnership(ctx, h.Host, rt, a.cfg.App, a.destName); oerr != nil {
								return oerr
							}
							if terr := deploy.CheckRouteTargetsAlive(ctx, h.Host, rt, a.dest.Runtime); terr != nil {
								return terr
							}
							if !routeMatchesDesired(rt, want) {
								return fmt.Errorf("%s on %s route %s bindings do not match the desired hosts/paths/TLS; redeploy before switching migration ingress", proxy.ContainerName, h.Name, want.Service)
							}
						}
					}
				}
			}
			if err = beginOperation(ctx); err != nil {
				return err
			}
			if err = co.prepare(ctx); err != nil {
				return err
			}
		}
	}
	var rel *release.Release
	if rolloutNeeded {
		// Ensure mutation pin is held even when --skip-build bypassed prepareServerShip.
		if err = pinOnce(ctx); err != nil {
			return co.failed(ctx, err)
		}
		d, derr := a.newDeploy(s, images, false)
		if derr != nil {
			return co.failed(ctx, derr)
		}
		d.Refreshed = o.Refresh
		if approved != nil {
			d.ForceProxy = len(approvedProxyServers) > 0
			d.ForceProxyServers = approvedProxyServers
			d.ForceProxyDowngradeServers = approvedProxyDowngradeServers
			d.ApprovedProxyImages = approvedProxyImages
		} else {
			d.ForceProxy = o.ForceProxy
		}
		if co != nil {
			d.Cutover = co.j.ID
		}
		d.PinCommit = pinOnce
		d.OnIrreversible = func() { irreversible = true }
		d.OnCommitted = func(server string) { committedHosts[server] = true }
		d.OnImageRestore = func(server string, ok bool) { restoreResults[server] = ok }
		d.OnCandidateCleanup = func(_ string, ok bool) {
			if !ok {
				cleanupFailed = true
			}
		}
		d.BeginRecovery = func(rctx context.Context, server string) (remote.Host, bool) {
			for _, h := range s.hosts {
				if h.Name == server {
					return lock.BeginRecovery(rctx, h.Host)
				}
			}
			return nil, false
		}
		if err = beginOperation(ctx); err != nil {
			return err
		}
		preRollout = false
		if rel, err = a.rollout(ctx, s, d, a.lockedRuntime()); err != nil {
			return co.failed(ctx, err)
		}
		version = rel.Version
		if co != nil {
			if err = co.recordDeploy(ctx, rel); err != nil {
				return co.failed(ctx, err)
			}
		}
	}
	if err = beginOperation(ctx); err != nil {
		return err
	}
	urls := a.urlsWithContext(ctx, s.r, s.hosts)
	if co == nil || !co.j.TunnelReconciled {
		tunnelURLs, terr := a.reconcileTunnel(ctx, s)
		if terr != nil {
			return co.failed(ctx, terr)
		}
		urls += tunnelURLs
		if co != nil {
			co.j.TunnelReconciled = true
			if err = co.j.Save(ctx, co.host.Host); err != nil {
				return co.failed(ctx, err)
			}
		}
	}

	if co != nil {
		if err = co.finish(ctx, rel); err != nil {
			return err
		}
	}
	// Finalize pin and hold tags BEFORE explicitly unlocking prior to Scheduled Jobs.
	finalizePin(ctx)
	if err != nil {
		return err
	}
	// Installing Scheduled Jobs takes the lock itself.
	err, lock = lock.Unlock(ctx), nil
	if err != nil {
		return err
	}
	if err = a.applySchedules(ctx, rawHosts, s.store); err != nil {
		u.Step("", "Scheduled Jobs").Fail(err, hintFor(err, "run `yoho schedule status`"))
		return &silentError{&jobsFailedError{err: err, app: a.cfg.App, dest: a.destName, version: version}}
	}
	if a.previewName != "" {
		p := a.previewRecord(s)
		u.Event("preview.up", "", map[string]any{"name": p.Name, "hosts": p.Hosts, "version": version})
	}
	u.Finished(nil, fmt.Sprintf("Deployed %s@%s to %s in %s%s", a.cfg.App, shortVersion(version), a.destName, time.Since(start).Round(100*time.Millisecond), urls))
	return nil
}

// deployLock takes the Destination lock for a deploy or apply (waiting
// with --lock-wait), as a step that shows the holder when it is refused.
func (a *app) deployLock(ctx context.Context, h plan.NamedHost, ver string) (*deploy.Lock, error) {
	command := "deploy"
	if a.dest.Migrate != nil {
		command = "deploy --cutover"
	}
	step := a.ui.Step(h.Name, "Acquire lock")
	lock, err := a.acquireLock(ctx, h.Host, deploy.LockInfo{Version: ver, Command: command})
	if err != nil {
		step.Fail(err, hintFor(err, "check that the Server is reachable"))
		return nil, &silentError{err}
	}
	step.Done()
	return lock, nil
}

// confirmPrecheck rejects an unconfirmable apply before connecting anywhere.
func (a *app) confirmPrecheck(o applyOptions) error {
	if o.PlanFile != "" {
		return nil
	}
	if o.AutoApprove {
		return nil
	}
	if a.g.json {
		return errors.New("--json requires --auto-approve (there is no one to confirm)")
	}
	if !isTTY() {
		return errors.New("refusing to apply without confirmation: stdin is not a terminal\nhint: pass --auto-approve")
	}
	return nil
}

// addCutoverFlags adds the migration cutover flags of deploy and apply.
func addCutoverFlags(c *cobra.Command, o *applyOptions) {
	c.Flags().BoolVar(&o.CutoverResume, "cutover-resume", false, "Continue an unfinished migration cutover from its journal")
	c.Flags().BoolVar(&o.CutoverAllowEmpty, "cutover-allow-empty", false, "Cut over even when migrate.stop matches no running container")
}

// jobsFailedError is returned when the rollout succeeded (the Release is
// live and recorded) but the requested Scheduled Jobs could not be
// installed or removed. The exit code stays non-zero; the final output and
// the jobs_failed event say the rollout itself was fine.
type jobsFailedError struct {
	err                error
	app, dest, version string
}

func (e *jobsFailedError) Error() string { return "Scheduled Jobs not installed: " + e.reason() }
func (e *jobsFailedError) Unwrap() error { return e.err }

func (e *jobsFailedError) reason() string { return firstLine(e.err.Error()) }

func (e *jobsFailedError) summary() string {
	return fmt.Sprintf("Deployed %s@%s to %s; Scheduled Jobs not installed: %s", e.app, shortVersion(e.version), e.dest, e.reason())
}

func (e *jobsFailedError) fields() map[string]any {
	return map[string]any{
		"rollout": "ok", "jobs": "failed", "app": e.app, "destination": e.dest,
		"version": e.version, "error": e.reason(),
	}
}

func (o applyOptions) validate() error {
	if o.Refresh && o.SkipBuild {
		return errors.New("--refresh cannot be used with --skip-build")
	}
	return nil
}

func addBuildFlags(c *cobra.Command, o *applyOptions) {
	c.Flags().BoolVar(&o.Refresh, "refresh", false, "Pull base images and rebuild without cache (build Services only; bump image-only Service tags explicitly)")
	c.Flags().BoolVar(&o.Scan, "scan", false, "Scan locally built images with Trivy or Grype before rollout (warnings only)")
	c.MarkFlagsMutuallyExclusive("refresh", "skip-build")
}

func planOutputError(err error) error {
	var silent *silentError
	var exit *exitError
	if errors.As(err, &exit) && exit.code == 15 {
		if errors.As(err, &silent) {
			return &silentError{errors.New(err.Error())}
		}
		return errors.New(err.Error())
	}
	return err
}

func (a *app) verifyApproval(approved, current *savedPlan, changes []plan.Change) (bool, error) {
	if err := approved.validate(a.cfg.App, a.destName, Version, time.Now()); err != nil {
		return false, err
	}
	if err := approved.compare(current); err != nil {
		return false, err
	}
	a.ui.Event("plan_verified", "Saved plan verified", map[string]any{"format_version": 1})
	noop := !ui.HasChanges(changes)
	if noop {
		a.ui.Finished(nil, "No changes; saved plan verified")
	}
	return noop, nil
}

// routeMatchesDesired reports whether a live kamal-proxy route matches want's
// literal hosts, path prefixes, and TLS setting (handling only kamal-proxy's
// catch-all display of "*" vs DesiredRoute's "").
func routeMatchesDesired(live, want proxy.Route) bool {
	if live.TLS != want.TLS {
		return false
	}
	normHosts := func(hs []string) []string {
		if len(hs) == 0 || (len(hs) == 1 && hs[0] == "") {
			return []string{"*"}
		}
		out := slices.Clone(hs)
		slices.Sort(out)
		return out
	}
	if !slices.Equal(normHosts(live.Hosts), normHosts(want.Hosts)) {
		return false
	}
	normPaths := func(ps []string) []string {
		if len(ps) == 0 {
			return []string{"/"}
		}
		out := make([]string, len(ps))
		for i, p := range ps {
			out[i] = "/" + strings.Trim(p, "/")
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(normPaths(live.PathPrefixes), normPaths(want.PathPrefixes))
}
