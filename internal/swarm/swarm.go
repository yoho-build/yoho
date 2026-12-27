// Package swarm is the Swarm Runtime (ADR 0007): it deploys an App as a
// `docker stack deploy` stack from the manager (the Destination's first
// Server). Swarm's start-first rolling update owns the cutover; the Proxy
// routes to the stable service VIP (or to tasks with x-yoho.strict_drain).
//
// Differences from the compose runtime:
//   - secrets are Swarm secrets named <stack>_<NAME>_<hash8> (immutable,
//     content-addressed), mounted at /run/secrets/<NAME> with <NAME>_FILE;
//   - Stateful Services update stop-first and are pinned with a
//     node.hostname placement constraint to the first Server;
//   - release_command runs as a one-off replicated-job service in a separate
//     stack (<stack>-release) that joins the main stack's networks, volumes
//     and secrets, so it sees exactly what the Service will;
//   - the Proxy (kamal-proxy) runs on every node. The attachable overlay
//     network `yoho` is cluster-wide; each node's `yoho-proxy` container
//     joins it and routes to the service VIP, so DNS can point at any node.
package swarm

import (
	"bytes"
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

	"github.com/yoho-build/yoho/internal/deploy"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/secrets"
	"github.com/yoho-build/yoho/internal/ui"
)

// Runtime implements plan.Runtime with Docker Swarm.
type Runtime struct {
	// LockHeld means the caller owns the Destination lock (it took it
	// before building).
	LockHeld bool
}

var _ plan.Runtime = Runtime{}

const defaultRetain = 5

// Replaceable in tests.
var (
	now             = func() time.Time { return time.Now().UTC() }
	pollInterval    = 2 * time.Second
	convergeTimeout = 15 * time.Minute
	releaseTimeout  = 30 * time.Minute
)

// stackLabel is set by docker stack deploy on every object of a stack.
const stackLabel = "com.docker.stack.namespace"

// ReleaseStack is the stack running release_command jobs of stack.
func ReleaseStack(stack string) string { return stack + "-release" }

type runner struct {
	onService func(context.Context, string, string)
	reported  map[string]string
	h         remote.Host
	out       io.Writer
	server    string
	app, dest string
	stack     string
	dir       string // App Destination dir on the manager
	// secretVals are the secret values of this run; command output and task
	// errors embedded in returned errors are redacted with them (d.Out is
	// already redacted, errors are not).
	secretVals []string
}

func (r *runner) setSecrets(svcSecrets map[string]map[string]string) {
	for _, m := range svcSecrets {
		for _, v := range m {
			r.secretVals = append(r.secretVals, v)
		}
	}
}

// redact masks secret values in remote output before it joins an error.
func (r *runner) redact(s string) string {
	if len(r.secretVals) == 0 || s == "" {
		return s
	}
	var b bytes.Buffer
	w := secrets.NewDiagnosticRedactor(&b, r.secretVals...)
	_, _ = w.Write([]byte(s))
	_ = w.Flush()
	return b.String()
}

func newRunner(d *plan.Deploy) *runner {
	out := d.Out
	if out == nil {
		out = io.Discard
	}
	return &runner{
		onService: d.OnService, reported: map[string]string{},
		h: d.Servers[0].Host, out: out, server: d.Servers[0].Name, app: d.App, dest: d.Destination,
		stack: release.ProjectName(d.App, d.Destination), dir: release.AppDir(d.App, d.Destination),
	}
}

func (r *runner) logf(format string, a ...any) {
	fmt.Fprintf(r.out, "["+r.server+"] "+format+"\n", a...)
}

// hook runs a Hook of a deploy or rollback of version, once for the whole
// Destination (YOHO_HOSTS lists every Server), with the Destination lock held.
func hook(ctx context.Context, d *plan.Deploy, version, name string, extra map[string]string) error {
	return deploy.RunHook(ctx, d, version, name, extra)
}

// checkSwarm verifies the first Server is a Swarm manager and the others are
// Swarm nodes; it returns the manager's node hostname.
func checkSwarm(ctx context.Context, d *plan.Deploy) (string, error) {
	mgr := d.Servers[0]
	out, err := mgr.Host.Output(ctx, remote.Cmd{Script: "docker info -f '{{.Swarm.LocalNodeState}}|{{.Swarm.ControlAvailable}}|{{.Name}}'"})
	if err != nil {
		return "", fmt.Errorf("docker info on %s: %w", mgr.Name, err)
	}
	f := strings.Split(strings.TrimSpace(out), "|")
	if len(f) != 3 || f[0] != "active" || f[1] != "true" {
		return "", fmt.Errorf("server %s is not a Swarm manager (state %q); run `yoho swarm init` first", mgr.Name, strings.TrimSpace(out))
	}
	for _, s := range d.Servers[1:] {
		st, err := s.Host.Output(ctx, remote.Cmd{Script: "docker info -f '{{.Swarm.LocalNodeState}}'"})
		if err != nil {
			return "", fmt.Errorf("docker info on %s: %w", s.Name, err)
		}
		if strings.TrimSpace(st) != "active" {
			return "", fmt.Errorf("server %s has not joined the Swarm (state %q); run `yoho swarm join`", s.Name, strings.TrimSpace(st))
		}
	}
	return f[2], nil
}

