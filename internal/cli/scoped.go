package cli

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/build"
	"github.com/yoho-build/yoho/internal/composefile"
	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/dash"
	"github.com/yoho-build/yoho/internal/deploy"
	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/transport"
	"github.com/yoho-build/yoho/internal/version"
)

// DefaultGateUser is the Unix user Members log in as.
const DefaultGateUser = "yoho-gate"

// scopedCommands run through the Gate, or never connect at all.
var scopedCommands = []string{
	"deploy", "plan", "rollback", "releases",
	"app ps", "app logs", "app stats",
	"tui", "ui",
	"config check", "config show",
}

// scopedCommand reports whether cmd (its path below the root) works with
// scoped access.
func scopedCommand(cmd *cobra.Command) bool {
	path := cmd.Name()
	for c := cmd.Parent(); c != nil && c.HasParent(); c = c.Parent() {
		path = c.Name() + " " + path
	}
	return slices.Contains(scopedCommands, path)
}

// scopedAccess reports whether dest is reached through the Gate: its
// access setting, overridden by YOHO_ACCESS (operator or scoped), so an
// operator and a team can share one Yoho file.
func scopedAccess(dest config.Destination, getenv func(string) string) (bool, error) {
	mode := dest.Access
	if v := strings.TrimSpace(getenv("YOHO_ACCESS")); v != "" {
		mode = v
	}
	switch mode {
	case "", "operator":
		return false, nil
	case "scoped":
		return true, nil
	}
	return false, fmt.Errorf("YOHO_ACCESS=%q must be operator or scoped", mode)
}

// sshOptions are the ssh options of the Destination's Servers.
func (a *app) sshOptions() remote.SSHOptions {
	var o remote.SSHOptions
	if a.dest.SSH != nil && a.dest.SSH.Via == "cloudflare" {
		o.CloudflareHostname = a.dest.SSH.Hostname
	}
	return o
}

func (a *app) gateUser() string {
	if a.dest.GateUser != "" {
		return a.dest.GateUser
	}
	return DefaultGateUser
}

// tailnetGate reports whether Members reach the Gate from a tailnet.
func (a *app) tailnetGate() bool { return a.dest.GateNetwork == gate.NetworkTailscale }

// gateTarget is the ssh target of the Gate user: gate_address, else the
// Server's ssh target with the Gate user.
func (a *app) gateTarget() (string, error) {
	addr := a.dest.GateAddress
	if addr == "" {
		addr = a.cfg.Servers[a.dest.Servers[0]].SSH
	}
	return remote.WithUser(addr, a.gateUser())
}

// openGate connects to the Gate of the Destination's Server.
func (a *app) openGate() (*remote.Gate, string, error) {
	if a.tsnetGate() {
		return a.openTsnetGate()
	}
	name := a.dest.Servers[0]
	target, err := a.gateTarget()
	if err != nil {
		return nil, "", err
	}
	o := a.sshOptions()
	if a.tailnetGate() {
		// The tailnet Gate is reached over the tailnet, not a Cloudflare
		// Tunnel. It accepts any key (the tailnet identity is the
		// credential), but ssh must offer one: Yoho's own, always.
		o.CloudflareHostname = ""
		cfg, cerr := os.UserConfigDir()
		key, err := tailnetIdentity(cfg, cerr, sshKeygen)
		if err != nil {
			return nil, "", err
		}
		o.ExtraArgs = append(o.ExtraArgs, tailnetKeyArgs(key)...)
	}
	if gateSSHOptions != nil {
		o = gateSSHOptions(o)
	}
	s, err := remote.NewSSH(name, target, false, o)
	if err != nil {
		return nil, "", err
	}
	return remote.NewGate(s, a.cfg.App, a.destName), target, nil
}

// gateSSHOptions, when set, adjusts the Gate's ssh options; tests run a
// Gate in-process through it.
var gateSSHOptions func(remote.SSHOptions) remote.SSHOptions

