// Package deploy is the compose Runtime: it deploys an App to one Server as a
// compose project with a compiled, secret-free compose file, versioned
// secret files, release commands, Hooks, and zero-downtime Proxy cutover.
package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/yoho-build/yoho/internal/hooks"
	"github.com/yoho-build/yoho/internal/migrate"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// Compose implements plan.Runtime with `docker compose` on a single Server.
type Compose struct {
	// LockHeld means the caller owns the Destination lock through failure recovery.
	LockHeld bool
	// Rotating are generated keys the caller is rotating itself (secrets
	// rotate --generated); their pending generated/<KEY>.next does not
	// refuse the deploy. Any other pending rotation does.
	Rotating []string
}

var _ plan.Runtime = Compose{}

const defaultRetain = 5

// now is replaceable in tests.
var now = func() time.Time { return time.Now().UTC() }

func newRunner(d *plan.Deploy, composeFile string) *runner {
	s := d.Servers[0]
	out := d.Out
	if out == nil {
		out = io.Discard
	}
	return &runner{
		h: s.Host, out: out, server: s.Name, app: d.App, dest: d.Destination, registry: d.Registry,
		cc:                 composeCLI{project: release.ProjectName(d.App, d.Destination), dir: release.AppDir(d.App, d.Destination), file: composeFile},
		restart:            d.Restart,
		onService:          d.OnService,
		onIrreversible:     d.OnIrreversible,
		onCandidateCleanup: d.OnCandidateCleanup,
		beginRecovery:      d.BeginRecovery,
		proxy:              d.Proxy,
	}
}

// hook runs a Hook of a deploy or rollback of version. Every runtime Hook
// runs with the Destination lock held (taken here or by the caller).
func (Compose) hook(ctx context.Context, d *plan.Deploy, version, name string, extra map[string]string) error {
	return RunHook(ctx, d, version, name, extra)
}

// RunHook runs d.Hook (when set) for version with the runtime env: App,
// Destination, Version, Performer, YOHO_HOSTS of d.Servers and
// YOHO_LOCK=true. Runtimes call it only while the Destination lock is held.
func RunHook(ctx context.Context, d *plan.Deploy, version, name string, extra map[string]string) error {
	if d.Hook == nil {
		return nil
	}
	env := map[string]string{
		"YOHO_APP":             d.App,
		"YOHO_DESTINATION":     d.Destination,
		"YOHO_VERSION":         version,
		"YOHO_SERVICE_VERSION": d.App + "@" + version,
		"YOHO_PERFORMER":       d.Performer,
		"YOHO_HOSTS":           hooks.Hosts(d.Servers),
		"YOHO_LOCK":            hooks.LockHeld,
	}
	for k, v := range extra {
		env[k] = v
	}
	return d.Hook(ctx, name, env)
}

// ProxyRebootHook returns proxy.BootOptions.OnReboot running the
// pre/post-proxy-reboot Hooks for Server s (nil without Hooks).
func ProxyRebootHook(d *plan.Deploy, version string, s plan.NamedHost) func(context.Context, string) error {
	if d.Hook == nil {
		return nil
	}
	return func(ctx context.Context, name string) error {
		return RunHook(ctx, d, version, name, map[string]string{"YOHO_HOSTS": hooks.Hosts([]plan.NamedHost{s})})
	}
}

// needsProxy reports whether the Proxy (and the yoho network) must be up:
// proxied Services, or Services joining the yoho network themselves (e.g.
// cloudflared targeting http://yoho-proxy:80).
func needsProxy(plans []servicePlan) bool {
	return slices.ContainsFunc(plans, func(sp servicePlan) bool { return sp.proxied() || sp.ProxyNetwork })
}