// Deploy implements plan.Runtime.
func (rt Runtime) Deploy(ctx context.Context, d *plan.Deploy) (_ *release.Release, err error) {
	if err := validate(d); err != nil {
		return nil, err
	}
	start := now()
	mgr := d.Servers[0]
	h := mgr.Host
	r := newRunner(d)
	relDir := release.Dir(d.App, d.Destination, d.Version)
	stackFile := path.Join(relDir, "compose.yaml")
	defer func() {
		err = deploy.AnnotatePoolExhausted(ctx, h, r.stack, []string{proxy.Network}, err)
	}()

	if !rt.LockHeld {
		cmd := "deploy"
		if len(d.Restart) > 0 {
			cmd = "secrets rotate"
		}
		lock, err := deploy.AcquireLock(ctx, h, d.App, d.Destination, deploy.LockInfo{Performer: d.Performer, Version: d.Version, Command: cmd, Time: start, OperationID: d.OperationID})
		if err != nil {
			return nil, err
		}
		defer func() {
			if uerr := lock.Unlock(ctx); uerr != nil && err == nil {
				err = uerr
			}
		}()
	}
	committed, stackTouched := false, false
	// Restore the Version's image tags on every Server if deployment fails
	// before commit (including early Proxy/network preflight failures), since
	// Build and Ship already moved the tags before entering Runtime.Deploy.
	// Swarm stores release.json only on the manager, so read it once from the
	// manager and apply it to every Server (including workers).
	defer func() {
		if err == nil || committed {
			return
		}
		recMgr := h
		if d.BeginRecovery != nil {
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			rh, ok := d.BeginRecovery(rctx, mgr.Name)
			rcancel()
			if !ok {
				if d.OnImageRestore != nil {
					for _, srv := range d.Servers {
						d.OnImageRestore(srv.Name, false)
					}
				}
				return
			}
			recMgr = rh
		}
		prevRel, rerr := deploy.ReadRelease(context.WithoutCancel(ctx), recMgr, path.Join(release.Dir(d.App, d.Destination, d.Version), "release.json"))
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				if d.OnImageRestore != nil {
					for _, srv := range d.Servers {
						d.OnImageRestore(srv.Name, true)
					}
				}
				return
			}
			r.logf("warning: could not read Release %s to restore image tags: %v", d.Version, rerr)
			if d.OnImageRestore != nil {
				for _, srv := range d.Servers {
					d.OnImageRestore(srv.Name, false)
				}
			}
			return
		}
		for _, srv := range d.Servers {
			recHost := srv.Host
			if srv.Name == mgr.Name {
				recHost = recMgr
			} else if d.BeginRecovery != nil {
				rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				rh, ok := d.BeginRecovery(rctx, srv.Name)
				rcancel()
				if !ok {
					if d.OnImageRestore != nil {
						d.OnImageRestore(srv.Name, false)
					}
					continue
				}
				recHost = rh
			}
			restored := deploy.RestoreReleaseImages(ctx, recHost, r.out, srv.Name, d.App, d.Destination, d.Version, prevRel)
			if d.OnImageRestore != nil {
				d.OnImageRestore(srv.Name, restored)
			}
		}
	}()
	if err := deploy.CheckPendingRotations(ctx, h, d.App, d.Destination, nil); err != nil {
		return nil, err
	}
	if err := deploy.CheckRestartBase(ctx, h, d); err != nil {
		return nil, err
	}

	pinHost, err := checkSwarm(ctx, d)
	if err != nil {
		return nil, err
	}

	// Recovery after a failed attempt restores the current Release, so
	// learn it now, before anything changes: guessing wrong after a
	// transient SSH failure would redeploy the wrong Release.
	liveVersion, err := currentVersion(ctx, h, r.dir)
	if err != nil {
		return nil, fmt.Errorf("cannot tell which Release is current on %s (nothing was changed): %w", mgr.Name, err)
	}
	// Validate and retain the old plan under the Destination lock before even
	// preparing files. Same-Version deploys must not overwrite invalid current
	// metadata, and stale-route cleanup must use the pre-deploy plan.
	livePlan, err := planForVersion(ctx, h, d.App, d.Destination, liveVersion)
	if err != nil {
		return nil, fmt.Errorf("current Release %s: %w", liveVersion, err)
	}
	desiredRoutes, err := proxy.ProjectRoutes(d.App, d.Destination, d.Project, d.Ext, "swarm")
	if err != nil {
		return nil, err
	}
	if _, err := planSwarmProxies(ctx, d, swarmNeedsProxy(d)); err != nil {
		return nil, err
	}
	hasRoutes := len(desiredRoutes) > 0 || anySwarmProxyDeclared(d) || (livePlan != nil && livePlan.hasProxied())
	if err := preflightRoutesCheck(ctx, d, desiredRoutes, hasRoutes); err != nil {
		return nil, err
	}
	logDriver, err := deploy.DockerLogDriver(ctx, h)
	if err != nil {
		return nil, err
	}
	r.logf("preparing release %s", d.Version)
	if err := h.Run(ctx, remote.Cmd{Script: "set -eu\numask 077\nmkdir -p " + remote.QuoteArgs(r.dir, path.Join(r.dir, "releases"), path.Join(r.dir, "secrets"), path.Join(r.dir, "generated"), relDir)}); err != nil {
		return nil, fmt.Errorf("prepare %s: %w", r.dir, err)
	}
	key, err := deploy.EnsureHMACKey(ctx, h, r.dir)
	if err != nil {
		return nil, err
	}
	kinds, err := deploy.GeneratedDecls(d)
	if err != nil {
		return nil, err
	}
	generated, err := deploy.EnsureGenerated(ctx, h, r.dir, kinds)
	if err != nil {
		return nil, err
	}
	svcSecrets, err := deploy.ServiceSecrets(d, generated, r.logf)
	if err != nil {
		return nil, err
	}
	r.setSecrets(svcSecrets)
	generation := start.Format("20060102T150405Z") + "-" + d.Version
	genDir := release.SecretsDir(d.App, d.Destination, generation)

	c, err := compile(d, compileInput{PinHost: pinHost, GenerationDir: genDir, SvcSecrets: svcSecrets, HMACKey: key, DockerVersion: deploy.DockerServerVersion(ctx, h), LogDriver: logDriver})
	if err != nil {
		return nil, err
	}
	for _, w := range c.Warnings {
		r.logf("warning: %s", w)
	}
	if err := r.writeEnvFiles(ctx, d, genDir, svcSecrets); err != nil {
		return nil, err
	}
	if err := r.createSecrets(ctx, d, svcSecrets, key); err != nil {
		return nil, err
	}
	// Redeploying the Version `current` points at reuses the Release
	// directory. Keep the deployed record to restore if this attempt fails,
	// so plan and rollback keep comparing against what actually runs. Swarm
	// rolls back only the Services whose update failed; once the stack was
	// touched, restoreStack puts the others back on the recorded spec too.
	prevFiles, err := deploy.SnapshotRelease(ctx, h, relDir)
	if err != nil {
		return nil, err
	}
	// What runs before this attempt is the current Release, which may not be
	// the Version being (re)deployed.
	liveDir := relDir
	if liveVersion != "" {
		liveDir = release.Dir(d.App, d.Destination, liveVersion)
	}
	if err := h.WriteFile(ctx, stackFile, c.YAML, 0o600, false); err != nil {
		deploy.RestoreRelease(ctx, h, relDir, prevFiles, r.logf)
		return nil, fmt.Errorf("write stack file: %w", err)
	}
	if err := deploy.WriteJSON(ctx, h, path.Join(relDir, "plan.json"), c.Plan); err != nil {
		deploy.RestoreRelease(ctx, h, relDir, prevFiles, r.logf)
		return nil, err
	}

	rel := &release.Release{
		OperationID: d.OperationID,
		App:         d.App, Destination: d.Destination, Server: mgr.Name, Version: d.Version,
		Runtime: "swarm", Role: "all", DeployedAt: start, Performer: d.Performer,
		Images: map[string]string{}, SecretsGeneration: generation,
		Secrets:       deploy.SecretAudit(d, svcSecrets, generated, key),
		ComposeSHA256: deploy.SHA256Hex(c.YAML), Status: "failed",
	}
	routes, routeErr := deploy.ProxyRouteRecord(d)
	if routeErr != nil {
		return nil, routeErr
	}
	rel.ProxyRoutes = routes
	for _, sp := range c.Plan.Services {
		if sp.Image != "" {
			rel.Images[sp.Name] = sp.Image
		}
	}
	rel.Built = deploy.BuiltServices(d.Built, rel.Images)
	defer func() {
		switch {
		case err == nil || committed:
		case prevFiles != nil:
			r.resetCurrent(context.WithoutCancel(ctx), liveVersion, d.Version)
			restored := deploy.RestoreRelease(ctx, h, relDir, prevFiles, r.logf)
			if stackTouched {
				// Only the record of relDir was rewritten; another
				// current Release's record is intact.
				r.restoreStack(context.WithoutCancel(ctx), d, liveDir, restored || liveDir != relDir, c.Plan)
			}
		default:
			r.resetCurrent(context.WithoutCancel(ctx), liveVersion, d.Version)
			_ = deploy.WriteJSON(context.WithoutCancel(ctx), h, path.Join(relDir, "release.json"), rel)
			if stackTouched && liveDir != relDir {
				// A fresh Version failed after the stack may have taken its
				// spec; the Release that was current has an intact record,
				// so put the stack back on it (or mark it partial).
				r.restoreStack(context.WithoutCancel(ctx), d, liveDir, true, c.Plan)
			}
		}
	}()

	if err := hook(ctx, d, d.Version, "pre-deploy", nil); err != nil {
		return nil, err
	}
	if c.Plan.needsProxy() {
		if err := r.bootProxy(ctx, d, d.Version); err != nil {
			return nil, err
		}
	}
	if err := hook(ctx, d, d.Version, "pre-app-boot", nil); err != nil {
		return nil, err
	}
	auth := registryAuth(d, c.Plan)
	stackTouched = true // release_command may deploy dependencies first
	if len(d.Restart) == 0 {
		if err := r.releaseCommands(ctx, c, relDir, auth); err != nil {
			return nil, err
		}
	}
	r.logf("deploying stack %s", r.stack)
	if err := r.deployStack(ctx, stackFile, r.stack, true, auth, stackServiceNames(c.Plan)...); err != nil {
		return nil, err
	}
	if err := r.routes(ctx, d, c.Plan, livePlan); err != nil {
		return nil, err
	}

	rel.Status = "deployed"
	rel.ImageIDs = deploy.TagImageIDs(ctx, r.h, rel.Images)
	if err := r.finish(ctx, d, rel); err != nil {
		return nil, err
	}
	committed = true
	if d.OnCommitted != nil {
		for _, srv := range d.Servers {
			d.OnCommitted(srv.Name)
		}
	}
	if err := hook(ctx, d, d.Version, "post-app-boot", nil); err != nil {
		return rel, err
	}
	secs := int(now().Sub(start).Round(time.Second) / time.Second)
	if err := hook(ctx, d, d.Version, "post-deploy", map[string]string{"YOHO_RUNTIME": strconv.Itoa(secs)}); err != nil {
		return rel, err
	}
	r.logf("deployed %s in %ds", d.Version, secs)
	return rel, nil
}

// currentVersion returns the Version `current` points at, or "" when there
// is no current Release yet. Only a failed lookup is an error.
func currentVersion(ctx context.Context, h remote.Host, dir string) (string, error) {
	cur := remote.Quote(path.Join(dir, "current"))
	out, err := h.Output(ctx, remote.Cmd{Script: "if [ -L " + cur + " ]; then readlink " + cur + "; fi"})
	if err != nil {
		return "", err
	}
	v := path.Base(strings.TrimSpace(out))
	if v == "." || v == "/" {
		return "", nil
	}
	return v, nil
}

// resetCurrent undoes a `current` switch that finish may have made before a
// failure (or a dropped connection that hid its success): current goes back
// to the Release that was current, or is removed when there was none. It
// only touches a link that points at the failed Version.
func (r *runner) resetCurrent(ctx context.Context, prev, failed string) {
	if prev == failed {
		return
	}
	cur := remote.Quote(path.Join(r.dir, "current"))
	script := "set -eu\nif [ \"$(readlink " + cur + " 2>/dev/null || true)\" = " + remote.Quote("releases/"+failed) + " ]; then\n"
	if prev != "" {
		script += "  ln -sfn " + remote.Quote("releases/"+prev) + " " + cur + "\n"
	} else {
		script += "  rm -f " + cur + "\n"
	}
	script += "fi"
	if err := r.h.Run(ctx, remote.Cmd{Script: script}); err != nil {
		r.logf("warning: could not reset the current Release to %q: %v", prev, err)
	}
}

// partialMarker in a Release directory says the live stack may not match
// the Release's record: a failed redeploy of that Version updated some
// Services and putting them back failed. Plan then treats every Service as
// changed; a successful deploy or rollback of the Version removes it.
const partialMarker = "partial"