// gateCall runs one verb, reporting Gate refusals with their hints.
func (a *app) gateCall(ctx context.Context, verb string, args any, payload io.Reader, out io.Writer, result any) error {
	g, _, err := a.openGate()
	if err != nil {
		return a.fail(err)
	}
	defer g.Close()
	g.OnAccepted = func() { markScopedMutation(ctx) }
	if err := g.Call(ctx, verb, args, payload, out, result); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return a.gateFail(err)
	}
	return nil
}

func (a *app) gateFail(err error) error {
	var ge *remote.GateError
	if errors.As(err, &ge) {
		ge = refusalHint(ge)
		a.ui.Error(ge, ge.Hint)
		return &silentError{ge}
	}
	return a.fail(err)
}

// olderGateHint is the hint for an argument the Gate does not know.
const olderGateHint = "the Server's Gate is older than this CLI; ask the operator to update it: `yoho access install -d DESTINATION`, run from the App's repository, installs their yoho version as the Gate"

// refusalHint adds a hint to a Gate error that has none: olderGateHint
// when the Gate refuses an argument, x-yoho key or verb it does not know
// (it decodes them strictly), e.g. a logs filter sent to a Gate of v0.5.9
// or older, x-yoho.check to one of v0.7.1 or older, or plan before it
// existed, and
// badPatternHint when the Server's grep refuses a --grep -E pattern.
func refusalHint(ge *remote.GateError) *remote.GateError {
	hint := ""
	switch {
	case ge.Hint != "":
	case ge.Code == "invalid" && strings.Contains(ge.Message, ": bad arguments: json: unknown field "),
		ge.Code == "invalid" && strings.HasPrefix(ge.Message, "unknown verb "):
		hint = olderGateHint
	case ge.Code == "invalid" && strings.Contains(ge.Message, "x-yoho: unknown key "):
		// The CLI checked the compose before sending it, so an x-yoho key
		// the Gate does not know (check, on Gates of v0.7.1 or older) is newer.
		hint = olderGateHint
	case strings.Contains(ge.Message, "invalid --grep pattern"):
		hint = badPatternHint
	}
	if hint == "" {
		return ge
	}
	c := *ge
	c.Hint = hint
	return &c
}

// gateAttachFor / gateAttachDelay bound reconnects after a dropped SSH
// session: a tunnel whose connector the rollout restarts comes back only
// when that Service is healthy again. Tests shrink them.
var (
	gateAttachFor   = 10 * time.Minute
	gateAttachDelay = 5 * time.Second
)

// gateCallOrAttach runs verb, and if the SSH session drops mid-rollout
// reconnects with attach so the client reads the worker's outcome. The
// rollout id makes sure it reads this rollout's outcome, not an earlier
// one; Gates that predate rollouts (h.Rollouts false) get neither.
func (a *app) gateCallOrAttach(ctx context.Context, g *remote.Gate, h *gate.HelloResult, verb string, args any, payload io.Reader, out io.Writer, result any) error {
	if h != nil && h.Rollouts {
		id := operationID(ctx)
		if id == "" {
			id = rand.Text()
		}
		a.ui.Event("rollout", "", map[string]any{"rollout_id": id})
		switch x := args.(type) {
		case gate.DeployArgs:
			x.Rollout = id
			args = x
		case gate.RollbackArgs:
			x.Rollout = id
			args = x
		}
	}
	g.OnAccepted = func() { markScopedMutation(ctx) }
	err := g.Call(ctx, verb, args, payload, out, result)
	if !remote.IsDisconnect(err) || remote.IsDialError(err) || h == nil || !h.Rollouts {
		return err
	}
	if a.tsnetGate() {
		a.ui.Warn("connection to the Gate dropped; waiting for the rollout on the Server")
	} else {
		a.ui.Warn("SSH session dropped; waiting for the rollout on the Server")
	}
	switch x := args.(type) {
	case gate.DeployArgs:
		x.Attach, x.Archive, x.PartialArchive = true, false, false
		args = x
	case gate.RollbackArgs:
		x.Attach = true
		args = x
	}
	var last error = err
	for deadline := time.Now().Add(gateAttachFor); time.Now().Before(deadline); {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(gateAttachDelay):
		}
		g2, _, herr := a.hello(ctx, verb)
		if herr != nil {
			last = herr
			continue
		}
		g2.OnAccepted = g.OnAccepted
		last = g2.Call(ctx, verb, args, nil, out, result)
		g2.Close()
		if last == nil || !remote.IsDisconnect(last) {
			return last
		}
	}
	if last == nil {
		last = err
	}
	return fmt.Errorf("%w\nthe rollout may still be running on the Server; see `yoho releases`", last)
}