// Deploy implements plan.Runtime.
func (c Compose) Deploy(ctx context.Context, d *plan.Deploy) (_ *release.Release, err error) {
	if err := validate(d); err != nil {
		return nil, err
	}
	start := now()
	srv := d.Servers[0]
	h := srv.Host
	dir := release.AppDir(d.App, d.Destination)
	relDir := release.Dir(d.App, d.Destination, d.Version)
	composeFile := path.Join(relDir, "compose.yaml")
	r := newRunner(d, composeFile)
	r.phase = "prepare-release"
	committed := false
	// Deferred first, so it runs last: a failed deploy must leave the
	// Version's image tags on the images the existing record names, because
	// Build and Ship already re-pointed them at the new build.
	defer func() {
		if err != nil && !committed {
			recHost, ok := recoveryHost(ctx, d, r.server, h)
			if !ok {
				if d.OnImageRestore != nil {
					d.OnImageRestore(r.server, false)
				}
				return
			}
			restored := RestoreVersionImages(ctx, recHost, r.out, r.server, d.App, d.Destination, d.Version)
			if d.OnImageRestore != nil {
				d.OnImageRestore(r.server, restored)
			}
		}
	}()
	defer func() {
		var failure *Failure
		if err != nil && !errors.As(err, &failure) && !isRefusal(err) {
			err = r.failure(ctx, err, "", nil)
		}
		err = AnnotatePoolExhausted(ctx, h, release.ProjectName(d.App, d.Destination), poolKnownNetworks(d), err)
	}()

	if !c.LockHeld {
		cmd := "deploy"
		if len(d.Restart) > 0 {
			cmd = "secrets rotate"
		}
		lock, err := AcquireLock(ctx, h, d.App, d.Destination, lockInfo(d, LockInfo{Performer: d.Performer, Version: d.Version, Command: cmd, Time: start, OperationID: d.OperationID}))
		if err != nil {
			return nil, err
		}
		defer func() {
			if uerr := lock.Unlock(ctx); uerr != nil && err == nil {
				err = uerr
			}
		}()
	}
	// Under the lock: deploy reads generated/<KEY>, which an interrupted
	// rotation left on the old value while the database may use the new.
	if err := CheckPendingRotations(ctx, h, d.App, d.Destination, c.Rotating); err != nil {
		return nil, err
	}
	if err := CheckRestartBase(ctx, h, d); err != nil {
		return nil, err
	}
	if b := d.RestartFrom; len(d.Restart) > 0 && b != nil {
		// A rotate changes secrets only: run the image the Release ran,
		// even if its tag was rebuilt since.
		if err := r.pinImages(ctx, b.Images, b.ImageIDs, b.Built, b.Version); err != nil {
			return nil, err
		}
	}

	// Read-only preflight must precede generated values, env/App files and
	// Release records as well as runtime operations. The route plan does not
	// depend on secrets, generation paths, or the Docker healthcheck version.
	logDriver, err := DockerLogDriver(ctx, h)
	if err != nil {
		return nil, err
	}
	preflightYAML, preflightPlans, err := compile(d, srv.Name, planGenDir, nil, planKey, "", logDriver)
	if err != nil {
		return nil, err
	}
	if err := checkOwnership(ctx, h, d.App, d.Destination, preflightPlans); err != nil {
		return nil, err
	}
	if !needsProxy(preflightPlans) {
		cur, cerr := loadCurrent(ctx, h, d.App, d.Destination)
		if cerr != nil {
			return nil, cerr
		}
		if anyProxyDeclared(preflightPlans, cur) {
			if _, lerr := proxy.List(ctx, h); lerr != nil {
				return nil, fmt.Errorf("verify Proxy routes on Server %s before changing the App: %w", h.Name(), lerr)
			}
		}
	} else {
		recreate, allowDown := d.ShouldForceProxy(srv.Name)
		if _, err := proxy.PlanBoot(ctx, h, d.Proxy, proxy.BootOptions{
			Recreate:       recreate,
			AllowDowngrade: allowDown,
			ExpectedImage:  d.ApprovedProxyImage(srv.Name),
		}); err != nil {
			return nil, err
		}
	}
	if err := checkStoppedProxy(ctx, h, d.App, d.Destination, preflightPlans); err != nil {
		return nil, err
	}
	curSubnet, hasCurrent, err := currentSubnet(ctx, h, d.App, d.Destination)
	if err != nil {
		return nil, err
	}
	if err := checkSubnetChange(release.ProjectName(d.App, d.Destination), preflightYAML, curSubnet, hasCurrent); err != nil {
		return nil, err
	}

	// Refresh must not replace unchanged image-only Proxy candidates. A
	// normal deploy stages every proxied Service, even with the same tag.
	// Keep normal convergence for explicitly changed or missing Services.
	if d.Refreshed {
		changes, err := c.Diff(ctx, d)
		if err != nil {
			return nil, err
		}
		r.skip = refreshSkippedServices(changes, d.Built, d.App, d.Destination)
	}

	j, err := migrate.ReadJournal(ctx, h, d.App, d.Destination)
	if err != nil {
		return nil, err
	}
	if j != nil {
		if err := migrate.RestoreRetired(ctx, h, j); err != nil {
			return nil, err
		}
	}

	r.logf("preparing release %s", d.Version)
	if err := h.Run(ctx, remote.Cmd{Script: "set -eu\numask 077\nmkdir -p " + remote.QuoteArgs(dir, path.Join(dir, "releases"), path.Join(dir, "secrets"), path.Join(dir, "generated"), relDir)}); err != nil {
		return nil, fmt.Errorf("prepare %s: %w", dir, err)
	}
	key, err := ensureHMACKey(ctx, h, dir)
	if err != nil {
		return nil, err
	}
	kinds, err := generatedDecls(d)
	if err != nil {
		return nil, err
	}
	generated, err := ensureGenerated(ctx, h, dir, kinds)
	if err != nil {
		return nil, err
	}
	svcSecrets, err := serviceSecrets(d, generated, r.logf)
	if err != nil {
		return nil, err
	}
	for _, v := range generated {
		r.secretVals = append(r.secretVals, v)
	}
	for _, m := range svcSecrets {
		for _, v := range m {
			r.secretVals = append(r.secretVals, v)
		}
	}

	generation := start.Format("20060102T150405Z") + "-" + d.Version
	genDir := release.SecretsDir(d.App, d.Destination, generation)
	asEnv := map[string]bool{}
	for svc, ext := range d.Ext {
		asEnv[svc] = ext.SecretsAsEnv
	}
	r.logf("writing secrets generation %s", generation)
	if err := writeSecrets(ctx, h, genDir, svcSecrets, asEnv); err != nil {
		return nil, err
	}

	appFileHashes, err := shipAppFiles(ctx, h, d, r.logf)
	if err != nil {
		return nil, err
	}
	composeYAML, plans, err := compile(d, srv.Name, genDir, svcSecrets, key, DockerServerVersion(ctx, h), logDriver)
	if err != nil {
		return nil, err
	}
	// Redeploying an unchanged Version (e.g. after rotating secrets) reuses
	// the Release directory. Keep the deployed record to restore if this
	// attempt fails, so rollback and plan still see the working config.
	prevFiles, err := snapshotRelease(ctx, h, relDir)
	if err != nil {
		return nil, err
	}
	if err := writeReleaseFiles(ctx, h, relDir, composeYAML, plans); err != nil {
		if prevFiles != nil {
			recHost, ok := recoveryHost(ctx, d, r.server, h)
			if !ok || !restoreRelease(ctx, recHost, relDir, prevFiles, r.logf) {
				if d.OnCandidateCleanup != nil {
					d.OnCandidateCleanup(r.server, false)
				}
			}
		}
		return nil, err
	}

	rel := &release.Release{
		Roles: d.Roles.Roles, Connections: d.Roles.Connections, GeneratedOwners: d.GeneratedOwners,
		OperationID: d.OperationID,
		App:         d.App, Destination: d.Destination, Server: srv.Name, Version: d.Version,
		Runtime: "compose", Role: "all", DeployedAt: start, Performer: d.Performer,
		Images: map[string]string{}, SecretsGeneration: generation, Files: appFileHashes,
		Secrets:       secretAudit(d, svcSecrets, generated, key),
		ComposeSHA256: sha256Hex(composeYAML), Status: "failed", Cutover: d.Cutover, Refreshed: d.Refreshed,
	}
	routes, routeErr := ProxyRouteRecord(d)
	if routeErr != nil {
		return nil, routeErr
	}
	rel.ProxyRoutes = routes
	for _, sp := range plans {
		if sp.Image != "" {
			rel.Images[sp.Name] = sp.Image
		}
	}
	rel.Built = BuiltServices(d.Built, rel.Images)
	defer func() {
		switch {
		case err == nil || committed:
		case prevFiles != nil:
			recHost, ok := recoveryHost(ctx, d, r.server, h)
			if !ok || !restoreRelease(ctx, recHost, relDir, prevFiles, r.logf) {
				if d.OnCandidateCleanup != nil {
					d.OnCandidateCleanup(r.server, false)
				}
			}
		default:
			// Best effort: keep a record of the failed attempt through the
			// recovery token (skip if forward writers have not confirmed exit).
			if recHost, ok := recoveryHost(ctx, d, r.server, h); ok {
				_ = writeJSON(context.WithoutCancel(ctx), recHost, path.Join(relDir, "release.json"), rel)
			}
		}
	}()

	// Stopped Services stay down (ADR 0021); plan.json keeps their replicas.
	if plans, err = enforceStopped(ctx, r, plans); err != nil {
		return nil, err
	}
	for _, sp := range plans {
		r.report(ctx, sp.Name, "unchanged")
		f := r.fact(sp.Name)
		if sp.proxied() {
			f.ProxyRoute = "not-attempted"
		}
	}
	r.phase = "pre-deploy"
	if err := c.hook(ctx, d, d.Version, "pre-deploy", nil); err != nil {
		return nil, err
	}
	if needsProxy(plans) {
		r.phase = "proxy-boot"
		recreate, allowDown := d.ShouldForceProxy(srv.Name)
		if err := proxy.BootWith(ctx, h, d.Proxy, r.out, proxy.BootOptions{
			OnReboot:       ProxyRebootHook(d, d.Version, srv),
			Recreate:       recreate,
			AllowDowngrade: allowDown,
			ExpectedImage:  d.ApprovedProxyImage(srv.Name),
		}); err != nil {
			return nil, err
		}
		if err := ensureScopedNetwork(ctx, h, d); err != nil {
			return nil, err
		}
	}
	r.phase = "pre-app-boot"
	if err := c.hook(ctx, d, d.Version, "pre-app-boot", nil); err != nil {
		return nil, err
	}
	if len(d.Restart) == 0 && !d.SkipReleaseCommands {
		if err := r.startDependencies(ctx, plans); err != nil {
			return nil, err
		}
		if err := r.releaseCommands(ctx, plans); err != nil {
			return nil, err
		}
	}
	if err := r.cutover(ctx, plans); err != nil {
		return nil, err
	}
	r.removeStaleRoutes(ctx, plans)

	rel.Status = "deployed"
	rel.ImageIDs = imageIDs(ctx, h, r.cc.project, rel.Images)
	r.phase = "record-release"
	if err := c.finish(ctx, d, r, rel); err != nil {
		return nil, err
	}
	committed = true
	if d.OnCommitted != nil {
		d.OnCommitted(r.server)
	}
	r.phase = "post-app-boot"
	if err := c.hook(ctx, d, d.Version, "post-app-boot", nil); err != nil {
		return rel, err
	}
	pruneImages(ctx, r, d)
	runtime := int(now().Sub(start).Round(time.Second) / time.Second)
	r.phase = "post-deploy"
	if err := c.hook(ctx, d, d.Version, "post-deploy", map[string]string{"YOHO_RUNTIME": strconv.Itoa(runtime)}); err != nil {
		return rel, err
	}
	r.logf("deployed %s in %ds", d.Version, runtime)
	return rel, nil
}