// restoreStack re-deploys the record of relDir (the current Release, which
// is what ran before the attempt) after a failed redeploy touched the stack, so Services whose update already
// converged do not keep a spec the record does not describe. Routes follow
// the record and routes only the attempt added are removed. When the record
// was not fully restored or the re-deploy fails, partialMarker is left
// instead of claiming a state the stack is not in.
func (r *runner) restoreStack(ctx context.Context, d *plan.Deploy, relDir string, restored bool, attempted stackPlan) {
	onService := r.onService
	r.onService = nil
	defer func() { r.onService = onService }()
	marker := path.Join(relDir, partialMarker)
	err := errors.New("the previous record could not be restored")
	if restored {
		err = func() error {
			p, err := readPlan(ctx, r.h, relDir)
			if err != nil {
				return err
			}
			r.logf("restoring the stack to the record of Release %s", path.Base(relDir))
			if err := r.deployStack(ctx, path.Join(relDir, "compose.yaml"), r.stack, true, registryAuth(d, *p), stackServiceNames(*p)...); err != nil {
				return err
			}
			if err := r.routes(ctx, d, *p, nil); err != nil {
				return err
			}
			return r.removeRoutes(ctx, d, attempted, *p)
		}()
	}
	if err == nil {
		if rerr := r.h.Run(ctx, remote.Cmd{Script: "rm -f " + remote.Quote(marker)}); rerr != nil {
			r.logf("warning: could not clear %s; recovery error detail omitted", marker)
		}
		return
	}
	r.logf("warning: the stack may not match the record of Release %s; retained-spec recovery failed (arbitrary error text omitted: unverified secret generation); the next plan treats every Service as changed", path.Base(relDir))
	if werr := r.h.WriteFile(ctx, marker, []byte("a failed redeploy left the stack partly updated\n"), 0o600, false); werr != nil {
		r.logf("warning: could not write %s; recovery error detail omitted", marker)
	}
}

// writeEnvFiles writes <generation>/<service>.env (0600) for Services with
// x-yoho.secrets_as_env. docker stack deploy reads them on the manager and
// puts the values into the service spec (visible to `docker service
// inspect`), like env_file does with compose.
func (r *runner) writeEnvFiles(ctx context.Context, d *plan.Deploy, genDir string, svcSecrets map[string]map[string]string) error {
	for _, svc := range sortedKeys(svcSecrets) {
		if !d.Ext[svc].SecretsAsEnv {
			continue
		}
		if err := r.h.WriteFile(ctx, path.Join(genDir, svc+".env"), deploy.EnvFile(svcSecrets[svc]), 0o600, false); err != nil {
			return fmt.Errorf("write secrets for %s: %w", svc, err)
		}
	}
	return nil
}

// createSecrets creates the Swarm secrets the stack references (values on
// stdin). Existing ones are kept: names are content-addressed.
func (r *runner) createSecrets(ctx context.Context, d *plan.Deploy, svcSecrets map[string]map[string]string, key []byte) error {
	done := map[string]bool{}
	for _, svc := range sortedKeys(svcSecrets) {
		if d.Ext[svc].SecretsAsEnv {
			continue
		}
		m := svcSecrets[svc]
		for _, name := range sortedKeys(m) {
			sn := SecretName(r.stack, name, m[name], key)
			if done[sn] {
				continue
			}
			done[sn] = true
			if err := r.createSecret(ctx, d, sn, m[name]); err != nil {
				return err
			}
		}
	}
	return nil
}

// createSecret creates Swarm secret sn with value (on stdin) unless it
// exists.
func (r *runner) createSecret(ctx context.Context, d *plan.Deploy, sn, value string) error {
	q := remote.Quote(sn)
	script := "set -eu\nif ! docker secret inspect " + q + " >/dev/null 2>&1; then\n  docker secret create " +
		remote.QuoteArgs("--label", deploy.LabelApp+"="+d.App, "--label", deploy.LabelDestination+"="+d.Destination, sn, "-") +
		" >/dev/null\nfi"
	if err := r.h.Run(ctx, remote.Cmd{Script: script, Stdin: strings.NewReader(value)}); err != nil {
		return fmt.Errorf("create swarm secret %s: %w", sn, err)
	}
	return nil
}

// EnsureOverlayNetwork creates the cluster-wide attachable `yoho` overlay
// network on the Swarm manager if missing, refusing a non-overlay network.
func EnsureOverlayNetwork(ctx context.Context, mgr remote.Host) error {
	script := `set -eu
s=$(docker network inspect -f '{{.Driver}}|{{.Scope}}|{{.Attachable}}' ` + proxy.Network + ` 2>/dev/null || true)
case "$s" in
  "") docker network create -d overlay --attachable ` + proxy.Network + ` >/dev/null ;;
  "overlay|swarm|true") ;;
  *) echo "$s"; exit 3 ;;
esac`
	if out, err := mgr.Output(ctx, remote.Cmd{Script: script}); err != nil {
		var ee *remote.ExitError
		if errors.As(err, &ee) && ee.Code == 3 {
			return fmt.Errorf("docker network %s exists but is not an attachable overlay (driver|scope|attachable = %s), probably from the compose runtime; "+
				"switching a Server to swarm needs downtime: remove the compose Apps' proxied containers and %s, run `docker network rm %s`, then deploy again (ADR 0007)",
				proxy.Network, strings.TrimSpace(out), proxy.ContainerName, proxy.Network)
		}
		return fmt.Errorf("ensure overlay network %s: %w", proxy.Network, err)
	}
	return nil
}

// bootProxy ensures the attachable overlay network `yoho` (cluster-wide, so
// both kamal-proxy containers and Swarm tasks can join it) and boots the
// Proxy on every Server. DNS or a Cloudflare Tunnel can point at any node.
func (r *runner) bootProxy(ctx context.Context, d *plan.Deploy, version string) error {
	if err := EnsureOverlayNetwork(ctx, r.h); err != nil {
		return err
	}
	for _, s := range d.Servers {
		recreate, allowDown := d.ShouldForceProxy(s.Name)
		expectedImage := d.ApprovedProxyImage(s.Name)
		wantKind := proxy.KindOf(d.Proxy)
		if recreate && (!allowDown || expectedImage != "") {
			// Enforce kind/downgrade/source-image approval before removeStaleBridge
			// deletes the existing Proxy container, and revalidate
			// expectedImage under the Server-wide Proxy lock.
			st, err := proxy.Status(ctx, s.Host, d.Proxy)
			if err != nil {
				return fmt.Errorf("inspect proxy on %s: %w", s.Name, err)
			}
			if st.Exists && st.Kind != "" && st.WantKind != "" && st.Kind != st.WantKind {
				return &proxy.ProxyKindDriftError{Server: s.Name, Live: st.Kind, Want: st.WantKind}
			}
			if expectedImage != "" && st.Exists && st.Image != expectedImage {
				return fmt.Errorf("%s runs %s, changed since approved %s; rerun to revalidate", s.Name, proxy.VersionLabel(st.Image), proxy.VersionLabel(expectedImage))
			}
			if !allowDown && st.Exists && st.Image != "" && proxy.CompareImages(st.Image, st.Want) > 0 {
				return fmt.Errorf("%s runs %s, newer than the configured %s; downgrade was not approved", s.Name, proxy.VersionLabel(st.Image), proxy.VersionLabel(st.Want))
			}
			if expectedImage == "" {
				expectedImage = st.Image
			}
		}
		staleRecreate, _, err := inspectStaleBridge(ctx, s, recreate)
		if err != nil {
			return err
		}
		hook := deploy.ProxyRebootHook(d, version, s)
		if staleRecreate {
			// Pull before draining or deleting the running Proxy so a registry
			// failure leaves the existing Proxy untouched.
			if err := proxy.Pull(ctx, s.Host, proxy.Image(d.Proxy)); err != nil {
				return fmt.Errorf("boot proxy on %s: %w", s.Name, err)
			}
			if hook != nil {
				if err := hook(ctx, "pre-proxy-reboot"); err != nil {
					return err
				}
			}
			if err := r.removeStaleBridge(ctx, s, wantKind, recreate, allowDown, expectedImage); err != nil {
				return err
			}
			// removeStaleBridge already deleted the old Proxy; boot with
			// Recreate: false so if another App concurrently created a newer
			// Proxy in the gap, we never replace/downgrade it unapproved.
			if err := proxy.BootWith(ctx, s.Host, d.Proxy, r.out, proxy.BootOptions{
				SkipNetwork: true,
			}); err != nil {
				return fmt.Errorf("boot proxy on %s: %w", s.Name, err)
			}
			if hook != nil {
				if err := hook(ctx, "post-proxy-reboot"); err != nil {
					return err
				}
			}
			continue
		}
		if err := r.removeStaleBridge(ctx, s, wantKind, recreate, allowDown, expectedImage); err != nil {
			return err
		}
		// Never let the proxy create `yoho` here: on a worker that would be a
		// local bridge instead of the manager's overlay.
		if err := proxy.BootWith(ctx, s.Host, d.Proxy, r.out, proxy.BootOptions{
			SkipNetwork:    true,
			OnReboot:       hook,
			Recreate:       recreate,
			AllowDowngrade: allowDown,
			ExpectedImage:  d.ApprovedProxyImage(s.Name),
		}); err != nil {
			return fmt.Errorf("boot proxy on %s: %w", s.Name, err)
		}
	}
	return nil
}