// gateHint is the step hint when the Gate cannot be reached.
func (a *app) gateHint(target string) string {
	if a.tsnetGate() {
		return a.tsnetGateHint(a.tsnetGateAddr())
	}
	if a.tailnetGate() {
		return "check that this machine is on the tailnet (`tailscale status`), that the tailnet policy grants you tcp:22 on the Server, " +
			"and that the operator added you with `yoho access add NAME --tailscale LOGIN` (CI: --tailscale-tag TAG); try `ssh " + target + "`"
	}
	h := "check that `ssh " + target + "` reaches the Gate: the operator runs `yoho access install` and `yoho access key add` with your public key"
	if a.dest.SSH != nil {
		h += "; you are logged in to Cloudflare Access (or TUNNEL_SERVICE_TOKEN_ID/SECRET are set in CI)"
	}
	return h
}

// hello connects and checks the Member may run verb.
func (a *app) hello(ctx context.Context, verb string) (*remote.Gate, *gate.HelloResult, error) {
	g, target, err := a.openGate()
	if err != nil {
		return nil, nil, a.fail(err)
	}
	step := a.ui.Step(g.Name(), "Connect %s (scoped)", target)
	var h gate.HelloResult
	if err := g.Call(ctx, gate.VerbHello, nil, nil, nil, &h); err != nil {
		g.Close()
		var ge *remote.GateError
		if errors.As(err, &ge) {
			step.Fail(err, ge.Hint)
		} else {
			step.Fail(err, a.gateHint(target))
		}
		return nil, nil, &silentError{err}
	}
	if !slices.Contains(h.Verbs, verb) {
		g.Close()
		err := fmt.Errorf("Member %s may not %s %s/%s (allowed: %s)", h.Member, verb, a.cfg.App, a.destName, strings.Join(h.Verbs, ", "))
		step.Fail(err, "ask the operator: `yoho access add "+h.Member+" --verbs ...`")
		return nil, nil, &silentError{err}
	}
	step.Done("Member " + h.Member)
	return g, &h, nil
}

// scopedReleases fetches the Release list through the Gate.
func (a *app) scopedReleases(ctx context.Context, g *remote.Gate) ([]release.Release, error) {
	var rels []release.Release
	err := g.Call(ctx, gate.VerbReleases, nil, nil, nil, &rels)
	return rels, err
}