// finish records the Release, points `current` at it and prunes.
func (c Compose) finish(ctx context.Context, d *plan.Deploy, r *runner, rel *release.Release) error {
	if d.PinCommit != nil {
		if err := d.PinCommit(ctx); err != nil {
			return err
		}
	}
	rel.OperationID = d.OperationID
	dir := release.AppDir(d.App, d.Destination)
	if err := writeJSON(ctx, r.h, path.Join(release.Dir(d.App, d.Destination, rel.Version), "release.json"), rel); err != nil {
		return err
	}
	if err := r.h.Run(ctx, remote.Cmd{Script: "ln -sfn " + remote.Quote("releases/"+rel.Version) + " " + remote.Quote(path.Join(dir, "current"))}); err != nil {
		return fmt.Errorf("update current release: %w", err)
	}
	if err := prune(ctx, r, d, rel.Version); err != nil {
		r.logf("warning: pruning old releases failed: %v", err)
	}
	return nil
}

func writeReleaseFiles(ctx context.Context, h remote.Host, relDir string, composeYAML []byte, plans []servicePlan) error {
	if err := h.WriteFile(ctx, path.Join(relDir, "compose.yaml"), composeYAML, 0o600, false); err != nil {
		return fmt.Errorf("write compose.yaml: %w", err)
	}
	if err := h.WriteFile(ctx, path.Join(relDir, "compose_sha256"), []byte(sha256Hex(composeYAML)+"\n"), 0o600, false); err != nil {
		return fmt.Errorf("write compose_sha256: %w", err)
	}
	return writeJSON(ctx, h, path.Join(relDir, "plan.json"), plans)
}