// inspectManagerOverlayNetwork checks, read-only, whether the Swarm manager's
// `yoho` network is absent or already an attachable Swarm overlay (matching
// runner.bootProxy, which rejects any non-overlay network on the manager).
func inspectManagerOverlayNetwork(ctx context.Context, mgr plan.NamedHost) error {
	script := `set -eu
s=$(docker network inspect -f '{{.Driver}}|{{.Scope}}|{{.Attachable}}' ` + proxy.Network + ` 2>/dev/null || true)
case "$s" in
  ""|"overlay|swarm|true") ;;
  *) echo "$s"; exit 3 ;;
esac`
	if out, err := mgr.Host.Output(ctx, remote.Cmd{Script: script, ReadOnly: true}); err != nil {
		var ee *remote.ExitError
		if errors.As(err, &ee) && ee.Code == 3 {
			return fmt.Errorf("docker network %s exists but is not an attachable overlay (driver|scope|attachable = %s), probably from the compose runtime; "+
				"switching a Server to swarm needs downtime: remove the compose Apps' proxied containers and %s, run `docker network rm %s`, then deploy again (ADR 0007)",
				proxy.Network, strings.TrimSpace(out), proxy.ContainerName, proxy.Network)
		}
		return fmt.Errorf("check overlay network %s on %s: %w", proxy.Network, mgr.Name, err)
	}
	return nil
}

// CheckStaleBridge verifies, read-only, that a Swarm worker does not have a
// node-local `yoho` bridge network that would shadow the cluster overlay.
// Unlike Swarm deploy (which removes an empty local bridge automatically),
// explicit `yoho proxy boot` rejects an empty local bridge too so `--network
// yoho` never attaches yoho-proxy to the local bridge instead of the overlay.
func CheckStaleBridge(ctx context.Context, s plan.NamedHost, forceProxy bool) error {
	_, _, emptyLocal, err := inspectStaleBridgeWithEmpty(ctx, s, forceProxy)
	if err != nil {
		return err
	}
	if emptyLocal != "" {
		return fmt.Errorf("%s has an empty node-local docker network %s (%s) that would shadow the Swarm overlay; run `docker network rm %s` on it (or run `yoho deploy`) before `yoho proxy boot`",
			s.Name, proxy.Network, emptyLocal, proxy.Network)
	}
	return nil
}

// inspectStaleBridge checks, read-only, whether s has a node-local `yoho`
// network that shadows the Swarm overlay. Returns recreate=true (with reason)
// when forceProxy is set and yoho-proxy is attached, or an actionable error
// when other containers are attached or forceProxy is false.
func inspectStaleBridge(ctx context.Context, s plan.NamedHost, forceProxy bool) (recreate bool, reason string, err error) {
	recreate, reason, _, err = inspectStaleBridgeWithEmpty(ctx, s, forceProxy)
	return recreate, reason, err
}

func inspectStaleBridgeWithEmpty(ctx context.Context, s plan.NamedHost, forceProxy bool) (recreate bool, reason, emptyLocal string, err error) {
	script := `set -eu
s=$(docker network inspect -f '{{.Driver}}|{{.Scope}}' ` + proxy.Network + ` 2>/dev/null || true)
case "$s" in
  *"|local") ;;
  *) exit 0 ;;
esac
names=$(docker network inspect -f '{{range .Containers}}{{.Name}} {{end}}' ` + proxy.Network + `)
others=""
proxy_attached=""
for n in $names; do
  if [ "$n" = ` + proxy.ContainerName + ` ]; then proxy_attached=1; else others="$others $n"; fi
done
if [ -z "$proxy_attached" ]; then
  p_nets=$(docker container inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' ` + proxy.ContainerName + ` 2>/dev/null || true)
  case " $p_nets " in *" ` + proxy.Network + ` "*) proxy_attached=1 ;; esac
fi
if [ -n "$others" ]; then echo "$s:$others"; exit 3; fi
if [ -n "$proxy_attached" ]; then echo "$s"; exit 4; fi
echo "$s"; exit 5`
	out, err := s.Host.Output(ctx, remote.Cmd{Script: script, ReadOnly: true})
	if err != nil {
		var ee *remote.ExitError
		if errors.As(err, &ee) && ee.Code == 3 {
			return false, "", "", fmt.Errorf("%s has a node-local docker network %s (%s) that Swarm tasks cannot use, probably from the compose runtime; "+
				"switching a Server to swarm needs downtime: remove the compose Apps' proxied containers and %s, run `docker network rm %s` on it, then deploy again (ADR 0007)",
				s.Name, proxy.Network, strings.TrimSpace(out), proxy.ContainerName, proxy.Network)
		}
		if errors.As(err, &ee) && ee.Code == 4 {
			netInfo := strings.TrimSpace(out)
			if !forceProxy {
				return false, "", "", fmt.Errorf("%s has a node-local docker network %s (%s) with %s attached; rerun with --force to replace it with the Swarm overlay network (brief proxy downtime)",
					s.Name, proxy.Network, netInfo, proxy.ContainerName)
			}
			return true, fmt.Sprintf("remove node-local docker network %s (%s) and recreate on Swarm overlay (brief proxy downtime)", proxy.Network, netInfo), "", nil
		}
		if errors.As(err, &ee) && ee.Code == 5 {
			return false, "", strings.TrimSpace(out), nil
		}
		return false, "", "", fmt.Errorf("check docker network %s on %s: %w", proxy.Network, s.Name, err)
	}
	return false, "", "", nil
}

// removeStaleBridge removes a node-local, non-overlay `yoho` network (left by
// the compose runtime, or created by an older Yoho on a worker), which would
// shadow the cluster overlay and reject Swarm tasks. Only the Proxy may be
// attached; removing an attached Proxy requires forceProxy (--force) and a
// matching Proxy kind so normal deploys never drop the shared Proxy or cross
// Proxy kinds. Other containers need the manual migration.
func (r *runner) removeStaleBridge(ctx context.Context, s plan.NamedHost, want proxy.Kind, forceProxy, allowDowngrade bool, expectedImage string) error {
	proxyAction := `if [ -n "$proxy_attached" ]; then echo "$net"; exit 4; fi`
	if forceProxy {
		revalidate := ""
		if !allowDowngrade || expectedImage != "" {
			revalidate = `  cur_img=$(docker container inspect -f '{{.Config.Image}}' ` + proxy.ContainerName + ` 2>/dev/null || true)
  if [ "$cur_img" != ` + remote.Quote(expectedImage) + ` ]; then
    echo "proxy image changed while waiting for lock ($cur_img); rerun to revalidate" >&2
    exit 5
  fi
`
		}
		proxyAction = `if [ -n "$proxy_attached" ]; then
  id=$(docker container inspect -f '{{.Id}}' ` + proxy.ContainerName + `)
  k=$(docker container inspect -f '{{with index .Config.Labels "yoho.proxy.kind"}}{{.}}{{end}}' ` + proxy.ContainerName + ` 2>/dev/null || true)
  if [ -z "$k" ]; then k=kamal-proxy; fi
  if [ "$k" != ` + remote.Quote(string(want)) + ` ]; then echo "proxy kind drift: live=$k want=` + string(want) + `" >&2; exit 6; fi
` + revalidate + `  cur=$(docker container inspect -f '{{.Id}}' ` + proxy.ContainerName + `)
  if [ "$cur" != "$id" ]; then echo 'proxy container changed; left it alone' >&2; exit 5; fi
  docker rm -f "$id" >/dev/null
fi`
	}
	script := "set -eu\n" +
		proxy.LockScript() + `net=$(docker network inspect -f '{{.ID}}|{{.Driver}}|{{.Scope}}' ` + proxy.Network + ` 2>/dev/null || true)
case "$net" in
  *"|local") ;;
  *) exit 0 ;;
esac
netid=${net%%|*}
names=$(docker network inspect -f '{{range .Containers}}{{.Name}} {{end}}' ` + proxy.Network + `)
others=""
proxy_attached=""
for n in $names; do
  if [ "$n" = ` + proxy.ContainerName + ` ]; then proxy_attached=1; else others="$others $n"; fi
done
if [ -z "$proxy_attached" ]; then
  p_nets=$(docker container inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' ` + proxy.ContainerName + ` 2>/dev/null || true)
  case " $p_nets " in *" ` + proxy.Network + ` "*) proxy_attached=1 ;; esac
fi
if [ -n "$others" ]; then echo "$net:$others"; exit 3; fi
again=$(docker network inspect -f '{{.ID}}|{{.Driver}}|{{.Scope}}' ` + proxy.Network + ` 2>/dev/null || true)
if [ "$again" != "$net" ] || [ -z "$netid" ]; then echo 'docker network changed; left it alone' >&2; exit 5; fi
` + proxyAction + `
now=$(docker network inspect -f '{{.ID}}' ` + proxy.Network + ` 2>/dev/null || true)
if [ "$now" != "$netid" ]; then echo 'docker network changed; left it alone' >&2; exit 5; fi
docker network rm "$netid" >/dev/null
echo "$net"`
	out, err := s.Host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		var ee *remote.ExitError
		if errors.As(err, &ee) && ee.Code == 78 {
			return fmt.Errorf("%w: a Proxy switch is running on %s", proxy.ErrProxySwitching, s.Name)
		}
		if errors.As(err, &ee) && ee.Code == 6 {
			live := proxy.KindKamal
			if i := strings.Index(ee.Stderr, "live="); i >= 0 {
				rest := ee.Stderr[i+len("live="):]
				rest, _, _ = strings.Cut(rest, " ")
				if rest != "" {
					live = proxy.Kind(rest)
				}
			}
			return &proxy.ProxyKindDriftError{Server: s.Name, Live: live, Want: want}
		}
		if errors.As(err, &ee) && ee.Code == 3 {
			return fmt.Errorf("%s has a node-local docker network %s (%s) that Swarm tasks cannot use, probably from the compose runtime; "+
				"switching a Server to swarm needs downtime: remove the compose Apps' proxied containers and %s, run `docker network rm %s` on it, then deploy again (ADR 0007)",
				s.Name, proxy.Network, strings.TrimSpace(out), proxy.ContainerName, proxy.Network)
		}
		if errors.As(err, &ee) && ee.Code == 4 {
			return fmt.Errorf("%s has a node-local docker network %s (%s) with %s attached; rerun with --force to replace it with the Swarm overlay network (brief proxy downtime)",
				s.Name, proxy.Network, strings.TrimSpace(out), proxy.ContainerName)
		}
		return fmt.Errorf("check docker network %s on %s: %w", proxy.Network, s.Name, err)
	}
	if out = strings.TrimSpace(out); out != "" {
		fmt.Fprintf(r.out, "[%s] warning: removed node-local docker network %s (%s) so the Swarm overlay is used; the proxy is recreated (brief proxy downtime)\n", s.Name, proxy.Network, out)
	}
	return nil
}