// scopedDeploy is `yoho deploy` through the Gate: build locally, ship the
// images to the Gate (or through the Registry), send the resolved compose
// project. Secrets are never resolved here; the Gate uses the values the
// operator pushed. Hooks run on this machine around the Gate call.
func (a *app) scopedDeploy(ctx context.Context, ver string, skipBuild bool) (err error) {
	u := a.ui
	start := time.Now()
	defer func() {
		if err != nil {
			u.Finished(err, "")
		}
	}()
	if loc := a.cfg.Builder.Location; loc != "" && loc != "local" {
		return &validationError{fmt.Errorf("builder.location=%s is not available with scoped access\nhint: build on this machine (builder.location: local); the Gate only receives finished images", loc)}
	}
	if ver, err = a.resolveDeployVersion(ver); err != nil {
		return err
	}
	if version.IsUncommitted(ver) {
		u.Warn("deploying uncommitted changes as %s", ver)
	}
	u.Title("Deploying %s@%s to %s (scoped)", a.cfg.App, shortVersion(ver), a.destName)

	r, err := a.scopedLoad(ctx)
	if err != nil {
		return err
	}

	if len(a.scopedImages(r.Project, ver)) > 0 {
		if _, err := a.scopedTransport(nil); err != nil {
			return err
		}
	}
	hook := a.hookFunc(ver, "deploy", nil)
	if err = hook(ctx, "pre-connect", nil); err != nil {
		return err
	}
	g, hello, err := a.hello(ctx, gate.VerbDeploy)
	if err != nil {
		return err
	}
	defer g.Close()
	hook = a.hookFunc(ver, "deploy", []plan.NamedHost{{Name: g.Name(), Server: config.Server{SSH: g.Target()}}})

	images := a.scopedImages(r.Project, ver)
	var built []string
	if !skipBuild && len(images) > 0 {
		if built, err = a.scopedBuild(ctx, r, ver, hello.Platform, hook); err != nil {
			return err
		}
	} else {
		for _, ref := range images {
			built = append(built, ref)
		}
		sort.Strings(built)
	}

	args := gate.DeployArgs{Version: ver, Performer: performer()}
	var ship scopedShipment
	if len(built) > 0 {
		if ship, err = a.scopedShip(ctx, g, hello, built, hello.Platform); err != nil {
			return err
		}
		if ship.Cleanup != nil {
			defer ship.Cleanup()
		}
		if ship.Payload != nil {
			defer ship.Payload.Close() // stops save/writer if the Gate refused early
		}
		args.Pull = ship.Pull
		args.Archive = ship.Payload != nil && !ship.Partial
		args.PartialArchive = ship.Payload != nil && ship.Partial
	}
	if args.Built, args.Compose, err = scopedResolve(r.Project, images); err != nil {
		return err
	}

	if err = hook(ctx, "pre-deploy", nil); err != nil {
		return err
	}
	step := u.Step(g.Name(), "Deploy %s through the Gate", shortVersion(ver))
	var rel release.Release
	err = a.gateCallOrAttach(ctx, g, hello, gate.VerbDeploy, args, ship.Payload, step.Output(), &rel)
	var ge *remote.GateError
	if err != nil && errors.As(err, &ge) && ge.Code == "missing-blobs" && ship.Partial && ship.FullFallback != nil {
		if ship.Payload != nil {
			ship.Payload.Close()
		}
		u.Warn("cached layer vanished on the Server; retrying with full image archive")
		fb, ferr := ship.FullFallback()
		if ferr == nil {
			defer fb.Close()
			args.Archive = true
			args.PartialArchive = false
			err = a.gateCallOrAttach(ctx, g, hello, gate.VerbDeploy, args, fb, step.Output(), &rel)
		} else {
			err = ferr
		}
	}
	if err != nil {
		hint := "see `yoho app ps` and `yoho releases`"
		if errors.As(err, &ge) && ge.Hint != "" {
			hint = ge.Hint
		}
		step.Fail(err, hint)
		return &silentError{err}
	}
	step.Done()
	if err = hook(ctx, "post-deploy", nil); err != nil {
		return err
	}
	u.Finished(nil, fmt.Sprintf("Deployed %s@%s to %s in %s", a.cfg.App, shortVersion(rel.Version), a.destName, time.Since(start).Round(100*time.Millisecond)))
	return nil
}

// scopedLoad loads and checks the compose project for a scoped deploy or
// plan. Secret values live on the Server, so every referenced key is known.
func (a *app) scopedLoad(ctx context.Context) (*composefile.Result, error) {
	u := a.ui
	step := u.Step("", "Load compose")
	r, err := a.compose(ctx)
	if err != nil {
		step.Fail(err, "run `yoho config check`")
		return nil, &silentError{&validationError{err}}
	}
	var keys []string
	for _, e := range r.Ext {
		for _, ref := range e.Secrets {
			keys = append(keys, ref.Key)
		}
		for k := range e.Generate {
			keys = append(keys, k)
		}
	}
	findings := composefile.Check(r, "compose", keys)
	findings = append(findings, composefile.CheckCloudflareSSH(a.destName, a.dest, r.Project)...)
	for _, f := range findings {
		u.Finding(f.Level, f.Service, f.Message)
	}
	if composefile.HasErrors(findings) {
		err = errors.New("compose check failed")
		step.Fail(err, "fix the errors above, then `yoho config check`")
		return nil, &silentError{&validationError{err}}
	}
	step.Done(fmt.Sprintf("%d services", len(r.Project.Services)))
	return r, nil
}