// releaseFiles are the files of a Release directory that a redeploy of the
// same Version rewrites.
var releaseFiles = []string{"compose.yaml", "compose_sha256", "plan.json", "release.json"}

// snapshotRelease returns the files of relDir when it holds a Release that
// is not a failed attempt, else nil. If an existing non-failed Release cannot
// be snapshotted completely (e.g. transient read error on compose.yaml), it
// returns an error so callers refuse to overwrite the Release before recovery
// can be guaranteed.
func snapshotRelease(ctx context.Context, h remote.Host, relDir string) (map[string][]byte, error) {
	rel, err := readRelease(ctx, h, path.Join(relDir, "release.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("snapshot existing Release %s: %w", relDir, err)
	}
	if rel.Status == "failed" {
		return nil, nil
	}
	snap := map[string][]byte{}
	for _, f := range releaseFiles {
		b, rerr := h.ReadFile(ctx, path.Join(relDir, f), false)
		if rerr != nil {
			// compose_sha256 and plan.json did not exist in older Releases;
			// missing ones are allowed, but any real read failure aborts.
			if (f == "compose_sha256" || f == "plan.json") && errors.Is(rerr, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("snapshot existing Release %s (%s): %w", relDir, f, rerr)
		}
		snap[f] = b
	}
	return snap, nil
}

func recoveryHost(ctx context.Context, d *plan.Deploy, server string, fallback remote.Host) (remote.Host, bool) {
	if d != nil && d.BeginRecovery != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return d.BeginRecovery(rctx, server)
	}
	return fallback, true
}

// restoreRelease writes a snapshotRelease back after a failed redeploy.
// Best effort: the deploy error is what the operator needs to see. Reports
// whether every snapshotted file was written back.
func restoreRelease(ctx context.Context, h remote.Host, relDir string, snap map[string][]byte, logf func(string, ...any)) bool {
	if snap == nil {
		return false
	}
	ctx = context.WithoutCancel(ctx)
	for _, f := range releaseFiles {
		b, ok := snap[f]
		if !ok {
			continue
		}
		if err := h.WriteFile(ctx, path.Join(relDir, f), b, 0o600, false); err != nil {
			logf("warning: could not restore %s of Release %s: %v", f, path.Base(relDir), err)
			return false
		}
	}
	logf("kept the previous record of Release %s", path.Base(relDir))
	return true
}

func writeJSON(ctx context.Context, h remote.Host, p string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := h.WriteFile(ctx, p, append(b, '\n'), 0o600, false); err != nil {
		return fmt.Errorf("write %s: %w", path.Base(p), err)
	}
	return nil
}

// Rollback implements plan.Runtime: it redeploys a retained Release's
// images and compiled compose through the same zero-downtime cutover. No
// build, no release_command. Its Services read the current Release's
// secret values (a new generation in the Release's layout), unless
// d.RollbackReleaseSecrets runs its own generation.
func (c Compose) Rollback(ctx context.Context, d *plan.Deploy, version string) (_ *release.Release, err error) {
	if len(d.Servers) != 1 || d.Servers[0].Host == nil {
		return nil, fmt.Errorf("compose runtime rolls back exactly one Server, destination %s has %d", d.Destination, len(d.Servers))
	}
	if !versionRe.MatchString(version) {
		return nil, fmt.Errorf("invalid version %q", version)
	}
	start := now()
	srv := d.Servers[0]
	h := srv.Host
	dir := release.AppDir(d.App, d.Destination)
	relDir := release.Dir(d.App, d.Destination, version)
	composeFile := path.Join(relDir, "compose.yaml")
	r := newRunner(d, composeFile)
	r.phase = "prepare-release"
	defer func() {
		var failure *Failure
		if err != nil && !errors.As(err, &failure) && !isRefusal(err) {
			err = r.failure(ctx, err, "", nil)
		}
	}()

	if !c.LockHeld {
		lock, err := AcquireLock(ctx, h, d.App, d.Destination, lockInfo(d, LockInfo{Performer: d.Performer, Version: version, Command: "rollback", Time: start, OperationID: d.OperationID}))
		if err != nil {
			return nil, err
		}
		defer func() {
			if uerr := lock.Unlock(ctx); uerr != nil && err == nil {
				err = uerr
			}
		}()
	}
	if err := CheckPendingRotations(ctx, h, d.App, d.Destination, nil); err != nil {
		return nil, err
	}

	rel, err := readRelease(ctx, h, path.Join(relDir, "release.json"))
	if err != nil {
		return nil, fmt.Errorf("release %s not found on %s: %w", version, srv.Name, err)
	}
	composeYAML, err := h.ReadFile(ctx, composeFile, false)
	if err != nil {
		return nil, fmt.Errorf("release %s has no compose.yaml: %w", version, err)
	}
	if rel.ComposeSHA256 != "" && sha256Hex(composeYAML) != rel.ComposeSHA256 {
		return nil, fmt.Errorf("release %s: compose.yaml does not match its recorded sha256", version)
	}
	baseYAML, baseGen, err := BaseCompose(ctx, h, d.App, d.Destination, rel, composeYAML)
	if err != nil {
		return nil, err
	}
	if d.Scoped != nil {
		if d.Scoped.Vet == nil {
			return nil, errors.New("scoped rollback without a Release check")
		}
		// The Gate recorded the file as first deployed.
		if err := d.Scoped.Vet(baseYAML, VetCopy(rel)); err != nil {
			return nil, err
		}
	}
	planJSON, err := h.ReadFile(ctx, path.Join(relDir, "plan.json"), false)
	if err != nil {
		return nil, fmt.Errorf("release %s has no plan.json: %w", version, err)
	}
	var plans []servicePlan
	if err := json.Unmarshal(planJSON, &plans); err != nil {
		return nil, fmt.Errorf("release %s: bad plan.json: %w", version, err)
	}
	for _, sp := range plans {
		if sp.Proxy != nil {
			if err := sp.Proxy.Validate(); err != nil {
				return nil, fmt.Errorf("release %s: service %s: %w", version, sp.Name, err)
			}
		}
		if sp.Check != nil {
			if err := sp.Check.Validate(); err != nil {
				return nil, fmt.Errorf("release %s: service %s: %w", version, sp.Name, err)
			}
		}
	}
	if err := recoverReadinessPlans(plans, composeYAML); err != nil {
		return nil, fmt.Errorf("release %s: readiness metadata: %w", version, err)
	}
	if err := checkOwnership(ctx, h, d.App, d.Destination, plans); err != nil {
		return nil, err
	}
	if needsProxy(plans) {
		recreate, allowDown := d.ShouldForceProxy(srv.Name)
		if _, err := proxy.PlanBoot(ctx, h, d.Proxy, proxy.BootOptions{
			Recreate:       recreate,
			AllowDowngrade: allowDown,
			ExpectedImage:  d.ApprovedProxyImage(srv.Name),
		}); err != nil {
			return nil, err
		}
	}
	if err := checkStoppedProxy(ctx, h, d.App, d.Destination, plans); err != nil {
		return nil, err
	}
	for _, f := range rel.Files {
		if err := h.Run(ctx, remote.Cmd{Script: "test -d " + remote.Quote(path.Join(dir, "files", f)), ReadOnly: true}); err != nil {
			return nil, fmt.Errorf("release %s: App files %s are gone", version, f)
		}
	}
	prev, _ := h.Output(ctx, remote.Cmd{Script: "readlink " + remote.Quote(path.Join(dir, "current")) + " 2>/dev/null || true", ReadOnly: true})
	prevVersion := path.Base(strings.TrimSpace(prev))

	r.phase = "pre-deploy"
	if err := c.hook(ctx, d, version, "pre-deploy", nil); err != nil {
		return nil, err
	}
	// Stopped Services stay down through a rollback too (ADR 0021).
	if plans, err = enforceStopped(ctx, r, plans); err != nil {
		return nil, err
	}
	r.phase = "prepare-release"
	if d.RollbackReleaseSecrets && baseGen != "" {
		if err := h.Run(ctx, remote.Cmd{Script: "test -d " + remote.Quote(release.SecretsDir(d.App, d.Destination, baseGen)), ReadOnly: true}); err != nil {
			return nil, fmt.Errorf("release %s: secrets generation %s is gone", version, baseGen)
		}
	}
	sec, err := planRollbackSecrets(ctx, h, d.App, d.Destination, rel, composeYAML, baseYAML, baseGen, d.RollbackReleaseSecrets, start.Format("20060102T150405Z")+"-"+version)
	if err != nil {
		return nil, err
	}
	if sec.gen != "" && sec.gen != baseGen {
		if err := h.Run(ctx, remote.Cmd{Script: "test -d " + remote.Quote(release.SecretsDir(d.App, d.Destination, sec.gen)), ReadOnly: true}); err != nil {
			return nil, fmt.Errorf("release %s: secrets generation %s is gone", version, sec.gen)
		}
	}
	r.secretVals = append(r.secretVals, sec.values...)
	if sec.write {
		// Keep the record to restore if this rollback fails.
		snap, serr := snapshotRelease(ctx, h, relDir)
		if serr != nil {
			return nil, serr
		}
		defer func() {
			if err != nil && snap != nil {
				recHost, ok := recoveryHost(ctx, d, r.server, h)
				if !ok || !restoreRelease(ctx, recHost, relDir, snap, r.logf) {
					if d.OnCandidateCleanup != nil {
						d.OnCandidateCleanup(r.server, false)
					}
				}
			}
		}()
		if err := writeRollbackFiles(ctx, h, relDir, sec); err != nil {
			return nil, err
		}
	}
	r.logf("%s", sec.describe(version))

	r.logf("rolling back to %s (volumes, data and migrations are not reverted)", version)
	// Retained values can differ from today's secrets. Do not print arbitrary
	// container text without a complete redaction inventory.
	r.omitDiagnosticText = rel.SecretsGeneration != "" || len(rel.Secrets) > 0
	if err := r.pinImages(ctx, rel.Images, rel.ImageIDs, rel.Built, version); err != nil {
		return nil, err
	}
	if needsProxy(plans) {
		r.phase = "proxy-boot"
		recreate, allowDown := d.ShouldForceProxy(srv.Name)
		if err := proxy.BootWith(ctx, h, d.Proxy, r.out, proxy.BootOptions{
			OnReboot:       ProxyRebootHook(d, version, srv),
			Recreate:       recreate,
			AllowDowngrade: allowDown,
			ExpectedImage:  d.ApprovedProxyImage(srv.Name),
		}); err != nil {
			return nil, err
		}
		if err := ensureScopedNetwork(ctx, h, d); err != nil {
			return nil, err
		}
	}
	r.phase = "pre-app-boot"
	if err := c.hook(ctx, d, version, "pre-app-boot", nil); err != nil {
		return nil, err
	}
	if err := r.cutover(ctx, plans); err != nil {
		return nil, err
	}
	r.removeStaleRoutes(ctx, plans)

	if prevVersion != "" && prevVersion != "." && prevVersion != version {
		prevPath := path.Join(release.Dir(d.App, d.Destination, prevVersion), "release.json")
		if pr, err := readRelease(ctx, h, prevPath); err == nil {
			pr.Status = "rolled_back"
			_ = writeJSON(ctx, h, prevPath, pr)
		}
	}
	// The rolled-back-to Release becomes the newest, so pruning keeps it.
	rel.Status = "deployed"
	rel.DeployedAt = start
	rel.Performer = d.Performer
	sec.record(rel)
	r.phase = "record-release"
	if err := c.finish(ctx, d, r, rel); err != nil {
		return nil, err
	}
	if d.OnCommitted != nil {
		d.OnCommitted(r.server)
	}
	r.phase = "post-app-boot"
	if err := c.hook(ctx, d, version, "post-app-boot", nil); err != nil {
		return rel, err
	}
	r.phase = "post-deploy"
	secs := int(now().Sub(start).Round(time.Second) / time.Second)
	if err := c.hook(ctx, d, version, "post-deploy", map[string]string{"YOHO_RUNTIME": strconv.Itoa(secs)}); err != nil {
		return rel, err
	}
	r.logf("rolled back to %s", version)
	return rel, nil
}

// Releases implements plan.Runtime: Releases on the first Server, newest first.
func (Compose) Releases(ctx context.Context, d *plan.Deploy) ([]release.Release, error) {
	if len(d.Servers) == 0 || d.Servers[0].Host == nil {
		return nil, errors.New("no Server")
	}
	return listReleases(ctx, d.Servers[0].Host, d.App, d.Destination)
}

// recoverReadinessPlans handles Releases written before job classification was
// saved. Only the retained compiled Compose is consulted, never local config.
func recoverReadinessPlans(plans []servicePlan, composeYAML []byte) error {
	if !slices.ContainsFunc(plans, func(sp servicePlan) bool { return sp.CompletedSuccessfully == nil }) {
		return validateReadinessPlans(plans)
	}
	var saved struct {
		Services map[string]struct {
			DependsOn any `yaml:"depends_on"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(composeYAML, &saved); err != nil {
		return err
	}
	present := map[string]bool{}
	for _, sp := range plans {
		present[sp.Name] = true
	}
	for i := range plans {
		sp := &plans[i]
		if sp.CompletedSuccessfully != nil {
			continue
		}
		svc, ok := saved.Services[sp.Name]
		if !ok {
			return fmt.Errorf("Service %s missing from saved Compose", sp.Name)
		}
		deps, _ := svc.DependsOn.(map[string]any)
		kept := make([]string, 0, len(sp.DependsOn))
		for _, name := range sp.DependsOn {
			edge, _ := deps[name].(map[string]any)
			if !present[name] && edge["required"] == false {
				continue
			}
			kept = append(kept, name)
		}
		sp.DependsOn = kept
		sp.CompletedDependencies = nil
		for _, name := range sortedKeys(deps) {
			edge, _ := deps[name].(map[string]any)
			if !present[name] && edge["required"] == false {
				continue
			}
			if edge["condition"] == "service_completed_successfully" {
				sp.CompletedDependencies = append(sp.CompletedDependencies, name)
			}
		}
	}
	jobs := map[string]bool{}
	for _, sp := range plans {
		if sp.Replicas == 0 {
			continue
		}
		for _, dep := range sp.CompletedDependencies {
			jobs[dep] = true
		}
	}
	for i := range plans {
		if plans[i].CompletedSuccessfully == nil {
			completed := jobs[plans[i].Name]
			plans[i].CompletedSuccessfully = &completed
		}
	}
	return validateReadinessPlans(plans)
}

func readRelease(ctx context.Context, h remote.Host, p string) (*release.Release, error) {
	b, err := h.ReadFile(ctx, p, false)
	if err != nil {
		return nil, err
	}
	var rel release.Release
	if err := json.Unmarshal(b, &rel); err != nil {
		return nil, fmt.Errorf("parse %s: %w", p, err)
	}
	return &rel, nil
}

func listReleases(ctx context.Context, h remote.Host, app, dest string) ([]release.Release, error) {
	relRoot := path.Join(release.AppDir(app, dest), "releases")
	out, err := h.Output(ctx, remote.Cmd{Script: "for f in " + remote.Quote(relRoot) + "/*/release.json; do [ -f \"$f\" ] && cat \"$f\"; done; true"})
	if err != nil {
		return nil, fmt.Errorf("list releases: %w", err)
	}
	var rels []release.Release
	dec := json.NewDecoder(strings.NewReader(out))
	for dec.More() {
		var rel release.Release
		if err := dec.Decode(&rel); err != nil {
			return nil, fmt.Errorf("parse releases: %w", err)
		}
		rels = append(rels, rel)
	}
	slices.SortStableFunc(rels, func(a, b release.Release) int { return b.DeployedAt.Compare(a.DeployedAt) })
	return rels, nil
}

// prune keeps the newest RetainReleases successful Releases (always current,
// plus the newest failed record; see RetainedReleases) and the
// secrets generations and App files they use or that existing containers
// still mount.
func prune(ctx context.Context, r *runner, d *plan.Deploy, current string) error {
	r.logf("checking old releases")
	retain := d.RetainReleases
	if retain <= 0 {
		retain = defaultRetain
	}
	rels, err := listReleases(ctx, r.h, d.App, d.Destination)
	if err != nil {
		return err
	}
	dir := release.AppDir(d.App, d.Destination)
	keepGen := map[string]bool{}
	keepFiles := map[string]bool{}
	var drop []string
	retained := RetainedReleases(rels, retain, current)
	for _, rel := range rels {
		if retained[rel.Version] {
			keepGen[rel.SecretsGeneration], keepGen[rel.BaseSecretsGeneration] = true, true
			for _, f := range rel.Files {
				keepFiles[f] = true
			}
			continue
		}
		drop = append(drop, path.Join(dir, "releases", rel.Version))
	}

	// Containers not recreated by later deploys still bind-mount older
	// generations; deleting those would break their next restart.
	mounts, err := r.h.Output(ctx, remote.Cmd{Script: "ids=$(docker ps -aq --filter " + remote.Quote("label=com.docker.compose.project="+r.cc.project) + ")\n" +
		`[ -z "$ids" ] || docker inspect -f '{{range .Mounts}}{{.Source}}{{"\n"}}{{end}}' $ids`})
	if err != nil {
		return err
	}
	// The generation scoped deploys read stays until the next push.
	src, err := r.h.Output(ctx, remote.Cmd{Script: "cat " + remote.Quote(release.AccessSecretsFile(d.App, d.Destination)) + " 2>/dev/null || true"})
	if err != nil {
		return err
	}
	if g := strings.TrimSpace(src); g != "" {
		keepGen[g] = true
	}
	secretsRoot := path.Join(dir, "secrets") + "/"
	filesRoot := path.Join(dir, "files") + "/"
	for _, m := range lines(mounts) {
		if rest, ok := strings.CutPrefix(m, secretsRoot); ok {
			gen, _, _ := strings.Cut(rest, "/")
			keepGen[gen] = true
		}
		if rest, ok := strings.CutPrefix(m, filesRoot); ok {
			f, _, _ := strings.Cut(rest, "/")
			keepFiles[f] = true
		}
	}
	// macOS ls colors names when CLICOLOR_FORCE is set, even if stdout is not
	// a terminal. An empty assignment does not turn that off; unset it.
	gens, err := r.h.Output(ctx, remote.Cmd{Script: "env -u CLICOLOR_FORCE -u CLICOLOR ls -1 " + remote.Quote(path.Join(dir, "secrets")) + " 2>/dev/null || true"})
	if err != nil {
		return err
	}
	for _, g := range lines(gens) {
		if !keepGen[g] {
			drop = append(drop, path.Join(dir, "secrets", g))
		}
	}
	files, err := r.h.Output(ctx, remote.Cmd{Script: "for f in " + remote.Quote(path.Join(dir, "files")) + "/* " + remote.Quote(path.Join(dir, "files")) + "/.upload.*; do [ -d \"$f\" ] && echo \"${f##*/}\"; done; true"})
	if err != nil {
		return err
	}
	for _, f := range lines(files) {
		if !keepFiles[f] {
			drop = append(drop, path.Join(dir, "files", f))
		}
	}
	if len(drop) == 0 {
		return nil
	}
	r.logf("pruning %d old release/secrets/files director(ies)", len(drop))
	return r.h.Run(ctx, remote.Cmd{Script: "rm -rf " + remote.QuoteArgs(drop...)})
}

func refreshSkippedServices(changes []plan.Change, built []string, app, destination string) map[string]bool {
	skip := map[string]bool{}
	for _, change := range changes {
		if change.Kind == "service" && change.Action == plan.ActionNoop && !slices.Contains(built, change.Name) {
			skip[change.Name] = true
		}
	}
	// A route repair still needs candidates even if its Service is unchanged.
	for _, change := range changes {
		if change.Kind == "route" && change.Action != plan.ActionNoop {
			for name := range skip {
				if change.Name == RouteName(app, destination, name) {
					delete(skip, name)
				}
			}
		}
	}
	return skip
}