// registryAuth reports whether `docker stack deploy` should pass
// --with-registry-auth: the Destination configures a registry, or an image
// name's first path component looks like a registry host. Yoho ships images
// to each node and does not run docker login; when nodes must pull, the
// manager is expected to be logged in already.
func registryAuth(d *plan.Deploy, p stackPlan) bool {
	if d.Registry != nil {
		return true
	}
	for _, sp := range p.Services {
		first, _, ok := strings.Cut(sp.Image, "/")
		if ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
			return true
		}
	}
	return false
}

func stackDeployCmd(dir, file, stack string, prune, auth, wait bool) string {
	args := []string{"--compose-file", file, "--resolve-image", "never"}
	if prune {
		args = append(args, "--prune")
	}
	if auth {
		args = append(args, "--with-registry-auth")
	}
	args = append(args, "--detach="+strconv.FormatBool(!wait), stack)
	return "cd " + remote.Quote(dir) + " && docker stack deploy " + remote.QuoteArgs(args...)
}

// deployStack runs docker stack deploy (waiting for convergence) and then
// verifies every Service it touched converged without a rollback.
func (r *runner) deployStack(ctx context.Context, file, stack string, prune, auth bool, planned ...string) error {
	before, err := r.serviceStatus(ctx, stack)
	if err != nil {
		return preCommandStatusFailure(err, "swarm-stack-preflight-status", stack, planned)
	}
	dctx, cancel := context.WithTimeout(ctx, convergeTimeout)
	defer cancel()
	tail := &deploy.OutputTail{Redact: r.redact}
	deployErr := r.h.Run(dctx, remote.Cmd{Script: stackDeployCmd(r.dir, file, stack, prune, auth, true) + " 2>&1", Stdout: tail, Stderr: io.Discard})
	deployErr = tail.Annotate(deployErr)
	if deployErr != nil {
		cause := fmt.Errorf("docker stack deploy %s: %w", stack, deployErr)
		failure := r.convergenceFailure(cause, unknownServiceStatus(before, stack, planned), r.diagnose(ctx, stack, nil))
		failure.Phase = "swarm-stack-deploy"
		failure.Message = "docker stack deploy failed; " + failure.Message
		return failure
	}
	return r.waitConverged(ctx, stack, before, planned...)
}

// svcStatus is one Service's state as seen by `docker service inspect/ls`.
type svcStatus struct {
	UpdateStarted string // UpdateStatus.StartedAt, identifies an update
	UpdateState   string
	UpdateMessage string
	Replicas      string // e.g. "2/2", "0/1 (1/1 completed)"
}

func (r *runner) serviceStatus(ctx context.Context, stack string) (map[string]svcStatus, error) {
	f := remote.Quote("label=" + stackLabel + "=" + stack)
	script := "ids=$(docker service ls -q --filter " + f + ")\n" +
		`[ -z "$ids" ] || docker service inspect --format 'S|{{.Spec.Name}}|{{with .UpdateStatus}}{{.StartedAt}}|{{.State}}|{{end}}' $ids` + "\n" +
		"docker service ls --filter " + f + " --format 'R|{{.Name}}|{{.Replicas}}'"
	out, err := r.h.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return nil, &deploy.Failure{Cause: fmt.Errorf("inspect services of %s: %w", stack, err), Message: "Service status inspection failed; arbitrary error text omitted because task secret generation is unverified", Phase: "swarm-status"}
	}
	return parseStatus(out), nil
}

func parseStatus(out string) map[string]svcStatus {
	m := map[string]svcStatus{}
	for _, l := range lines(out) {
		f := strings.Split(l, "|")
		switch {
		case f[0] == "S" && len(f) >= 2:
			s := m[f[1]]
			if len(f) >= 5 {
				s.UpdateStarted, s.UpdateState, s.UpdateMessage = f[2], f[3], strings.Join(f[4:], "|")
			}
			m[f[1]] = s
		case f[0] == "R" && len(f) == 3:
			s := m[f[1]]
			s.Replicas = f[2]
			m[f[1]] = s
		}
	}
	return m
}

// replicasReady parses `docker service ls` replicas: "running/desired",
// optionally followed by "(done/total completed)" for jobs. A job is ready
// only when every task has completed ("0/1 (0/1 completed)" is still
// running, or failed).
func replicasReady(s string) bool {
	head, rest, _ := strings.Cut(s, " ")
	if strings.Contains(rest, "completed") {
		inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(rest), "("), ")"))
		inner = strings.TrimSpace(strings.TrimSuffix(inner, "completed"))
		done, total, ok := strings.Cut(inner, "/")
		return ok && done == total && total != "" && total != "0"
	}
	run, want, ok := strings.Cut(head, "/")
	return ok && run == want
}

// converged classifies Services against the snapshot taken before the
// deploy: only Services this deploy created or updated are checked, so a
// stale rollback status from an earlier failed deploy is not blamed on it.
func converged(before, after map[string]svcStatus) (pending, failed []string) {
	for _, name := range sortedKeys(after) {
		a := after[name]
		b, existed := before[name]
		updated := a.UpdateStarted != "" && (!existed || a.UpdateStarted != b.UpdateStarted)
		if existed && !updated {
			continue // spec unchanged: Swarm did not touch its tasks
		}
		switch a.UpdateState {
		case "rollback_started", "rollback_paused", "rollback_completed", "paused":
			if updated {
				failed = append(failed, name)
				continue
			}
		case "updating":
			pending = append(pending, name)
			continue
		}
		if !replicasReady(a.Replicas) {
			pending = append(pending, name)
		}
	}
	return pending, failed
}

func stackServiceNames(p stackPlan) []string {
	names := make([]string, 0, len(p.Services))
	for _, sp := range p.Services {
		names = append(names, sp.Name)
	}
	return names
}

// This lookup precedes this phase's update/job commands. Planned names are
// known, but neither live convergence nor an update attempt has been observed.
func preCommandStatusFailure(cause error, phase, stack string, planned []string) *deploy.Failure {
	names := slices.Clone(planned)
	slices.Sort(names)
	names = slices.Compact(names)
	facts := make([]deploy.ServiceFailure, 0, len(names))
	metadata := make([]string, 0, len(names))
	for _, name := range names {
		service := stack + "_" + name
		facts = append(facts, deploy.ServiceFailure{Service: service, Convergence: "not-attempted/not-observed", ProxyRoute: "not-attempted"})
		metadata = append(metadata, service+": not-attempted/not-observed")
	}
	message := "Service status inspection failed before this phase's command; this phase issued no update/job command; arbitrary error text omitted because task secret generation is unverified\n" + strings.Join(metadata, "\n")
	return &deploy.Failure{Cause: cause, Message: message, Phase: phase, Services: facts}
}

// After an interrupted command or status lookup, old replica counts are not
// current observations. Include planned creates as well as existing Services.
func unknownServiceStatus(before map[string]svcStatus, stack string, planned []string) map[string]svcStatus {
	result := make(map[string]svcStatus, len(before)+len(planned))
	for name := range before {
		result[name] = svcStatus{UpdateState: "attempted/unknown", Replicas: "unknown"}
	}
	for _, name := range planned {
		result[stack+"_"+name] = svcStatus{UpdateState: "attempted/unknown", Replicas: "unknown"}
	}
	return result
}

func (r *runner) convergenceFailure(cause error, after map[string]svcStatus, diagnostics ...string) *deploy.Failure {
	facts := []deploy.ServiceFailure{}
	var metadata []string
	for _, name := range sortedKeys(after) {
		s := after[name]
		facts = append(facts, deploy.ServiceFailure{Service: name, Convergence: s.UpdateState + " replicas=" + s.Replicas, ProxyRoute: "not-attempted"})
		metadata = append(metadata, name+": "+s.UpdateState+" replicas="+s.Replicas)
	}
	message := "Swarm convergence failed; other Services may already have changed; arbitrary task/update text omitted because secret generation is unverified\n" + strings.Join(metadata, "\n") + strings.Join(diagnostics, "")
	return &deploy.Failure{Cause: cause, Message: message, Phase: "swarm-convergence", Services: facts}
}

