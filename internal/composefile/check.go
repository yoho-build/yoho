package composefile

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/yoho-build/yoho/internal/build"
	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/proxy"
)

// Finding levels.
const (
	LevelError   = "error"
	LevelWarning = "warning"
)

// Finding is one problem found by Check.
type Finding struct {
	Level   string // error | warning
	Service string // empty for project-level findings
	Message string
}

func (f Finding) String() string {
	if f.Service != "" {
		return fmt.Sprintf("%s: service %s: %s", f.Level, f.Service, f.Message)
	}
	return fmt.Sprintf("%s: %s", f.Level, f.Message)
}

// HasErrors reports whether any finding is an error.
func HasErrors(fs []Finding) bool {
	for _, f := range fs {
		if f.Level == LevelError {
			return true
		}
	}
	return false
}

var generateKinds = map[string]bool{
	"password32": true, "password64": true, "hex32": true, "hex64": true,
	"base64_32": true, "base64_64": true,
}

// reInterp matches $KEY, ${KEY}, ${KEY:-d}, ${KEY?err} etc. "$$" is an escape
// and is consumed first so "$$KEY" is not a reference.
var reInterp = regexp.MustCompile(`\$\$|\$\{([A-Za-z_][A-Za-z0-9_]*)[^}]*\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// InterpolatedVars returns the variable names referenced in raw compose text.
func InterpolatedVars(raw []byte) []string {
	seen := map[string]bool{}
	for _, m := range reInterp.FindAllSubmatch(raw, -1) {
		name := string(m[1])
		if name == "" {
			name = string(m[2])
		}
		if name != "" {
			seen[name] = true
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Check validates r for the given runtime ("compose" or "swarm"). secretKeys
// are the known secret keys (nil skips the unknown-secret check but keeps the
// interpolation scan, which then has nothing to match).
func Check(r *Result, runtime string, secretKeys []string) []Finding {
	return CheckProxy(r, runtime, secretKeys, config.ProxyConfig{})
}

// CheckProxy is Check, and when px.Kind is caddy it refuses options Caddy
// cannot honor. It calls proxy.CheckCaddy, the same function Render uses.
func CheckProxy(r *Result, runtime string, secretKeys []string, px config.ProxyConfig) []Finding {
	if runtime == "" {
		runtime = "compose"
	}
	swarm := runtime == "swarm"
	var out []Finding
	add := func(level, svc, f string, a ...any) {
		out = append(out, Finding{Level: level, Service: svc, Message: fmt.Sprintf(f, a...)})
	}

	known := map[string]bool{}
	for _, k := range secretKeys {
		known[k] = true
	}

	// Secrets must travel as files/env_file, never through ${VAR}, or they
	// would be baked into the compiled compose and shown in `docker inspect`.
	for _, raw := range r.Raw {
		for _, v := range InterpolatedVars(raw) {
			if known[v] {
				add(LevelError, "", "${%s} interpolates a secret key; declare it in x-yoho.secrets instead", v)
			}
		}
	}
	for _, k := range r.EnvFileKeys {
		if known[k] {
			add(LevelWarning, "", ".env contains secret key %s; remove it, secrets belong in .yoho/secrets or a provider", k)
		}
	}

	if swarm {
		add(LevelWarning, "", "swarm: stack deploy ignores build; Yoho builds images first and deploys image references, so this is fine")
	}

	names := r.Project.ServiceNames()
	oneShot := completionJobs(r.Project)
	for _, name := range names {
		svc := r.Project.Services[name]
		ext := r.Ext[name]
		svcAdd := func(level, f string, a ...any) { add(level, name, f, a...) }

		if secretKeys != nil {
			for _, ref := range ext.Secrets {
				if !known[ref.Key] {
					svcAdd(LevelError, "x-yoho.secrets references unknown secret key %q", ref.Key)
				}
			}
		}
		for _, gname := range sortedMapKeys(ext.Generate) {
			if !generateKinds[ext.Generate[gname]] {
				svcAdd(LevelError, "x-yoho.generate.%s: unknown kind %q (use password32, password64, hex32, hex64, base64_32, base64_64)", gname, ext.Generate[gname])
			}
		}
		for _, rname := range sortedMapKeys(ext.Rotate) {
			for _, msg := range checkRotate(rname, ext.Rotate[rname], ext.Generate) {
				svcAdd(LevelError, "x-yoho.rotate.%s: %s", rname, msg)
			}
		}
		if ext.ReleaseCommand != nil && (len(ext.ReleaseCommand) == 0 || strings.TrimSpace(strings.Join(ext.ReleaseCommand, "")) == "") {
			svcAdd(LevelError, "x-yoho.release_command must not be empty")
		}
		if ext.Check != nil {
			if swarm {
				svcAdd(LevelError, "x-yoho.check is not supported with runtime swarm yet")
			}
			for _, msg := range ServiceCheckProblems(svc, ext, oneShot[name]) {
				svcAdd(LevelError, "x-yoho.check: %s", msg)
			}
		}
		if ext.Backup != nil {
			vols := map[string]bool{}
			for _, v := range svc.Volumes {
				if v.Type == types.VolumeTypeVolume {
					vols[v.Source] = true
				}
			}
			for _, bv := range ext.Backup.Volumes {
				if !vols[bv] {
					svcAdd(LevelError, "x-yoho.backup.volumes: %q is not a named volume of this service", bv)
				}
			}
		}
		if ext.StrictDrain && !swarm {
			svcAdd(LevelWarning, "x-yoho.strict_drain only applies to runtime swarm")
		}

		if ext.Proxy != nil {
			if err := ext.Proxy.Validate(); err != nil {
				svcAdd(LevelError, "%s", err)
			}
			if len(svc.Ports) > 0 {
				svcAdd(LevelError, "proxied service must not publish ports; the Proxy owns host ports")
			}
			if svc.ContainerName != "" {
				svcAdd(LevelError, "proxied service must not set container_name; Yoho runs old and new containers side by side")
			}
			if ext.Stateful {
				svcAdd(LevelError, "stateful service cannot be proxied; it is recreated stop-first and has no zero-downtime cutover")
			}
			if svc.HealthCheck == nil || svc.HealthCheck.Disable {
				lvl := LevelWarning
				if swarm {
					lvl = LevelError
				}
				svcAdd(lvl, "proxied service has no healthcheck; cutover cannot tell when the new container is ready")
			}
		}

		if ext.Stateful {
			// Restore isolation (internal/backup) refuses any published port
			// or host/shared network namespace on a Service it loads a dump
			// into or runs post_restore in, loopback binds included.
			const portsNote = " (backup restore and drill refuse any published port, loopback too)"
			switch {
			case swarm:
				// swarm/compile.go drops host_ip: the ingress routing mesh
				// publishes every port on every node, loopback binds included.
				if all := publishedPorts(svc, false); len(all) > 0 {
					svcAdd(LevelWarning, "Stateful Service publishes port(s) %s; on runtime swarm Yoho drops host_ip and the ingress routing mesh publishes them on every node and interface, bypassing the Server firewall (ufw), so it is reachable from the internet; drop ports and reach it on the stack network by Service name"+portsNote, strings.Join(all, ", "))
				}
			default:
				if pub := publicPorts(svc); len(pub) > 0 {
					svcAdd(LevelWarning, "Stateful Service publishes port(s) %s on all interfaces; Docker-published ports bypass the Server firewall (ufw), so it is reachable from the internet; drop ports and reach it on the compose network by Service name"+portsNote+"; bind to loopback (\"127.0.0.1:5432:5432\") only if you must reach it from the Server", strings.Join(pub, ", "))
				}
				if svc.NetworkMode == "host" {
					svcAdd(LevelWarning, "Stateful Service uses network_mode: host; it listens on the Server's own interfaces, bypassing Docker networks, so anything it binds to 0.0.0.0 is reachable unless the Server firewall blocks it; drop network_mode and reach it on the compose network by Service name (backup restore and drill refuse host networking too)")
				}
			}
		}

		if (ext.Stateful || ext.Proxy != nil) && slowFirstProbe(svc.HealthCheck) {
			svcAdd(LevelWarning, "healthcheck sets interval %s without test, so it inherits the image check and Yoho adds no fast-start probes: the deploy waits that long for the first probe; set test, or set start_period and start_interval together (start_interval needs Docker 25+), or shorten interval", time.Duration(*svc.HealthCheck.Interval))
		}

		if ext.Stateful && socketOnlyPgIsready(svc.HealthCheck) {
			svcAdd(LevelWarning, "healthcheck runs pg_isready without -h: during first initialization the postgres image runs a temporary socket-only server, so the Service can look healthy before the real server starts and a deploy or Backup restore then fails; use pg_isready -h 127.0.0.1")
		}

		// Stateful guard (ADR 0005): data must not silently diverge across Servers.
		if !ext.Stateful {
			if desc := stateDescription(svc, r.Project.WorkingDir); desc != "" {
				switch {
				case swarm && !hasPlacement(svc):
					svcAdd(LevelError, "%s but not marked x-yoho.stateful and has no deploy.placement.constraints; tasks could land on any node", desc)
				case !swarm:
					svcAdd(LevelWarning, "%s but not marked x-yoho.stateful; mark it stateful so it is recreated stop-first", desc)
				}
			}
		}

		if !swarm && !oneShot[name] && len(svc.Profiles) == 0 && (svc.Restart == "" || svc.Restart == "no") &&
			(svc.Deploy == nil || svc.Deploy.RestartPolicy == nil) {
			svcAdd(LevelWarning, "restart policy `no`: this Service stays down after a Docker daemon restart or crash; set `restart: unless-stopped` (advisory: Yoho cannot see a supervisor that restarts it on a shared Server)")
		}

		checkBinds(svc, r.Project.WorkingDir, swarm, svcAdd)
		if swarm {
			checkSwarm(svc, svcAdd)
		}
	}
	out = append(out, undeclaredDependencies(r.Project, swarm)...)
	if _, err := proxy.ProjectRoutes("App", "Destination", r.Project, r.Ext, runtime); err != nil {
		hint := proxy.CapabilitiesOf(proxy.KindOf(px)).RouteConflictHint
		var tlsErr *proxy.InheritedTLSError
		if errors.As(err, &tlsErr) {
			hint = proxy.InheritedTLSHint
		}
		add(LevelError, "", "%s; %s", err, hint)
	}
	if proxy.KindOf(px) == proxy.KindCaddy {
		if err := proxy.CheckCaddy(proxy.SettingsFrom(px), caddySpecs(r)); err != nil {
			add(LevelError, "", "%s", err)
		}
	}
	return out
}

func caddySpecs(r *Result) []proxy.RouteSpec {
	var specs []proxy.RouteSpec
	if r == nil || r.Project == nil {
		return nil
	}
	for _, name := range r.Project.ServiceNames() {
		ext := r.Ext[name]
		if ext.Proxy == nil {
			continue
		}
		rt, err := proxy.SpecFor("svc", *ext.Proxy)
		if err != nil {
			continue
		}
		rt.Name = name
		specs = append(specs, rt)
	}
	return specs
}

// ServiceCheckProblems returns why a Service's x-yoho.check cannot run
// (nil without a check). oneShot is a job other Services wait to complete
// (CompletionJobs). The Gate policy uses it too.
func ServiceCheckProblems(svc types.ServiceConfig, ext config.ServiceExt, oneShot bool) []string {
	c := ext.Check
	if c == nil {
		return nil
	}
	var out []string
	if err := c.Validate(); err != nil {
		out = append(out, err.Error())
	}
	if ext.Proxy != nil {
		out = append(out, "a proxied Service is already checked by the Proxy; remove check and set x-yoho.proxy.health_path instead")
	}
	switch mode := svc.NetworkMode; {
	case mode == "none":
		out = append(out, "network_mode: none has no address to check")
	case strings.HasPrefix(mode, "service:") || strings.HasPrefix(mode, "container:"):
		out = append(out, "network_mode: "+mode+" shares another container's network; declare the check on that Service")
	}
	if oneShot {
		out = append(out, "a one-shot job (another Service waits for it to complete) exits and cannot be checked")
	}
	return out
}

// CompletionJobs returns the Services another Service waits on with
// condition service_completed_successfully (see completionJobs).
func CompletionJobs(p *types.Project) map[string]bool { return completionJobs(p) }

// completionJobs returns the Services another Service waits on with
// condition service_completed_successfully: one-shot jobs that are meant to
// exit, so a restart policy does not apply. As in deploy's compile, only a
// dependent that runs (scale > 0) makes its dependency a job.
func completionJobs(p *types.Project) map[string]bool {
	jobs := map[string]bool{}
	for _, svc := range p.Services {
		if svc.GetScale() <= 0 {
			continue
		}
		for dep, d := range svc.DependsOn {
			if d.Condition == types.ServiceConditionCompletedSuccessfully {
				jobs[dep] = true
			}
		}
	}
	return jobs
}

// CheckServerBuild checks what a builder.location=server build would sync
// (ADR 0009): an input it cannot sync is an error, a context without an
// ignore file under a widened transfer root and a file secret Docker would
// also add to the context are warnings. dir is the Yoho file's directory.
func CheckServerBuild(r *Result, dir string, b config.Builder) []Finding {
	if b.Location != "server" {
		return nil
	}
	ws, err := build.SourceWarnings(build.Options{Dir: dir, Project: r.Project, Builder: b})
	if err != nil {
		return []Finding{{Level: LevelError, Message: "server build: " + err.Error()}}
	}
	var out []Finding
	for _, w := range ws {
		out = append(out, Finding{Level: LevelWarning, Service: w.Service, Message: w.Message})
	}
	return out
}

func checkSwarm(svc types.ServiceConfig, add func(level, f string, a ...any)) {
	var ignored []string
	flag := func(cond bool, key string) {
		if cond {
			ignored = append(ignored, key)
		}
	}
	flag(len(svc.Devices) > 0, "devices")
	flag(svc.NetworkMode != "", "network_mode")
	flag(svc.Privileged, "privileged")
	flag(len(svc.SecurityOpt) > 0, "security_opt")
	flag(svc.Restart != "", "restart (use deploy.restart_policy)")
	flag(svc.ShmSize != 0, "shm_size")
	flag(svc.Pid != "", "pid")
	flag(svc.Ipc != "", "ipc")
	flag(len(svc.Links) > 0, "links")
	flag(svc.ContainerName != "", "container_name")
	flag(len(svc.Expose) > 0, "expose")
	if len(ignored) > 0 {
		add(LevelWarning, "docker stack deploy ignores: %s", strings.Join(ignored, ", "))
	}

	var forbidden []string
	flag2 := func(cond bool, key string) {
		if cond {
			forbidden = append(forbidden, key)
		}
	}
	flag2(svc.Extends != nil, "extends")
	flag2(len(svc.VolumesFrom) > 0, "volumes_from")
	flag2(svc.VolumeDriver != "", "volume_driver")
	flag2(svc.CPUQuota != 0, "cpu_quota")
	flag2(svc.CPUShares != 0, "cpu_shares")
	flag2(svc.CPUSet != "", "cpuset")
	if len(forbidden) > 0 {
		add(LevelError, "docker stack deploy rejects: %s", strings.Join(forbidden, ", "))
	}
	if len(svc.DependsOn) > 0 {
		add(LevelWarning, "depends_on is ignored by stack deploy; services start in any order, make them retry")
	}
	if len(svc.Profiles) > 0 {
		add(LevelWarning, "profiles are not honored by stack deploy")
	}
}

func hasPlacement(svc types.ServiceConfig) bool {
	return svc.Deploy != nil && len(svc.Deploy.Placement.Constraints) > 0
}

// stateDescription names why a service looks stateful, or "".
// Writable binds inside the App directory are reported by checkBinds.
func stateDescription(svc types.ServiceConfig, appDir string) string {
	var named, binds []string
	for _, v := range svc.Volumes {
		switch v.Type {
		case types.VolumeTypeVolume:
			named = append(named, v.Source)
		case types.VolumeTypeBind:
			if _, in := InAppDir(appDir, v.Source); !v.ReadOnly && !in {
				binds = append(binds, v.Source)
			}
		}
	}
	switch {
	case len(named) > 0:
		return fmt.Sprintf("uses named volume(s) %s", strings.Join(named, ", "))
	case len(binds) > 0:
		return fmt.Sprintf("uses writable bind mount(s) %s", strings.Join(binds, ", "))
	}
	return ""
}

// PublicPorts lists the ports svc publishes on every host interface (no
// host_ip, 0.0.0.0 or ::) as published:target, or target when the host port
// is ephemeral. Loopback and other specific binds are not listed.
func PublicPorts(svc types.ServiceConfig) []string {
	return publicPorts(svc)
}

// PublishedPorts lists all published ports, including specific interface binds.
// Swarm's ingress mesh publishes these on every node regardless of host_ip.
func PublishedPorts(svc types.ServiceConfig) []string { return publishedPorts(svc, false) }

// publicPorts lists the ports svc publishes on every host interface (no
// host_ip, 0.0.0.0 or ::) as published:target, or target when the host port
// is ephemeral. Loopback and other specific binds are not listed.
func publicPorts(svc types.ServiceConfig) []string {
	return publishedPorts(svc, true)
}

// publishedPorts lists svc's published ports like publicPorts; with
// onlyPublic false it lists specific (e.g. loopback) binds too.
func publishedPorts(svc types.ServiceConfig, onlyPublic bool) []string {
	var out []string
	for _, p := range svc.Ports {
		switch strings.Trim(p.HostIP, "[]") {
		case "", "0.0.0.0", "::":
		default:
			if onlyPublic {
				continue
			}
		}
		desc := fmt.Sprint(p.Target)
		if p.Published != "" {
			desc = p.Published + ":" + desc
		}
		out = append(out, desc)
	}
	return out
}

func sortedMapKeys[V any](m map[string]V) []string {
	k := make([]string, 0, len(m))
	for n := range m {
		k = append(k, n)
	}
	sort.Strings(k)
	return k
}

// socketOnlyPgIsready reports a healthcheck that runs pg_isready without a
// host, so it also passes against the image's first-boot socket-only server.
func socketOnlyPgIsready(hc *types.HealthCheckConfig) bool {
	if hc == nil || hc.Disable {
		return false
	}
	cmd := strings.Join(hc.Test, " ")
	if !strings.Contains(cmd, "pg_isready") {
		return false
	}
	if strings.Contains(cmd, "host=") { // a connection string with a host
		return false
	}
	for _, f := range strings.Fields(cmd) {
		if strings.HasPrefix(f, "-h") || strings.HasPrefix(f, "--host") || uriWithHost(f) {
			return false
		}
	}
	return true
}

// uriWithHost reports a postgres:// or postgresql:// connection URI (as
// -d or --dbname=) that names a host, e.g. postgres://u@db/x.
func uriWithHost(f string) bool {
	f = strings.Trim(f, `'"`)
	if _, v, ok := strings.Cut(f, "="); ok && strings.HasPrefix(f, "--") {
		f = strings.Trim(v, `'"`)
	}
	f = strings.TrimPrefix(f, "-d")
	rest, ok := strings.CutPrefix(f, "postgresql://")
	if !ok {
		if rest, ok = strings.CutPrefix(f, "postgres://"); !ok {
			return false
		}
	}
	authority, _, _ := strings.Cut(rest, "/")
	authority, _, _ = strings.Cut(authority, "?")
	if i := strings.LastIndex(authority, "@"); i >= 0 {
		authority = authority[i+1:]
	}
	host := authority
	if !strings.HasPrefix(host, "[") {
		host, _, _ = strings.Cut(host, ":")
	}
	return host != ""
}