// scopedImages is the image each built Service gets for ver.
func (a *app) scopedImages(p *types.Project, ver string) map[string]string {
	images := map[string]string{}
	for _, name := range sortedKeys(p.Services) {
		if p.Services[name].Build != nil {
			images[name] = build.ImageName(a.cfg.Registry, a.cfg.App, a.destName, name, ver)
		}
	}
	return images
}

// scopedResolve is what a scoped deploy or plan sends: the built Services
// and the resolved compose, with build sections replaced by images.
func scopedResolve(p *types.Project, images map[string]string) ([]string, string, error) {
	built := builtServices(p, images)
	composefile.StripBuild(p, images)
	compose, err := composefile.Resolved(p)
	if err != nil {
		return nil, "", err
	}
	return built, string(compose), nil
}

// scopedPlan is `yoho plan` through the Gate: the compose a deploy of ver
// would send, compared on the Server with what runs. Nothing is built,
// shipped or pulled, and no secrets are loaded here. The Gate vets and
// hardens the compose as it does for a deploy, so the plan shows what a
// scoped deploy would change. It needs the deploy grant.
func (a *app) scopedPlan(ctx context.Context, ver string) (changes []plan.Change, err error) {
	u := a.ui
	defer func() {
		if err != nil {
			u.Finished(err, "")
		}
	}()
	if ver, err = a.resolveDeployVersion(ver); err != nil {
		return nil, err
	}
	u.Title("Planning %s@%s on %s (scoped)", a.cfg.App, shortVersion(ver), a.destName)
	r, err := a.scopedLoad(ctx)
	if err != nil {
		return nil, err
	}
	built, compose, err := scopedResolve(r.Project, a.scopedImages(r.Project, ver))
	if err != nil {
		return nil, err
	}
	if len(built) > 0 {
		if _, err := a.scopedTransport(nil); err != nil {
			return nil, err
		}
	}
	g, h, err := a.hello(ctx, gate.VerbDeploy)
	if err != nil {
		return nil, err
	}
	defer g.Close()
	step := u.Step(g.Name(), "Plan %s through the Gate", shortVersion(ver))
	if !h.Plan {
		err := errors.New("the Server's Gate cannot plan")
		step.Fail(err, olderGateHint)
		return nil, &silentError{&validationError{err}}
	}
	if err := g.Call(ctx, gate.VerbPlan, gate.PlanArgs{Version: ver, Compose: compose, Built: built}, nil, step.Output(), &changes); err != nil {
		hint := "see `yoho releases` and `yoho app ps`"
		var ge *remote.GateError
		if errors.As(err, &ge) {
			if ge = refusalHint(ge); ge.Hint != "" {
				hint = ge.Hint
			}
		}
		step.Fail(err, hint)
		return nil, &silentError{&validationError{err}}
	}
	if len(built) > 0 {
		decision, _ := a.scopedTransport(h)
		a.transportDecision(g.Name(), decision)
	}
	step.Done()
	for _, w := range deploy.ProxyDriftWarnings(changes) {
		a.ui.Warn("%s (shared Proxy changes require an operator)", w)
	}
	u.Plan(changes)
	return changes, nil
}

// scopedBuild builds the App's images on this machine for the Server's
// platform and returns the built references.
func (a *app) scopedBuild(ctx context.Context, r *composefile.Result, ver, serverPlatform string, hook plan.HookFunc) ([]string, error) {
	u := a.ui
	if serverPlatform == "" {
		return nil, errors.New("the Gate did not report the Server's platform")
	}
	platform, err := pickPlatform(serverPlatform, a.cfg.Builder.Platforms)
	if err != nil {
		return nil, err
	}
	if err := hook(ctx, "pre-build", nil); err != nil {
		return nil, err
	}
	var bargs []string
	var benv []string
	if len(a.cfg.Builder.Secrets) > 0 {
		// Build secrets (e.g. a package registry token) are the Member's own.
		store, err := a.loadSecrets(ctx, nil)
		if err != nil {
			return nil, err
		}
		if bargs, benv, err = store.BuildxArgs(a.cfg.Builder.Secrets); err != nil {
			return nil, err
		}
	}
	step := u.Step("", "Build images for %s", platform)
	eng, why := build.ResolveEngine(a.cfg.Builder, runtime.GOOS, runtime.GOARCH, exec.LookPath, nil)
	u.Info("  engine: %s (%s)", eng, why)
	imgs, err := build.Images(ctx, build.Options{
		Dir: a.dir, App: a.cfg.App, Destination: a.destName, Version: ver,
		Project: r.Project, Builder: a.cfg.Builder, Registry: a.cfg.Registry,
		Platforms: []string{platform}, BuildEnv: benv, BuildSecretArgs: bargs,
		Out: step.Output(),
	})
	if err != nil {
		step.Fail(err, "rerun with -v to see the full build output")
		return nil, &silentError{&validationError{err}}
	}
	var built []string
	for _, im := range imgs {
		if !im.Built {
			continue
		}
		if im.Engine == transport.EngineContainer {
			err := errors.New("images built with Apple container cannot be shipped through the Gate yet")
			step.Fail(err, "set builder.engine: docker")
			return nil, &silentError{&validationError{err}}
		}
		built = append(built, im.Ref)
	}
	sort.Strings(built)
	step.Done(strings.Join(built, ", "))
	return built, nil
}