func (r *runner) waitConverged(ctx context.Context, stack string, before map[string]svcStatus, planned ...string) error {
	deadline := now().Add(convergeTimeout)
	observed := before
	for {
		after, err := r.serviceStatus(ctx, stack)
		if err != nil {
			return r.convergenceFailure(err, unknownServiceStatus(observed, stack, planned), r.diagnose(ctx, stack, nil))
		}
		observed = after
		pending, failed := converged(before, after)
		r.reportConvergence(ctx, stack, before, after, pending, failed)
		if len(failed) > 0 {
			return r.convergenceFailure(errors.New("Swarm update failed"), after, r.diagnose(ctx, stack, failed))
		}
		if len(pending) == 0 {
			return nil
		}
		if now().After(deadline) {
			return r.convergenceFailure(fmt.Errorf("services did not converge within %s", convergeTimeout), after, r.diagnose(ctx, stack, pending))
		}
		select {
		case <-ctx.Done():
			return r.convergenceFailure(ctx.Err(), after, r.diagnose(ctx, stack, pending))
		case <-time.After(pollInterval):
		}
	}
}

// diagnose reports bounded task state metadata, never Error or logs: Swarm's
// task history, rollback and automatic restore may use retained secret values
// absent from this deploy's inventory. A Service name is not generation proof.
func (r *runner) diagnose(ctx context.Context, stack string, services []string) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if len(services) > 8 {
		services = services[:8]
	}
	sel := remote.QuoteArgs(services...)
	if len(services) == 0 {
		sel = "$(docker service ls -q --filter " + remote.Quote("label="+stackLabel+"="+stack) + " | head -n 8)"
	}
	out, _ := deploy.DiagnosticText(ctx, r.h, "set -eu\nfor s in "+sel+"; do docker service ps --no-trunc --format '{{.Name}} on {{.Node}}: {{.CurrentState}}' \"$s\"; done", r.secretVals)
	var metadata []string
	for _, line := range lines(out) {
		identity, current, ok := strings.Cut(line, ": ")
		fields, state := strings.Fields(identity), strings.Fields(current)
		if !ok || len(fields) != 3 || fields[1] != "on" || len(state) == 0 {
			continue
		}
		// Emit only the engine's fixed state enum, not free-form trailing text
		// (including legacy/malformed task-error rows supplied by a Server).
		if !slices.Contains([]string{"New", "Allocated", "Pending", "Assigned", "Accepted", "Preparing", "Ready", "Starting", "Running", "Complete", "Shutdown", "Failed", "Rejected", "Remove", "Orphaned"}, state[0]) {
			continue
		}
		metadata = append(metadata, fields[0]+" on "+fields[2]+": "+state[0])
	}
	return "\ndiagnostics phase=swarm-convergence task state metadata (limited to 8 Services, 4 KiB; Error/Message/log text omitted: unverified secret generation):\n" + strings.Join(metadata, "\n")
}

// routes points each proxied Service's Proxy route at its stable Swarm name
// (VIP, or tasks.<name> with strict_drain). kamal-proxy deploy is
// idempotent and health-gated; the rolling update already did the cutover.
//
// VIP mode may still route a few requests to a stopping task (moby#38841),
// so Apps should drain on SIGTERM. strict_drain uses endpoint_mode dnsrr:
// kamal-proxy resolves tasks.<service> per new connection, so a removed task
// stops receiving new connections at once; keep-alive connections to it
// last until the task closes them, and DNS results may be cached briefly.
func (r *runner) routes(ctx context.Context, d *plan.Deploy, p stackPlan, prev *stackPlan) error {
	for _, sp := range p.Services {
		if !sp.proxied() {
			continue
		}
		target := p.Stack + "_" + sp.Name
		if sp.StrictDrain {
			target = "tasks." + target
		}
		target += ":" + strconv.Itoa(sp.Proxy.Port)
		route := deploy.RouteName(d.App, d.Destination, sp.Name)
		r.logf("proxy route %s -> %s on %s", route, target, ui.Count(len(d.Servers), "Server", ""))
		spec, err := proxy.SpecFor(route, *sp.Proxy)
		if err != nil {
			return fmt.Errorf("service %s: %w", sp.Name, err)
		}
		spec.Targets = []string{target}
		for _, s := range d.Servers {
			if err := proxy.DeployRoute(ctx, s.Host, d.Proxy, spec); err != nil {
				if warn, rest := proxy.NoteDrain(err); warn != "" {
					r.logf("warning: %s", warn)
				} else {
					return fmt.Errorf("proxy route %s on %s: %w", route, s.Name, rest)
				}
			}
		}
	}
	if prev != nil {
		return r.removeRoutes(ctx, d, *prev, p)
	}
	return nil
}

// removeRoutes drops the routes of prev's x-yoho.proxy Services that p does
// not route.
func (r *runner) removeRoutes(ctx context.Context, d *plan.Deploy, prev, p stackPlan) error {
	keep := map[string]bool{}
	for _, sp := range p.Services {
		if sp.proxied() {
			keep[sp.Name] = true
		}
	}
	for _, sp := range prev.Services {
		if sp.Proxy == nil || keep[sp.Name] {
			continue
		}
		route := deploy.RouteName(d.App, d.Destination, sp.Name)
		r.logf("remove proxy route %s", route)
		for _, s := range d.Servers {
			if err := proxy.RemoveRoute(ctx, s.Host, route); err != nil {
				return fmt.Errorf("remove proxy route %s on %s: %w", route, s.Name, err)
			}
		}
	}
	return nil
}

// currentPlan reads the current Release's plan.json. A missing current
// Release is (nil, nil).
func currentPlan(ctx context.Context, h remote.Host, app, dest string) (*stackPlan, error) {
	dir := release.AppDir(app, dest)
	out, err := h.Output(ctx, remote.Cmd{Script: "readlink " + remote.Quote(path.Join(dir, "current")) + " 2>/dev/null || true"})
	if err != nil {
		return nil, err
	}
	ver := path.Base(strings.TrimSpace(out))
	if ver == "" || ver == "." {
		return nil, nil
	}
	return planForVersion(ctx, h, app, dest, ver)
}

// planForVersion reads a known current Version without rediscovering current.
// No current Release or a missing legacy plan is supported; other read/parse
// failures must abort before any deploy mutation.
func planForVersion(ctx context.Context, h remote.Host, app, dest, ver string) (*stackPlan, error) {
	if ver == "" {
		return nil, nil
	}
	p, err := readPlan(ctx, h, release.Dir(app, dest, ver))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return p, err
}

