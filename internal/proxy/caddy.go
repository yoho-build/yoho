package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// DrainTimeout is a warning: the new route is live, but an old target still
// had in-flight requests when drain_timeout elapsed.
type DrainTimeout struct {
	Route   string
	Pending []string
}

func (e *DrainTimeout) Error() string {
	return "drain timed out for " + e.Route + ": " + strings.Join(e.Pending, ", ")
}

func NoteDrain(err error) (warning string, rest error) {
	var drained *DrainTimeout
	if errors.As(err, &drained) {
		return drained.Error(), nil
	}
	return "", err
}

// NormalizeRoute makes a List route and a spec route comparable: running
// state, root path "/", lowercased hosts. Kamal lists the catch-all as "*",
// which folds to "" (a literal "*" is indistinguishable in that list).
func NormalizeRoute(r Route) Route {
	r.State = "running"
	if len(r.PathPrefixes) == 0 {
		r.PathPrefixes = []string{"/"}
	}
	norms := make([]string, len(r.PathPrefixes))
	for i, p := range r.PathPrefixes {
		norms[i] = normPrefix(p)
	}
	r.PathPrefixes = norms
	if len(r.Hosts) == 0 {
		r.Hosts = []string{""}
	}
	hosts := make([]string, len(r.Hosts))
	for i, h := range r.Hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "*" {
			h = ""
		}
		hosts[i] = h
	}
	sort.Strings(hosts)
	sort.Strings(r.PathPrefixes)
	r.Hosts = hosts
	return r
}

// RouteFromSpec projects a spec into the List route shape.
func RouteFromSpec(rt RouteSpec, tls bool) Route {
	hosts, _ := splitHosts(rt.Options.Hosts)
	prefixes := rt.Options.PathPrefixes
	if len(prefixes) == 0 {
		prefixes = []string{"/"}
	}
	return NormalizeRoute(Route{
		Service: rt.Name, Hosts: hosts, PathPrefixes: prefixes,
		Target: strings.Join(rt.Targets, ","), State: "running", TLS: tls,
	})
}

func effectiveTLS(routes []RouteSpec) map[string]bool {
	out := map[string]bool{}
	entries, err := expandEntries(routes)
	if err != nil {
		for _, rt := range routes {
			out[rt.Name] = rt.Options.TLS || rt.Options.TLSOnDemandURL != ""
		}
		return out
	}
	for _, e := range entries {
		if e.tls {
			out[e.spec.Name] = true
		}
	}
	return out
}