// scopedTransport resolves the Gate's supported image transfer modes.
func (a *app) scopedTransport(h *gate.HelloResult) (transport.Decision, error) {
	switch a.cfg.Transport.Mode {
	case transport.MethodPussh:
		return transport.Decision{}, errors.New("transport.mode pussh is not available through the Gate; set transport.mode: auto, load, or registry")
	case transport.MethodRegistry:
		return transport.Decision{Mode: transport.MethodRegistry, Reason: "explicit transport"}, nil
	case transport.MethodLoad:
		return transport.Decision{Mode: transport.MethodLoad, Reason: "explicit transport"}, nil
	default:
		if h == nil {
			return transport.Fallback("gate"), nil
		}
		if h.LayerUpload {
			return transport.Decision{Mode: transport.MethodLayers, Reason: "Gate layer-aware upload available"}, nil
		}
		switch h.LayerUploadUnavailable {
		case "store":
			return transport.Fallback("gate-store"), nil
		case "ctr":
			return transport.Fallback("gate-ctr"), nil
		default:
			return transport.Fallback("gate-old"), nil
		}
	}
}

var (
	scopedLocalFingerprints = transport.LocalFingerprints
	scopedSaveArchiveToFile = transport.SaveArchiveToFile
	scopedSaveArchive       = transport.SaveArchive
)

type scopedShipment struct {
	Payload      io.ReadCloser
	Partial      bool
	Pull         []string
	FullFallback func() (io.ReadCloser, error)
	Cleanup      func()
}

func gzipFileStream(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		defer f.Close()
		gz, _ := gzip.NewWriterLevel(pw, gzip.BestSpeed)
		_, err := io.Copy(gz, f)
		if cerr := gz.Close(); err == nil {
			err = cerr
		}
		pw.CloseWithError(err)
	}()
	return pr, nil
}