// slowFirstProbe reports a timing-only healthcheck (no test, so the image's
// check is inherited and Yoho injects no fast-start fields) whose long
// interval delays the first probe.
func slowFirstProbe(hc *types.HealthCheckConfig) bool {
	return hc != nil && !hc.Disable && len(hc.Test) == 0 && hc.Interval != nil && time.Duration(*hc.Interval) > 5*time.Second &&
		hc.StartPeriod == nil && hc.StartInterval == nil
}

// rotateUserRe limits database role names Yoho quotes into SQL.
var rotateUserRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}$`)

// checkRotate validates one x-yoho.rotate entry.
func checkRotate(name string, r config.GeneratedRotate, generate map[string]string) []string {
	var out []string
	if _, ok := generate[name]; !ok {
		out = append(out, "not in this Service's x-yoho.generate")
	}
	switch r.Strategy {
	case "postgres", "mysql":
		if r.User != "" && !rotateUserRe.MatchString(r.User) {
			out = append(out, fmt.Sprintf("user %q must match %s", r.User, rotateUserRe))
		}
		if len(r.Command) > 0 {
			out = append(out, "command applies to strategy command only")
		}
	case "command":
		if len(r.Command) == 0 || strings.TrimSpace(strings.Join(r.Command, "")) == "" {
			out = append(out, "strategy command needs a command")
		}
		if r.User != "" {
			out = append(out, "user applies to strategies postgres and mysql only")
		}
	case "none":
		if r.User != "" || len(r.Command) > 0 {
			out = append(out, "strategy none takes no user or command")
		}
	default:
		out = append(out, fmt.Sprintf("unknown strategy %q (use postgres, mysql, command, none)", r.Strategy))
	}
	return out
}