func routesFromState(st caddyState) []Route {
	tls := effectiveTLS(st.Routes)
	out := make([]Route, 0, len(st.Routes))
	for _, rt := range st.Routes {
		out = append(out, RouteFromSpec(rt, tls[rt.Name]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out
}

func deployCaddy(ctx context.Context, host remote.Host, cfg config.ProxyConfig, spec RouteSpec) error {
	snap, err := readSnapshot(ctx, host)
	if err != nil {
		return err
	}
	if snap.Kind != KindCaddy {
		return kindChanged(host.Name(), snap.Kind)
	}
	if err := probeSpec(ctx, host, spec); err != nil {
		return err
	}
	var prev []string
	err = commitCaddy(ctx, host, "", DefaultOpTiming(), func(st caddyState) (caddyState, error) {
		prev = targetsOf(st.Routes, spec.Name)
		st.Routes = upsertRoute(st.Routes, spec)
		return st, nil
	})
	if err != nil {
		return err
	}
	if err := drainTargets(ctx, host, spec, prev); err != nil {
		return err
	}
	return nil
}

func removeCaddyRoute(ctx context.Context, host remote.Host, name, fenceOwner string) error {
	snap, err := readSnapshot(ctx, host)
	if err != nil {
		return err
	}
	if snap.Status == "absent" {
		return fmt.Errorf("proxy remove %s: %s is not running", name, ContainerName)
	}
	if snap.Kind != KindCaddy {
		return kindChanged(host.Name(), snap.Kind)
	}
	return commitCaddy(ctx, host, fenceOwner, DefaultOpTiming(), func(st caddyState) (caddyState, error) {
		next := st.Routes[:0]
		for _, rt := range st.Routes {
			if rt.Name != name {
				next = append(next, rt)
			}
		}
		st.Routes = next
		return st, nil
	})
}

func upsertRoute(routes []RouteSpec, spec RouteSpec) []RouteSpec {
	out := make([]RouteSpec, 0, len(routes)+1)
	for _, rt := range routes {
		if rt.Name != spec.Name {
			out = append(out, rt)
		}
	}
	out = append(out, spec)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func targetsOf(routes []RouteSpec, name string) []string {
	for _, rt := range routes {
		if rt.Name == name {
			return append([]string(nil), rt.Targets...)
		}
	}
	return nil
}

func probeSpec(ctx context.Context, host remote.Host, spec RouteSpec) error {
	deadline := time.Now().Add(positive(spec.Options.DeployTimeout, 30*time.Second))
	path := spec.Options.HealthPath
	if path == "" {
		path = "/up"
	}
	sec := curlSeconds(spec.Options.HealthTimeout)
	for {
		ok := true
		var last string
		for _, target := range spec.Targets {
			addr := healthAddr(target, spec.Options.HealthPort)
			code, err := probeAddr(ctx, host, addr, path, sec)
			if err != nil || code < 200 || code >= 300 {
				ok = false
				last = fmt.Sprintf("%s -> %d", addr, code)
				if err != nil {
					last = addr + ": " + err.Error()
				}
			}
		}
		if ok {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w: %s (%s)", ErrHealthCheck, spec.Name, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func healthAddr(target string, healthPort int) string {
	if healthPort <= 0 {
		return target
	}
	if i := strings.LastIndex(target, ":"); i >= 0 {
		return target[:i] + ":" + strconv.Itoa(healthPort)
	}
	return target + ":" + strconv.Itoa(healthPort)
}

func probeAddr(ctx context.Context, host remote.Host, addr, path, seconds string) (int, error) {
	url := "http://" + addr + path
	script := "set -eu\ndocker exec " + ContainerName + " curl -s -o /dev/null -w '%{http_code}' -m " + remote.Quote(seconds) + " " + remote.Quote(url) + "\n"
	out, err := host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return 0, err
	}
	code, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, fmt.Errorf("probe %s: %q", url, strings.TrimSpace(out))
	}
	return code, nil
}

func drainTargets(ctx context.Context, host remote.Host, spec RouteSpec, prev []string) error {
	next := map[string]bool{}
	for _, t := range spec.Targets {
		next[t] = true
	}
	var old []string
	for _, t := range prev {
		if !next[t] {
			old = append(old, t)
		}
	}
	if len(old) == 0 {
		return nil
	}
	deadline := time.Now().Add(positive(spec.Options.DrainTimeout, 30*time.Second))
	var pending []string
	for {
		ups, err := upstreamRequests(ctx, host)
		if err != nil {
			pending = append([]string(nil), old...)
		} else {
			pending = pending[:0]
			for _, addr := range old {
				n, ok := ups[addr]
				if ok && n != 0 {
					pending = append(pending, addr)
				}
			}
		}
		if len(pending) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return &DrainTimeout{Route: spec.Name, Pending: append([]string(nil), pending...)}
		}
		select {
		case <-ctx.Done():
			return &DrainTimeout{Route: spec.Name, Pending: append([]string(nil), pending...)}
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func upstreamRequests(ctx context.Context, host remote.Host) (map[string]int, error) {
	script := "set -eu\ndocker exec " + ContainerName + " curl -fsS localhost:2019/reverse_proxy/upstreams\n"
	out, err := host.Output(ctx, remote.Cmd{Script: script})
	if err != nil {
		return nil, err
	}
	return parseUpstreams(out)
}

func parseUpstreams(out string) (map[string]int, error) {
	var rows []struct {
		Address     string `json:"address"`
		Dial        string `json:"dial"`
		NumRequests int    `json:"num_requests"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil {
		return nil, fmt.Errorf("parse caddy upstreams: %w", err)
	}
	m := map[string]int{}
	for _, r := range rows {
		addr := r.Address
		if addr == "" {
			addr = r.Dial
		}
		m[addr] = r.NumRequests
	}
	return m, nil
}

func positive(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func caddyRunArgs(cfg config.ProxyConfig) []string {
	return caddyRunArgsForDriver(cfg, "json-file")
}

func caddyRunArgsForDriver(cfg config.ProxyConfig, driver string) []string {
	image := Image(cfg)
	args := []string{
		"--name", ContainerName,
		"--network", Network,
		"--restart", "unless-stopped",
		"--volume", CaddyDataVolume + ":/data",
		"--volume", CaddyConfigVolume + ":/config",
		"--volume", release.Root + "/proxy/caddy:/etc/yoho-proxy:ro",
	}
	if driver == "json-file" || driver == "local" {
		args = append(args, "--log-opt", "max-size=10m")
	}
	bind := cfg.Bind
	if strings.Contains(bind, ":") && !strings.HasPrefix(bind, "[") {
		bind = "[" + bind + "]"
	}
	publish := func(p *int, def, inner int) {
		port := def
		if p != nil {
			port = *p
		}
		if port == 0 {
			return
		}
		spec := strconv.Itoa(port) + ":" + strconv.Itoa(inner)
		if bind != "" {
			spec = bind + ":" + spec
		}
		args = append(args, "--publish", spec)
	}
	publish(cfg.HTTPPort, 80, 80)
	publish(cfg.HTTPSPort, 443, 443)
	if cfg.Metrics {
		m := strconv.Itoa(MetricsPort)
		args = append(args, "--publish", "127.0.0.1:"+m+":"+m)
	}
	return append(args, image, "caddy", "run", "--config", "/etc/yoho-proxy/current/caddy.json")
}

func caddyDesiredArgs(ctx context.Context, host remote.Host, cfg config.ProxyConfig, label string) ([]string, error) {
	for _, args := range [][]string{caddyRunArgs(cfg), caddyRunArgsForDriver(cfg, "")} {
		if label == configHash(args) {
			return args, nil
		}
	}
	driver, err := host.Output(ctx, remote.Cmd{Script: "set -eu\ndocker info --format '{{.LoggingDriver}}'"})
	if err != nil {
		return nil, fmt.Errorf("inspect Docker logging driver: %w", err)
	}
	driver = strings.TrimSpace(driver)
	if driver == "" {
		return nil, fmt.Errorf("Docker returned an empty default logging driver")
	}
	return caddyRunArgsForDriver(cfg, driver), nil
}

// bootCaddy makes yoho-proxy a running Caddy matching cfg.
//
// Recreating the container (a new image or settings) and a first boot are one
// journaled operation (journal.go) under a boot fence. The new settings are
// rendered onto the routes of the generation Go read and staged in
// <root>/proxy/caddy/boot/<op>/, never in gen/. Under proxy.flock the
// operation checks that current still names that generation (otherwise it
// refuses and Go renders again), installs the next generation, swaps the
// container, and verifies the new Caddy serves it. Rollback restores the old
// container and the previous current together.
func bootCaddy(ctx context.Context, host remote.Host, cfg config.ProxyConfig, out io.Writer, opts BootOptions) error {
	if out == nil {
		out = io.Discard
	}
	if err := settleBootFence(ctx, host, out); err != nil {
		return err
	}
	if !opts.SkipNetwork {
		if err := EnsureNetwork(ctx, host); err != nil {
			return err
		}
	}
	b := &caddyBoot{bootRun: newBootRun(KindCaddy, out, opts), cfg: cfg}
	return b.loop(ctx, func(ctx context.Context) error { return b.once(ctx, host) })
}

// caddyBoot is a Caddy boot: the shared bootRun plus the configuration.
type caddyBoot struct {
	*bootRun
	cfg config.ProxyConfig
}

func (b *caddyBoot) once(ctx context.Context, host remote.Host) error {
	live, err := readLiveProxy(ctx, host)
	if err != nil {
		return err
	}
	label, exists := live.Label, live.Exists
	if exists && live.Kind != KindCaddy {
		return &ProxyKindDriftError{Server: host.Name(), Live: live.Kind, Want: KindCaddy}
	}
	if exists && proxyUnhealthy(live.Status) && !b.opts.Recreate {
		return fmt.Errorf("proxy container %s is %s; run `yoho proxy boot` to recreate it", ContainerName, live.Status)
	}
	if !exists || live.FromFallback {
		restored, err := restoreOrphaned(ctx, host, KindCaddy)
		if err != nil {
			return err
		}
		if restored {
			return errBootRetry
		}
	}
	args, err := caddyDesiredArgs(ctx, host, b.cfg, label)
	if err != nil {
		return err
	}
	want := configHash(args)
	image := Image(b.cfg)
	if exists && label != want && !b.opts.Recreate {
		if err := portExposureError(host.Name(), b.cfg, live.PubPorts, live.HasPorts, live.Running); err != nil {
			return err
		}
		drift := driftNotice(live.Image, image, b.cfg)
		if !live.Running {
			fmt.Fprintf(b.out, "[%s] starting proxy %s (%s)\n", host.Name(), ContainerName, drift)
			if err := host.Run(ctx, remote.Cmd{Script: lockedStartScript(b.cfg, true, false, "")}); err != nil {
				return fmt.Errorf("start proxy: %w", err)
			}
			return nil
		}
		fmt.Fprintf(b.out, "[%s] keeping proxy %s: %s\n", host.Name(), ContainerName, drift)
		return nil
	}
	if exists && label != want && b.opts.Recreate {
		if b.opts.ExpectedImage != "" && live.Image != b.opts.ExpectedImage {
			return fmt.Errorf("%s runs %s, changed since approved %s; rerun to revalidate", host.Name(), VersionLabel(live.Image), VersionLabel(b.opts.ExpectedImage))
		}
		if !b.opts.AllowDowngrade && live.Image != "" && CompareImages(live.Image, image) > 0 {
			return fmt.Errorf("%s runs %s, newer than the configured %s; run `yoho upgrade` to update Yoho CLI, or pass --force to downgrade (older versions may not read the newer state file)", host.Name(), VersionLabel(live.Image), VersionLabel(image))
		}
	}
	settings := SettingsFrom(b.cfg)
	if err := ensureCaddyGeneration(ctx, host, settings); err != nil {
		return err
	}
	// Every path below acts on current: repair it first, whether or not
	// the container exists, so a live or pending-proved next generation is
	// rolled forward (never started from N, never deleted) and an invalid
	// current is rendered again. A stopped or absent Caddy is repaired
	// offline, before docker start or run reads it.
	//
	// The repair runs as its own locked transactions until the generation
	// classifies Ok. Everything after it is one critical section under the
	// exclusive lock (the keep script, or the journaled operation's run.sh),
	// and that section opens with the snapshot CAS against this Ok snapshot:
	// the classifier is a pure function of those bytes, so an equal digest
	// is the Ok classification under the lock, and any writer in between is
	// a conflict that sends the boot back here.
	snap, err := repairCurrent(ctx, host, "", b.timing)
	if err != nil {
		return err
	}
	if exists != (snap.Status != "absent") || snap.Gen < 0 {
		return errBootRetry
	}
	if exists && !proxyUnhealthy(live.Status) && label == want {
		return b.keepCaddy(ctx, host, live, want, settings, snap)
	}
	p, err := b.plan(args, want, label, live, snap)
	if err != nil {
		return err
	}
	return b.launch(ctx, host, p, exists)
}

// keepCaddy keeps a Caddy whose container configuration matches, in one
// locked script: the snapshot CAS, the settings generation when settings
// changed (numbered from the CAS-checked snapshot), a start when stopped, and
// a final check that the admin API serves current's marker. A stopped
// container is never proof of what serves: the check runs after the start.
func (b *caddyBoot) keepCaddy(ctx context.Context, host remote.Host, live liveProxy, want string, settings Settings, snap snapshot) error {
	marker, err := configMarker(snap.Caddy)
	if err != nil {
		return fmt.Errorf("proxy on %s: current/caddy.json: %w", host.Name(), err)
	}
	var body strings.Builder
	cleanup := ""
	if settingsDiffer(snap.State.Settings, settings) {
		st := snap.State
		st.Settings = settings
		st.Generation = snap.allocGen()
		rendered, err := Render(st.Settings, st.Routes)
		if err != nil {
			return err
		}
		if marker, err = CaddyMarker(rendered); err != nil {
			return err
		}
		stateJSON, err := jsonMarshal(st)
		if err != nil {
			return err
		}
		id, err := randHex(4)
		if err != nil {
			return err
		}
		stage := caddyRoot() + "/gen/.stage-" + id
		if err := host.WriteFile(ctx, stage+"/state.json", stateJSON, 0o644, false); err != nil {
			return err
		}
		if err := host.WriteFile(ctx, stage+"/caddy.json", rendered, 0o644, false); err != nil {
			return err
		}
		cleanup = "rm -rf " + remote.Quote(stage) + "; "
		body.WriteString(snapshotCAS(snapshotBody(), snap.Digest, cleanup))
		body.WriteString(keepInstallScript(stage, st.Generation, cleanup))
	} else {
		body.WriteString(snapshotCAS(snapshotBody(), snap.Digest, ""))
	}
	return b.keep(ctx, host, live, want, keepLocked{
		Cleanup: cleanup,
		Body:    body.String(),
		Ready:   caddyReadyCond(ContainerName, marker),
		Verify:  "docker exec " + ContainerName + " curl -fsS " + remote.Quote("localhost:2019/id/"+marker) + " >/dev/null\n",
	})
}

// keepInstallScript installs the staged settings generation n inside the
// keep script, after its snapshot CAS proved n free and at the high-water
// mark: pending record, gen/<n>, a reload when Caddy runs, then current.
// $r is whether the container runs.
func keepInstallScript(stage string, n int, cleanup string) string {
	var b strings.Builder
	b.WriteString("root=" + remote.Quote(caddyRoot()) + "\n")
	b.WriteString("dest=" + remote.Quote(genPath(n)) + "\n")
	b.WriteString("if [ -e \"$dest\" ] || [ -L \"$dest\" ]; then " + cleanup + "echo 'proxy generation changed' >&2; exit " + strconv.Itoa(exitConflict) + "; fi\n")
	b.WriteString(bumpHighWaterScript(strconv.Itoa(n)))
	b.WriteString(writePendingScript(n, stage+"/caddy.json"))
	b.WriteString("mv " + remote.Quote(stage) + " \"$dest\"\n")
	b.WriteString("if [ \"$r\" = true ]; then docker exec " + ContainerName + " caddy reload --config " + remote.Quote("/etc/yoho-proxy/gen/"+genName(n)+"/caddy.json") + " --address localhost:2019 >/dev/null; fi\n")
	b.WriteString("ln -sfn " + remote.Quote("gen/"+genName(n)) + " \"$root/current.tmp\"\n")
	b.WriteString(atomicSymlink("$root"))
	return b.String()
}

// plan builds the boot operation from the Ok snapshot. Its check step opens
// with the snapshot CAS, so the generation it installs is numbered from the
// same bytes the locked step sees, and nothing changed since the repair.
func (b *caddyBoot) plan(args []string, want, label string, live liveProxy, snap snapshot) (bootPlan, error) {
	exists := live.Exists
	settings := SettingsFrom(b.cfg)
	oldMarker, merr := configMarker(snap.Caddy)
	marker := oldMarker
	install := settingsDiffer(snap.State.Settings, settings) || merr != nil
	id, dir, err := newBootOp()
	if err != nil {
		return bootPlan{}, err
	}
	files := map[string][]byte{}
	var inst genInstall
	if install {
		st := snap.State
		st.Settings = settings
		st.Generation = snap.allocGen()
		rendered, err := Render(st.Settings, st.Routes)
		if err != nil {
			return bootPlan{}, err
		}
		stateJSON, err := jsonMarshal(st)
		if err != nil {
			return bootPlan{}, err
		}
		if marker, err = CaddyMarker(rendered); err != nil {
			return bootPlan{}, err
		}
		files["gen/caddy.json"] = rendered
		files["gen/state.json"] = stateJSON
		inst = genInstall{Prev: genName(snap.Gen), Gen: genName(st.Generation), StateSHA: sha256Hex(stateJSON)}
	}
	if merr != nil {
		oldMarker = ""
	}
	old := "none"
	if exists {
		old = live.ID
	}
	image := Image(b.cfg)
	op := journalOp{ID: id, Dir: dir, Kind: KindCaddy, Live: KindCaddy, Op: "boot", OldReady: caddyReadyCond(ContainerName, oldMarker), NewReady: caddyReadyCond(ContainerName, marker), Timing: b.timing}
	steps := []opStep{op.fenceStep(), bootCheckStep(old, snap.Digest, label, image)}
	if exists {
		steps = append(steps, clearOldStep(), stopOldStep(), renameOldStep())
	}
	if install {
		steps = append(steps, inst.step())
	}
	run := "docker run -d --pull=never --label " + remote.Quote(configLabel+"="+want) + " --label " + remote.Quote(kindLabel+"=caddy") + " --label " + remote.Quote("yoho.proxy.switch="+id) + " " + remote.QuoteArgs(args...)
	steps = append(steps,
		runNewStep(run),
		networksStep("networks", ContainerName, b.opts.SkipNetwork),
		opStep{Name: "ready", Run: b.timing.waitReady(caddyReadyCond(ContainerName, marker), "the new Caddy")},
		opStep{Name: "verify", Run: "docker exec " + ContainerName + " curl -fsS " + remote.Quote("localhost:2019/id/"+marker) + " >/dev/null\n" + replacementRunning()},
	)
	if exists {
		steps = append(steps, finalizeStep())
	}
	op.Steps = steps
	for name, body := range op.files() {
		files[name] = body
	}
	return bootPlan{id: id, dir: dir, image: image, files: files}, nil
}

func removeOpDir(ctx context.Context, host remote.Host, dir string) error {
	if err := host.Run(ctx, remote.Cmd{Script: "rm -rf " + remote.Quote(dir)}); err != nil {
		return fmt.Errorf("remove %s: %w", dir, err)
	}
	return nil
}

// bootCheckStep rechecks under the lock everything the boot was computed
// from: the container (ID, kind, configuration label) and, by the snapshot
// CAS, the whole generation state the Ok classification was made from
// (current, its files, the live config, every gen/<n>, .pending, .next). A
// stopped container proves nothing by itself: the CAS proves the stopped
// state was classified Ok, so a pending-proved N+1 was rolled forward first.
// A change is a conflict: Go repairs and renders again.
func bootCheckStep(old, digest, label, image string) opStep {
	var b strings.Builder
	b.WriteString("conflict() { j 'note=conflict'; echo \"caddy boot: $1\" >&2; exit 1; }\n")
	b.WriteString("drift() { j 'note=drift'; echo \"proxy kind drift: live=${1:-kamal-proxy} want=caddy\" >&2; exit 1; }\n")
	b.WriteString("c=$(q_cid " + ContainerName + ")\n")
	b.WriteString("o=$(q_cid " + ContainerName + "-old)\n")
	if old != "none" {
		b.WriteString("if [ \"$c\" != " + remote.Quote(old) + " ]; then conflict 'yoho-proxy changed'; fi\n")
		b.WriteString("k=$(q_label \"$c\" " + kindLabel + ")\n")
		b.WriteString("if [ \"$k\" != caddy ]; then drift \"$k\"; fi\n")
		b.WriteString("l=$(q_label \"$c\" " + configLabel + ")\n")
		b.WriteString("if [ \"$l\" != " + remote.Quote(label) + " ]; then conflict 'yoho-proxy was recreated'; fi\n")
		b.WriteString("if [ -n \"$o\" ]; then k=$(q_label \"$o\" " + kindLabel + "); if [ \"$k\" != caddy ]; then drift \"$k\"; fi; fi\n")
		b.WriteString("old=$c\n")
		b.WriteString("oldrun=$(q_running \"$c\")\n")
	} else {
		b.WriteString("if [ -n \"$c\" ] || [ -n \"$o\" ]; then conflict 'a Proxy container appeared'; fi\n")
		b.WriteString("old=none\n")
		b.WriteString("oldrun=false\n")
	}
	b.WriteString(snapshotCAS(snapshotBody(), digest, "conflict 'the proxy generation changed since it was classified'; "))
	b.WriteString("if ! docker image inspect " + remote.Quote(image) + " >/dev/null 2>&1; then docker pull -q " + remote.Quote(image) + " >/dev/null; fi\n")
	return opStep{Name: "check", Run: b.String(), Done: "\"old=$old oldrun=$oldrun\""}
}

func settingsDiffer(a, b Settings) bool {
	return a.HTTPPort != b.HTTPPort || a.HTTPSPort != b.HTTPSPort || a.Metrics != b.Metrics
}

// ensureCaddyGeneration relinks a missing current to a proved generation, or
// on a true first boot (no container, empty gen/) writes an initial empty
// generation. It stages outside gen/ and installs under the lock only while
// current is still missing.
func ensureCaddyGeneration(ctx context.Context, host remote.Host, settings Settings) error {
	if _, err := recoverMissingCurrent(ctx, host, "", []string{"caddy", "absent"}); err != nil {
		return err
	}
	snap, err := readSnapshot(ctx, host)
	if err != nil {
		return err
	}
	if snap.Gen >= 0 {
		return nil
	}
	// The number is the one the locked script will allocate (gen/.next, or
	// 1). state.json carries it, so the script refuses any other number and
	// the boot looks again (errBootRetry): it is never written wrong.
	n := snap.allocGen()
	rendered, err := Render(settings, nil)
	if err != nil {
		return err
	}
	stateJSON, err := jsonMarshal(caddyState{Generation: n, Settings: settings, Routes: []RouteSpec{}})
	if err != nil {
		return err
	}
	id, err := randHex(6)
	if err != nil {
		return err
	}
	stage := caddyRoot() + "/boot/init-" + id
	if err := host.WriteFile(ctx, stage+"/state.json", stateJSON, 0o644, false); err != nil {
		return err
	}
	if err := host.WriteFile(ctx, stage+"/caddy.json", rendered, 0o644, false); err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString(proxyLockScript(release.Root + "/proxy"))
	b.WriteString("stage=" + remote.Quote(stage) + "\n")
	writeGuard(&b, guard{Allow: []string{"caddy", "absent"}})
	b.WriteString("root=" + remote.Quote(caddyRoot()) + "\n")
	b.WriteString("if [ -e \"$root/current\" ] || [ -L \"$root/current\" ]; then exit 0; fi\n")
	// An empty generation is installed only on a true first boot: no
	// Proxy container and no gen/ entry at all. Anything else with current
	// missing was not proved by recoverMissingCurrent and fails closed.
	b.WriteString(containerQuery("first", ContainerName))
	b.WriteString("if [ -n \"$first\" ]; then echo 'current is missing for an existing Proxy and no generation is proved; nothing was changed (see \"Caddy generation unknown\" in docs/adr/0025-caddy-second-proxy.md)' >&2; exit 1; fi\n")
	// Yoho's own staging from an interrupted first boot (gen/<n>.tmp, a
	// copy that never became a generation) is removed; it is not counted.
	b.WriteString("for t in \"$root\"/gen/[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9].tmp; do\n")
	b.WriteString("  if [ -d \"$t\" ]; then rm -rf \"$t\"; fi\n")
	b.WriteString("done\n")
	b.WriteString(listGenerationsScript("ents"))
	b.WriteString("if [ \"$ents\" = ERR ]; then echo 'cannot list the proxy generations; nothing was changed' >&2; exit 1; fi\n")
	b.WriteString("if [ -s \"$ents\" ]; then rm -f \"$ents\"; echo 'current is missing and generations exist, so this is not a first boot; nothing was changed (see \"Caddy generation unknown\" in docs/adr/0025-caddy-second-proxy.md)' >&2; exit 1; fi\n")
	b.WriteString("rm -f \"$ents\"\n")
	b.WriteString("mkdir -p \"$root/gen\"\n")
	// The first number honours the high-water mark: a rolled-back first
	// boot's number is not reused.
	b.WriteString("n=1\n")
	b.WriteString("if [ -f \"$root/gen/.next\" ]; then hw=$(cat \"$root/gen/.next\"); if [ \"$hw\" -gt \"$n\" ]; then n=$hw; fi; fi\n")
	b.WriteString("if [ \"$n\" != " + remote.Quote(strconv.Itoa(n)) + " ]; then echo 'the first generation number changed since it was read' >&2; exit " + strconv.Itoa(exitConflict) + "; fi\n")
	b.WriteString("dest=$(printf '%s/gen/%010d' \"$root\" \"$n\")\n")
	b.WriteString(bumpHighWaterScript("$n"))
	b.WriteString("cp -R \"$stage\" \"$dest.tmp\"\n")
	b.WriteString("mv \"$dest.tmp\" \"$dest\"\n")
	b.WriteString("ln -sfn \"gen/$(basename \"$dest\")\" \"$root/current.tmp\"\n")
	b.WriteString(atomicSymlink("$root"))
	runErr := host.Run(ctx, remote.Cmd{Script: b.String()})
	if err := removeOpDir(ctx, host, stage); err != nil {
		return errors.Join(runErr, err)
	}
	if runErr != nil {
		if isConflict(runErr) {
			return errBootRetry
		}
		if mapped := mapProxyExit(host.Name(), runErr); errors.Is(mapped, ErrProxySwitching) || errors.Is(mapped, ErrProxyKindChanged) {
			return mapped
		}
		return mapBootErr(host.Name(), KindCaddy, runErr)
	}
	return nil
}

func mapBootErr(server string, want Kind, err error) error {
	code, stderr, ok := exitCode(err)
	if ok && code == exitDrift {
		live := KindKamal
		if i := strings.Index(stderr, "live="); i >= 0 {
			rest := stderr[i+len("live="):]
			rest, _, _ = strings.Cut(rest, " ")
			if rest != "" {
				live = Kind(rest)
			}
		}
		return &ProxyKindDriftError{Server: server, Live: live, Want: want}
	}
	return fmt.Errorf("boot proxy: %w", err)
}

// listScript prints a kind header, then either kamal-proxy JSON or the Caddy
// generation blobs. An absent container prints null, which ParseRoutes accepts.
func listScript() string {
	old := ContainerName + "-old"
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString(readLockScript())
	b.WriteString("state=$(docker container ls -a --filter 'name=^/" + ContainerName + "$' --format '{{.State}}')\n")
	b.WriteString("case \"$state\" in\n")
	b.WriteString("  \"\")\n")
	b.WriteString("    old_st=$(docker container ls -a --filter 'name=^/" + old + "$' --format '{{.State}}')\n")
	b.WriteString("    case \"$old_st\" in\n")
	b.WriteString("      \"\") printf 'null\\n'; exit 0 ;;\n")
	b.WriteString("      running|exited|created) printf 'STOPPED\\n'; exit 0 ;;\n")
	b.WriteString("      *) echo \"proxy fallback container " + old + " is $old_st\" >&2; exit 1 ;;\n")
	b.WriteString("    esac ;;\n")
	b.WriteString("  exited|created) printf 'STOPPED\\n'; exit 0 ;;\n")
	b.WriteString("  running) running=true ;;\n")
	b.WriteString("  *) echo \"proxy container " + ContainerName + " is $state\" >&2; exit 1 ;;\n")
	b.WriteString("esac\n")
	b.WriteString("kind=$(docker container inspect -f '{{with index .Config.Labels \"" + kindLabel + "\"}}{{.}}{{end}}' " + ContainerName + ")\n")
	b.WriteString("if [ -z \"$kind\" ]; then kind=kamal-proxy; fi\n")
	b.WriteString("printf 'kind=%s\\n' \"$kind\"\n")
	b.WriteString("if [ \"$kind\" != caddy ]; then docker exec " + ContainerName + " kamal-proxy list --json; exit 0; fi\n")
	b.WriteString(caddyGenerationScript())
	return b.String()
}

func parseListOutput(out string) ([]Route, snapshot, error) {
	trim := strings.TrimSpace(out)
	if trim == "" {
		return nil, snapshot{}, fmt.Errorf("list proxy routes: empty response; route reservations could not be verified")
	}
	if trim == "null" {
		return nil, snapshot{}, nil
	}
	if trim == "STOPPED" {
		return nil, snapshot{Kind: KindKamal, Status: "stopped"}, ErrProxyStopped
	}
	line, rest, _ := strings.Cut(out, "\n")
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "kind=") {
		routes, err := ParseRoutes(out)
		return routes, snapshot{Kind: KindKamal, Status: "running"}, err
	}
	kind := Kind(strings.TrimPrefix(line, "kind="))
	payload := strings.TrimSpace(rest)
	if payload == "stopped" {
		return nil, snapshot{Kind: kind, Status: "stopped"}, ErrProxyStopped
	}
	if kind != KindCaddy {
		if strings.TrimSpace(rest) == "" {
			return nil, snapshot{Kind: kind, Status: "running"}, fmt.Errorf("list proxy routes: empty response; route reservations could not be verified")
		}
		routes, err := ParseRoutes(rest)
		return routes, snapshot{Kind: KindKamal, Status: "running"}, err
	}
	// parseSnapshot expects status= and kind= headers.
	snap, err := parseSnapshot("status=true\nkind=caddy\n" + rest)
	if err != nil {
		return nil, snapshot{}, err
	}
	snap.Kind = KindCaddy
	snap.Status = "running"
	return routesFromState(snap.State), snap, nil
}

// repairLive promotes N+1 or reloads current under the lock, after checking
// there that current's generation and the raw live config are still the
// ones the action was decided from.
func repairLive(ctx context.Context, host remote.Host, snap snapshot, c classification, fenceOwner string) error {
	id, err := randHex(4)
	if err != nil {
		return err
	}
	liveSeen := caddyRoot() + "/gen/.live-" + id
	if err := host.WriteFile(ctx, liveSeen, snap.Live, 0o644, false); err != nil {
		return err
	}
	if err := runLocked(ctx, host, repairScript(snap, c, liveSeen, fenceOwner)); err != nil {
		return mapProxyExit(host.Name(), err)
	}
	return nil
}