// scopedShip prepares the image payload to stream with the deploy request
// (empty when the Server has every image), using layer-aware partial OCI
// archives when supported by the Gate, or pushing to the Registry.
func (a *app) scopedShip(ctx context.Context, g *remote.Gate, h *gate.HelloResult, built []string, platform string) (scopedShipment, error) {
	decision, err := a.scopedTransport(h)
	if err != nil {
		return scopedShipment{}, err
	}
	step := a.ui.Step("", "Ship %d image(s)", len(built))
	if a.cfg.Transport.Mode == transport.MethodRegistry {
		if a.cfg.Registry == nil {
			err := errors.New("transport.mode registry needs a registry")
			step.Fail(err, "configure registry, or use transport.mode auto")
			return scopedShipment{}, &silentError{err}
		}
		a.transportDecision(g.Name(), decision)
		if err := transport.PushRegistry(ctx, built, step.Output()); err != nil {
			step.Fail(err, "log in to the registry with `docker login`")
			return scopedShipment{}, &silentError{err}
		}
		step.Done("pushed; the Server pulls them")
		return scopedShipment{Pull: built}, nil
	}
	fps, err := scopedLocalFingerprints(ctx, built, platform)
	if err != nil {
		step.Fail(err, "")
		return scopedShipment{}, &silentError{err}
	}
	var missing []string
	if err := g.Call(ctx, "images", gate.ImagesArgs{Images: fps}, nil, nil, &missing); err != nil {
		step.Fail(err, "")
		return scopedShipment{}, &silentError{err}
	}
	if len(missing) == 0 {
		step.Done("already on the Server")
		return scopedShipment{}, nil
	}
	if a.cfg.Transport.Mode != transport.MethodLoad && h != nil && h.LayerUpload {
		tmpDir, err := os.MkdirTemp("", "yoho-gate-ship-")
		if err != nil {
			step.Fail(err, "")
			return scopedShipment{}, &silentError{err}
		}
		cleanup := func() { os.RemoveAll(tmpDir) }
		tarPath := filepath.Join(tmpDir, "images.tar")
		if err := scopedSaveArchiveToFile(ctx, missing, platform, tarPath); err != nil {
			cleanup()
			step.Fail(err, "")
			return scopedShipment{}, &silentError{err}
		}
		f, err := os.Open(tarPath)
		if err != nil {
			cleanup()
			step.Fail(err, "")
			return scopedShipment{}, &silentError{err}
		}
		fullStream := func() (io.ReadCloser, error) { return gzipFileStream(tarPath) }
		arc, idxErr := transport.IndexOCIArchive(f, platform, missing)
		if idxErr != nil {
			f.Close()
			a.transportDecision(g.Name(), transport.Fallback("gate-oci"))
			pr, ferr := fullStream()
			if ferr != nil {
				cleanup()
				step.Fail(ferr, "")
				return scopedShipment{}, &silentError{ferr}
			}
			step.Done(fmt.Sprintf("%d streamed with the deploy", len(missing)))
			return scopedShipment{Payload: pr, Cleanup: cleanup}, nil
		}
		var blobsRes gate.BlobsResult
		if berr := g.Call(ctx, gate.VerbBlobs, gate.BlobsArgs{Digests: arc.LayerDigests}, nil, nil, &blobsRes); berr != nil {
			f.Close()
			a.transportDecision(g.Name(), transport.Fallback("gate"))
			pr, ferr := fullStream()
			if ferr != nil {
				cleanup()
				step.Fail(ferr, "")
				return scopedShipment{}, &silentError{ferr}
			}
			step.Done(fmt.Sprintf("%d streamed with the deploy", len(missing)))
			return scopedShipment{Payload: pr, Cleanup: cleanup}, nil
		}
		if len(blobsRes.Present) == 0 {
			f.Close()
			a.transportDecision(g.Name(), transport.Decision{Mode: transport.MethodLayers, Reason: "Gate layer-aware upload (no cached layers yet; full archive)"})
			pr, ferr := fullStream()
			if ferr != nil {
				cleanup()
				step.Fail(ferr, "")
				return scopedShipment{}, &silentError{ferr}
			}
			step.Done(fmt.Sprintf("%d streamed with the deploy (0/%d layers cached)", len(missing), len(arc.LayerDigests)))
			return scopedShipment{Payload: pr, Cleanup: cleanup}, nil
		}
		missingLayers := transport.MissingBlobs(arc.LayerDigests, blobsRes.Present)
		a.transportDecision(g.Name(), transport.Decision{
			Mode:   transport.MethodLayers,
			Reason: fmt.Sprintf("Gate layer-aware upload (%d/%d layers reused)", len(blobsRes.Present), len(arc.LayerDigests)),
		})
		pr, pw := io.Pipe()
		go func() {
			defer f.Close()
			pw.CloseWithError(transport.WritePartialOCIArchive(pw, f, arc, blobsRes.Present, true))
		}()
		step.Done(fmt.Sprintf("%d image(s), %d/%d layer(s) streamed (%d reused)", len(missing), len(missingLayers), len(arc.LayerDigests), len(blobsRes.Present)))
		return scopedShipment{Payload: pr, Partial: true, FullFallback: fullStream, Cleanup: cleanup}, nil
	}

	a.transportDecision(g.Name(), decision)
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(scopedSaveArchive(ctx, missing, platform, pw)) }()
	step.Done(fmt.Sprintf("%d streamed with the deploy", len(missing)))
	return scopedShipment{Payload: pr}, nil
}