// releaseCommands runs each x-yoho.release_command before the stack update.
// Dependencies (depends_on of those Services, and Stateful Services) that do
// not exist yet are deployed first so migrations work on the first deploy.
func (r *runner) releaseCommands(ctx context.Context, c *compiled, relDir string, auth bool) error {
	var jobs []servicePlan
	var deps []string
	for _, sp := range c.Plan.Services {
		if len(sp.ReleaseCommand) > 0 {
			jobs = append(jobs, sp)
			deps = append(deps, sp.DependsOn...)
		}
	}
	if len(jobs) == 0 {
		return nil
	}
	for _, sp := range c.Plan.Services {
		if sp.Stateful {
			deps = append(deps, sp.Name)
		}
	}
	existing, err := r.serviceStatus(ctx, r.stack)
	if err != nil {
		return preCommandStatusFailure(err, "swarm-release-prerequisites-status", r.stack, stackServiceNames(c.Plan))
	}
	var missing []string
	for _, dep := range deps {
		isJob := slices.ContainsFunc(jobs, func(sp servicePlan) bool { return sp.Name == dep })
		if _, ok := existing[r.stack+"_"+dep]; !ok && !isJob && !slices.Contains(missing, dep) {
			missing = append(missing, dep)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		r.logf("starting dependencies %s", strings.Join(missing, ", "))
		b, err := subset(c.Doc, missing)
		if err != nil {
			return err
		}
		f := path.Join(relDir, "dependencies.yaml")
		if err := r.h.WriteFile(ctx, f, b, 0o600, false); err != nil {
			return fmt.Errorf("write dependencies stack file: %w", err)
		}
		if err := r.deployStack(ctx, f, r.stack, false, auth, missing...); err != nil {
			return fmt.Errorf("start dependencies: %w", err)
		}
	}
	for _, sp := range jobs {
		if err := r.runJob(ctx, c, relDir, sp, auth); err != nil {
			return err
		}
	}
	return nil
}

// ensureStackNetworks creates the main stack's own networks a release job
// joins before the stack exists, labelled so docker stack deploy adopts
// them as its own.
func (r *runner) ensureStackNetworks(ctx context.Context, doc map[string]any, svc string) error {
	s, _ := mapOf(doc, "services")[svc].(map[string]any)
	nets := mapOf(s, "networks")
	if len(nets) == 0 {
		nets = map[string]any{"default": nil}
	}
	var b strings.Builder
	b.WriteString("set -eu\n")
	for _, n := range sortedKeys(nets) {
		def, _ := mapOf(doc, "networks")[n].(map[string]any)
		if def != nil && def["external"] == true {
			continue
		}
		args := []string{"docker", "network", "create", "--label", stackLabel + "=" + r.stack}
		driver, _ := def["driver"].(string)
		if driver == "" {
			driver = "overlay"
		}
		args = append(args, "--driver", driver)
		if def["attachable"] == true {
			args = append(args, "--attachable")
		}
		if def["internal"] == true {
			args = append(args, "--internal")
		}
		for _, k := range sortedKeys(mapOf(def, "labels")) {
			args = append(args, "--label", fmt.Sprintf("%s=%v", k, mapOf(def, "labels")[k]))
		}
		name := realName(doc, "networks", n, r.stack)
		args = append(args, name)
		b.WriteString("docker network inspect " + remote.Quote(name) + " >/dev/null 2>&1 || " + remote.QuoteArgs(args...) + " >/dev/null\n")
	}
	if err := r.h.Run(ctx, remote.Cmd{Script: b.String()}); err != nil {
		return fmt.Errorf("create networks for release command: %w", err)
	}
	return nil
}

// runJob runs one release_command as a replicated-job in the release stack,
// waits for its single task to finish, and removes the stack again. Output
// is shown only on failure.
func (r *runner) runJob(ctx context.Context, c *compiled, relDir string, sp servicePlan, auth bool) error {
	r.logf("release command for %s: %s", sp.Name, strings.Join(sp.ReleaseCommand, " "))
	b, err := releaseJobStack(c.Doc, r.stack, sp.Name, sp.ReleaseCommand)
	if err != nil {
		return err
	}
	f := path.Join(relDir, "release-"+sp.Name+".yaml")
	if err := r.h.WriteFile(ctx, f, b, 0o600, false); err != nil {
		return fmt.Errorf("write release command stack file: %w", err)
	}
	if err := r.ensureStackNetworks(ctx, c.Doc, sp.Name); err != nil {
		return err
	}
	rs := ReleaseStack(r.stack)
	svc := rs + "_" + sp.Name
	rm := "docker stack rm " + remote.Quote(rs) + " >/dev/null 2>&1 || true"
	if err := r.h.Run(ctx, remote.Cmd{Script: rm}); err != nil {
		return err
	}
	defer func() { _ = r.h.Run(context.WithoutCancel(ctx), remote.Cmd{Script: rm}) }()

	jobMetadata := ""
	fail := func(err error) error {
		cause := fmt.Errorf("release command for %s failed: %w", sp.Name, err)
		message := fmt.Sprintf("release command for %s failed; %s task Error/log text omitted because secret generation is unverified%s", sp.Name, jobMetadata, r.diagnose(ctx, rs, []string{svc}))
		return &deploy.Failure{Cause: cause, Message: message, Phase: "swarm-release-command"}
	}
	if err := r.h.Run(ctx, remote.Cmd{Script: stackDeployCmd(r.dir, f, rs, false, auth, false) + " >/dev/null"}); err != nil {
		return fail(err)
	}
	deadline := now().Add(releaseTimeout)
	script := "t=$(docker service ps -q " + remote.Quote(svc) + " | head -n 1)\n" +
		`[ -z "$t" ] || docker inspect -f '{{.Status.State}}|{{with .Status.ContainerStatus}}{{.ExitCode}}{{end}}' "$t"`
	for {
		out, err := r.h.Output(ctx, remote.Cmd{Script: script})
		if err != nil {
			return fail(err)
		}
		state, rest, _ := strings.Cut(strings.TrimSpace(out), "|")
		switch state {
		case "complete":
			return nil
		case "failed", "rejected", "shutdown", "orphaned", "remove":
			codeText, _, _ := strings.Cut(rest, "|")
			jobMetadata = "task " + state
			if code, parseErr := strconv.Atoi(codeText); parseErr == nil {
				jobMetadata += fmt.Sprintf(" exit_code=%d", code)
			}
			return fail(errors.New(jobMetadata))
		}
		if now().After(deadline) {
			return fail(fmt.Errorf("timed out after %s (task state %q)", releaseTimeout, state))
		}
		select {
		case <-ctx.Done():
			return fail(ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

// finish records the Release, points `current` at it and prunes.
func (r *runner) finish(ctx context.Context, d *plan.Deploy, rel *release.Release) error {
	rel.OperationID = d.OperationID
	relDir := release.Dir(d.App, d.Destination, rel.Version)
	if err := deploy.WriteJSON(ctx, r.h, path.Join(relDir, "release.json"), rel); err != nil {
		return err
	}
	// The whole stack now runs this record (see partialMarker).
	if err := r.h.Run(ctx, remote.Cmd{Script: "rm -f " + remote.Quote(path.Join(relDir, partialMarker))}); err != nil {
		return fmt.Errorf("clear %s: %w", partialMarker, err)
	}
	if err := r.h.Run(ctx, remote.Cmd{Script: "ln -sfn " + remote.Quote("releases/"+rel.Version) + " " + remote.Quote(path.Join(r.dir, "current"))}); err != nil {
		return fmt.Errorf("update current release: %w", err)
	}
	if err := r.prune(ctx, d, rel.Version); err != nil {
		r.logf("warning: pruning old releases failed: %v", err)
	}
	// Same image cleanup as compose. Swarm's `stack deploy --prune` removes
	// services, not images. Release records live only on the manager, so the
	// retained-image keep-set is computed there once and passed to every
	// Server. Each Server also keeps images its own containers use.
	r.pruneImages(ctx, d)
	return nil
}

// pruneImages removes this App's unused images on every Server. Errors are
// warnings, logged by PruneImages (and here when the keep-set cannot be read).
func (r *runner) pruneImages(ctx context.Context, d *plan.Deploy) {
	keep, err := deploy.RetainedImageRefs(ctx, r.h, d.App)
	if err != nil {
		r.logf("warning: %v", err)
		return
	}
	opts := deploy.PruneOptions{Keep: keep}
	for _, s := range d.Servers {
		deploy.PruneImages(ctx, s.Host, d.App, func(format string, a ...any) {
			fmt.Fprintf(r.out, "["+s.Name+"] "+format+"\n", a...)
		}, opts)
	}
}

// prune keeps the newest RetainReleases successful Releases (always current,
// plus the newest failed record), their
// secrets generations, and the Swarm secrets they reference; it removes the
// rest. Swarm refuses to remove a secret still used by a service, which is
// reported but not an error.
func (r *runner) prune(ctx context.Context, d *plan.Deploy, current string) error {
	retain := d.RetainReleases
	if retain <= 0 {
		retain = defaultRetain
	}
	rels, err := deploy.ListReleases(ctx, r.h, d.App, d.Destination)
	if err != nil {
		return err
	}
	keepGen := map[string]bool{}
	keepSecret := map[string]bool{}
	secretsKnown := true
	var drop []string
	retained := deploy.RetainedReleases(rels, retain, current)
	for _, rel := range rels {
		if retained[rel.Version] {
			keepGen[rel.SecretsGeneration], keepGen[rel.BaseSecretsGeneration] = true, true
			p, err := readPlan(ctx, r.h, release.Dir(d.App, d.Destination, rel.Version))
			if err != nil {
				secretsKnown = false
				continue
			}
			for _, s := range p.Secrets {
				keepSecret[s] = true
			}
			continue
		}
		drop = append(drop, path.Join(r.dir, "releases", rel.Version))
	}
	gens, err := r.h.Output(ctx, remote.Cmd{Script: "ls -1 " + remote.Quote(path.Join(r.dir, "secrets")) + " 2>/dev/null || true"})
	if err != nil {
		return err
	}
	for _, g := range lines(gens) {
		if !keepGen[g] {
			drop = append(drop, path.Join(r.dir, "secrets", g))
		}
	}
	if len(drop) > 0 {
		r.logf("pruning %d old release/secrets director(ies)", len(drop))
		if err := r.h.Run(ctx, remote.Cmd{Script: "rm -rf " + remote.QuoteArgs(drop...)}); err != nil {
			return err
		}
	}
	if !secretsKnown {
		r.logf("warning: a retained Release has no readable plan.json; keeping all Swarm secrets")
		return nil
	}
	out, err := r.h.Output(ctx, remote.Cmd{Script: "docker secret ls " + remote.QuoteArgs("--filter", "label="+deploy.LabelApp+"="+d.App, "--filter", "label="+deploy.LabelDestination+"="+d.Destination) + " --format '{{.Name}}'"})
	if err != nil {
		return fmt.Errorf("list swarm secrets: %w", err)
	}
	unused := unusedSecrets(lines(out), keepSecret)
	if len(unused) == 0 {
		return nil
	}
	r.logf("removing %d unused Swarm secret(s)", len(unused))
	inUse, err := r.h.Output(ctx, remote.Cmd{Script: "for s in " + remote.QuoteArgs(unused...) + "; do docker secret rm \"$s\" >/dev/null 2>&1 || echo \"$s\"; done"})
	if err != nil {
		return err
	}
	if l := lines(inUse); len(l) > 0 {
		r.logf("kept %d Swarm secret(s) still in use: %s", len(l), strings.Join(l, ", "))
	}
	return nil
}

// unusedSecrets returns the existing secret names not referenced by any
// retained Release.
func unusedSecrets(existing []string, keep map[string]bool) []string {
	var out []string
	for _, s := range existing {
		if !keep[s] {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

func readPlan(ctx context.Context, h remote.Host, relDir string) (*stackPlan, error) {
	b, err := h.ReadFile(ctx, path.Join(relDir, "plan.json"), false)
	if err != nil {
		return nil, err
	}
	var p stackPlan
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("parse %s/plan.json: %w", relDir, err)
	}
	for _, sp := range p.Services {
		if sp.Proxy != nil {
			if err := sp.Proxy.Validate(); err != nil {
				return nil, fmt.Errorf("parse %s/plan.json: service %s: %w", relDir, sp.Name, err)
			}
		}
	}
	return &p, nil
}

// Rollback implements plan.Runtime: it redeploys a retained Release's stack
// file, re-pointed at the current Release's Swarm secrets and env values
// (or, with d.RollbackReleaseSecrets, the Release's own). No build, no
// release_command; volumes and migrations are not reverted.
func (rt Runtime) Rollback(ctx context.Context, d *plan.Deploy, version string) (_ *release.Release, err error) {
	if len(d.Servers) == 0 || slices.ContainsFunc(d.Servers, func(s plan.NamedHost) bool { return s.Host == nil }) {
		return nil, errors.New("swarm rollback needs open connections to the Destination's Servers")
	}
	if !deploy.ValidVersion(version) {
		return nil, fmt.Errorf("invalid version %q", version)
	}
	start := now()
	h := d.Servers[0].Host
	r := newRunner(d)
	r.setSecrets(d.ServiceSecrets)
	relDir := release.Dir(d.App, d.Destination, version)
	stackFile := path.Join(relDir, "compose.yaml")

	if !rt.LockHeld {
		lock, err := deploy.AcquireLock(ctx, h, d.App, d.Destination, deploy.LockInfo{Performer: d.Performer, Version: version, Command: "rollback", Time: start, OperationID: d.OperationID})
		if err != nil {
			return nil, err
		}
		defer func() {
			if uerr := lock.Unlock(ctx); uerr != nil && err == nil {
				err = uerr
			}
		}()
	}
	if err := deploy.CheckPendingRotations(ctx, h, d.App, d.Destination, nil); err != nil {
		return nil, err
	}
	if _, err := checkSwarm(ctx, d); err != nil {
		return nil, err
	}
	prevVersion, err := currentVersion(ctx, h, r.dir)
	if err != nil {
		return nil, fmt.Errorf("cannot tell which Release is current on %s (nothing was changed): %w", d.Servers[0].Name, err)
	}
	prevPlan, err := planForVersion(ctx, h, d.App, d.Destination, prevVersion)
	if err != nil {
		return nil, fmt.Errorf("current Release %s: %w", prevVersion, err)
	}

	rel, err := deploy.ReadRelease(ctx, h, path.Join(relDir, "release.json"))
	if err != nil {
		return nil, fmt.Errorf("release %s not found on %s: %w", version, d.Servers[0].Name, err)
	}
	if rel.Runtime != "swarm" {
		return nil, fmt.Errorf("release %s was deployed with the %s runtime; switching runtimes is a migration (ADR 0007)", version, rel.Runtime)
	}
	stackYAML, err := h.ReadFile(ctx, stackFile, false)
	if err != nil {
		return nil, fmt.Errorf("release %s has no stack file: %w", version, err)
	}
	if rel.ComposeSHA256 != "" && deploy.SHA256Hex(stackYAML) != rel.ComposeSHA256 {
		return nil, fmt.Errorf("release %s: stack file does not match its recorded sha256", version)
	}
	baseYAML, baseGen, err := deploy.BaseCompose(ctx, h, d.App, d.Destination, rel, stackYAML)
	if err != nil {
		return nil, err
	}
	p, err := readPlan(ctx, h, relDir)
	if err != nil {
		return nil, fmt.Errorf("release %s: %w", version, err)
	}
	desiredRoutes, err := planRoutes(d.App, d.Destination, *p)
	if err != nil {
		return nil, fmt.Errorf("release %s: %w", version, err)
	}
	if _, err := planSwarmProxies(ctx, d, p.needsProxy()); err != nil {
		return nil, err
	}
	hasRoutes := len(desiredRoutes) > 0 || p.hasProxied() || (prevPlan != nil && prevPlan.hasProxied())
	if err := preflightRoutesCheck(ctx, d, desiredRoutes, hasRoutes); err != nil {
		return nil, err
	}
	sec, err := r.planRollbackSecrets(ctx, d, rel, p, stackYAML, baseYAML, baseGen, start.Format("20060102T150405Z")+"-"+version)
	if err != nil {
		return nil, err
	}
	r.secretVals = append(r.secretVals, sec.values...)
	if err := sec.apply(ctx, r, d); err != nil {
		return nil, err
	}
	if len(sec.secrets) > 0 {
		if err := h.Run(ctx, remote.Cmd{Script: "docker secret inspect " + remote.QuoteArgs(sec.secrets...) + " >/dev/null"}); err != nil {
			return nil, fmt.Errorf("release %s: its Swarm secrets are gone (pruned?): %w", version, err)
		}
	}
	if p.EnvFiles && sec.gen != "" {
		if err := h.Run(ctx, remote.Cmd{Script: "test -d " + remote.Quote(release.SecretsDir(d.App, d.Destination, sec.gen))}); err != nil {
			return nil, fmt.Errorf("release %s: secrets generation %s is gone", version, sec.gen)
		}
	}
	if sec.write {
		snap, serr := deploy.SnapshotRelease(ctx, h, relDir)
		if serr != nil {
			return nil, serr
		}
		defer func() {
			if err != nil {
				deploy.RestoreRelease(ctx, h, relDir, snap, r.logf)
			}
		}()
		if sec.base != nil {
			if err := h.WriteFile(ctx, path.Join(relDir, deploy.BaseComposeFile), sec.base, 0o600, false); err != nil {
				return nil, fmt.Errorf("write %s: %w", deploy.BaseComposeFile, err)
			}
		}
		if err := h.WriteFile(ctx, stackFile, sec.yaml, 0o600, false); err != nil {
			return nil, fmt.Errorf("write stack file: %w", err)
		}
		p.Secrets = sec.plan
		if err := deploy.WriteJSON(ctx, h, path.Join(relDir, "plan.json"), p); err != nil {
			return nil, err
		}
	}
	from := sec.from
	if from == "" {
		from = "none"
	}
	if sec.mode == deploy.RollbackSecretsRelease {
		r.logf("secrets: Release %s's own values (generation %s)", version, from)
	} else {
		r.logf("secrets: the current values (from generation %s)", from)
	}

	if err := hook(ctx, d, version, "pre-deploy", nil); err != nil {
		return nil, err
	}
	r.logf("rolling back to %s (volumes, data and migrations are not reverted)", version)
	if p.needsProxy() {
		if err := r.bootProxy(ctx, d, version); err != nil {
			return nil, err
		}
	}
	if err := hook(ctx, d, version, "pre-app-boot", nil); err != nil {
		return nil, err
	}
	if err := r.deployStack(ctx, stackFile, r.stack, true, registryAuth(d, *p), stackServiceNames(*p)...); err != nil {
		return nil, err
	}
	if err := r.routes(ctx, d, *p, prevPlan); err != nil {
		return nil, err
	}
	if prevVersion != "" && prevVersion != "." && prevVersion != version {
		prevPath := path.Join(release.Dir(d.App, d.Destination, prevVersion), "release.json")
		if pr, err := deploy.ReadRelease(ctx, h, prevPath); err == nil {
			pr.Status = "rolled_back"
			_ = deploy.WriteJSON(ctx, h, prevPath, pr)
		}
	}
	rel.Status = "deployed"
	rel.DeployedAt = start
	rel.Performer = d.Performer
	sec.record(rel)
	if err := r.finish(ctx, d, rel); err != nil {
		return nil, err
	}
	if d.OnCommitted != nil {
		for _, srv := range d.Servers {
			d.OnCommitted(srv.Name)
		}
	}
	if err := hook(ctx, d, version, "post-app-boot", nil); err != nil {
		return rel, err
	}
	secs := int(now().Sub(start).Round(time.Second) / time.Second)
	if err := hook(ctx, d, version, "post-deploy", map[string]string{"YOHO_RUNTIME": strconv.Itoa(secs)}); err != nil {
		return rel, err
	}
	r.logf("rolled back to %s", version)
	return rel, nil
}

// Releases implements plan.Runtime: Releases on the manager, newest first.
func (Runtime) Releases(ctx context.Context, d *plan.Deploy) ([]release.Release, error) {
	if len(d.Servers) == 0 || d.Servers[0].Host == nil {
		return nil, errors.New("no Server")
	}
	return deploy.ListReleases(ctx, d.Servers[0].Host, d.App, d.Destination)
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func (r *runner) reportConvergence(ctx context.Context, stack string, before, after map[string]svcStatus, pending, failed []string) {
	if r.onService == nil {
		return
	}
	if r.reported == nil {
		r.reported = map[string]string{}
	}
	for _, name := range sortedKeys(after) {
		a := after[name]
		b, existed := before[name]
		state := "unchanged"
		if !existed || a.UpdateStarted != "" && a.UpdateStarted != b.UpdateStarted {
			state = "attempted"
			if !slices.Contains(pending, name) && !slices.Contains(failed, name) {
				state = "changed"
			}
		}
		if r.reported[name] != state {
			r.reported[name] = state
			r.onService(ctx, strings.TrimPrefix(name, stack+"_"), state)
		}
	}
}