// scopedRollback is `yoho rollback` through the Gate.
func (a *app) scopedRollback(ctx context.Context, v string) error {
	g, h, err := a.hello(ctx, gate.VerbRollback)
	if err != nil {
		a.ui.Finished(err, "")
		return err
	}
	defer g.Close()
	// The Gate resolves a short version itself, so rolling back needs only
	// the rollback grant (not releases).
	target := v
	a.ui.Title("Rolling back %s on %s to %s (scoped)", a.cfg.App, a.destName, shortVersion(target))
	a.ui.Warn("volumes and database migrations are not reverted")
	step := a.ui.Step(g.Name(), "Redeploy %s", shortVersion(target))
	var rel release.Release
	if err := a.gateCallOrAttach(ctx, g, h, gate.VerbRollback, gate.RollbackArgs{Version: target, Performer: performer()}, nil, step.Output(), &rel); err != nil {
		step.Fail(err, hintFor(err, "see `yoho releases`"))
		a.ui.Finished(err, "")
		return &silentError{err}
	}
	step.Done()
	a.ui.Finished(nil, "Rolled back to "+shortVersion(rel.Version))
	return nil
}

// scopedStats prints docker stats through the Gate. The Gate has no
// terminal, so the live view polls snapshots.
func (a *app) scopedStats(cmd *cobra.Command, services []string, live bool) error {
	ctx := cmd.Context()
	args := gate.StatsArgs{ServicesArgs: gate.ServicesArgs{Services: services}, JSON: a.g.json}
	if !live {
		return a.gateCall(ctx, gate.VerbStats, args, nil, cmd.OutOrStdout(), nil)
	}
	g, _, err := a.openGate()
	if err != nil {
		return a.fail(err)
	}
	defer g.Close()
	for {
		var buf strings.Builder
		err := g.Call(ctx, gate.VerbStats, args, nil, &buf, nil)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return a.gateFail(err)
		}
		fmt.Fprint(cmd.OutOrStdout(), "\x1b[H\x1b[2J"+buf.String())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

// gateReader is a dash.Reader through the Gate.
type gateReader struct{ g *remote.Gate }

func (r gateReader) Server(ctx context.Context) (dash.Server, error) {
	var s dash.Server
	err := r.g.Call(ctx, gate.VerbDash, nil, nil, nil, &s)
	return s, err
}

func (r gateReader) Logs(ctx context.Context, container string, lines int, f dash.LogFilter) (string, error) {
	var b strings.Builder
	var n *int
	if lines > 0 {
		n = gate.LinesArg(lines)
	}
	err := r.g.Call(ctx, gate.VerbLogs, gate.LogsArgs{Container: container, Lines: n, Timestamps: true, LogFilter: f}, nil, &b, nil)
	var ge *remote.GateError
	if errors.As(err, &ge) {
		err = refusalHint(ge)
	}
	return b.String(), err
}

// scopedDashSource is dashSource through the Gate.
func (a *app) scopedDashSource(cmd *cobra.Command, interval time.Duration) (*dash.Live, func(), error) {
	g, _, err := a.hello(cmd.Context(), gate.VerbDash)
	if err != nil {
		return nil, nil, err
	}
	src := &dash.Source{App: a.cfg.App, Destination: a.destName, Runtime: "compose", Root: a.root(),
		Targets: []dash.Target{{Name: a.dest.Servers[0], SSH: g.Target(), Reader: gateReader{g}}},
		// Releases come with the dash verb.
		Releases: func(context.Context, remote.Host) ([]release.Release, error) { return nil, nil },
	}
	return &dash.Live{Src: src, MaxAge: interval * 4 / 5}, func() { g.Close() }, nil
}

// tailnetKeyArgs offers only Yoho's own key to a tailnet Gate: never agent
// or default keys, which can exhaust MaxAuthTries or prompt for a
// hardware key, and carry no authority there anyway.
func tailnetKeyArgs(key string) []string {
	return []string{"-i", key, "-o", "IdentitiesOnly=yes"}
}
