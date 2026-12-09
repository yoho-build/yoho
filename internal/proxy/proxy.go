// Package proxy manages the shared kamal-proxy on a Server: one container
// `yoho-proxy` on the external docker network `yoho` that every proxied
// Service joins. Routes are switched with `kamal-proxy deploy`, which
// health-gates the new target and drains the old one (ADR 0004).
package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

const (
	// DefaultImage is the pinned kamal-proxy image (latest tag on 2026-10-08).
	DefaultImage = "basecamp/kamal-proxy:v0.10.4"
	// Network is the external docker network shared by the Proxy and Apps.
	Network = "yoho"
	// ContainerName is the Proxy container on each Server.
	ContainerName = "yoho-proxy"
	// Volume holds kamal-proxy state (routes, certificates) across recreation.
	Volume = "yoho-proxy-config"

	stateDir    = "/home/kamal-proxy/.config/kamal-proxy"
	configLabel = "yoho.proxy.config"
	// MetricsPort serves kamal-proxy Prometheus metrics when
	// proxy.metrics is set, published on the Server's 127.0.0.1 only.
	MetricsPort = 9188
	// LabelAttach marks a Docker network the Proxy joins besides Network: a
	// scoped App's own network (ADR 0011). A recreated Proxy rejoins them.
	LabelAttach = "yoho.proxy.attach"
)

// runArgs preserves the original json-file configuration fingerprint.
func runArgs(cfg config.ProxyConfig) []string {
	return runArgsForDriver(cfg, "json-file")
}

// runArgsForDriver respects the daemon default: no --log-driver override.
// Rotation options are supported only by json-file and local logging.
func runArgsForDriver(cfg config.ProxyConfig, driver string) []string {
	image := Image(cfg)
	args := []string{
		"--name", ContainerName,
		"--network", Network,
		"--restart", "unless-stopped",
		"--volume", Volume + ":" + stateDir,
	}
	if driver == "json-file" || driver == "local" {
		args = append(args, "--log-opt", "max-size=10m")
	}
	bind := cfg.Bind
	if strings.Contains(bind, ":") && !strings.HasPrefix(bind, "[") {
		bind = "[" + bind + "]" // IPv6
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
	if !cfg.Metrics {
		return append(args, image, "kamal-proxy", "run")
	}
	// Loopback of the Server only, whatever Bind says: metrics are never public.
	m := strconv.Itoa(MetricsPort)
	args = append(args, "--publish", "127.0.0.1:"+m+":"+m)
	return append(args, image, "kamal-proxy", "run", "--metrics-port", m)
}

// configHash identifies the Proxy configuration; stored as a label so Boot
// can tell whether the running container matches.
func configHash(args []string) string {
	h := sha256.Sum256([]byte(strings.Join(args, "\x00")))
	return hex.EncodeToString(h[:8])
}

// desiredRunArgs keeps an already matching Proxy unchanged. A daemon logging
// change does not alter existing containers; only new/recreated ones inherit it.
func desiredRunArgs(ctx context.Context, host remote.Host, cfg config.ProxyConfig, label string) ([]string, error) {
	for _, args := range [][]string{runArgs(cfg), runArgsForDriver(cfg, "")} {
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
		return nil, errors.New("Docker returned an empty default logging driver")
	}
	return runArgsForDriver(cfg, driver), nil
}

// EnsureNetwork creates the shared `yoho` network if missing.
func EnsureNetwork(ctx context.Context, host remote.Host) error {
	script := "set -eu\ndocker network inspect " + Network + " >/dev/null 2>&1 || docker network create " + Network + " >/dev/null"
	if err := host.Run(ctx, remote.Cmd{Script: script}); err != nil {
		return fmt.Errorf("ensure docker network %s: %w", Network, err)
	}
	return nil
}

// indent prefixes every line of a script with two spaces.
func indent(script string) string {
	return "  " + strings.ReplaceAll(strings.TrimSuffix(script, "\n"), "\n", "\n  ") + "\n"
}

// networkPlanScript writes the networks a new Proxy must be on: yoho, plus
// every network the reattach helper would select. The same file is the attach
// list and the verify list.
func networkPlanScript(path string, skip bool) string {
	var b strings.Builder
	b.WriteString(": > " + path + "\n")
	b.WriteString("printf '%s\\n' " + remote.Quote(Network) + " >> " + path + "\n")
	if !skip {
		b.WriteString("docker network ls --filter label=" + LabelAttach + "=1 --format '{{.Name}}' >> " + path + "\n")
	}
	return b.String()
}

// attachAndVerifyScript connects container to every name in the plan except
// the network it was started on, then checks the live membership. It runs
// inside a journaled step: a failure exits the step, and the operation's EXIT
// trap rolls back. Docker prints a template's text literally, so each network
// name ends with {{println}}, not a "\n" between actions.
func attachAndVerifyScript(container, plan string) string {
	member := "got=$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{println $k}}{{end}}' " + container + ")\n"
	// Idempotent: connect only the networks the container is not on yet, so a
	// Proxy that already joined some of them can join the rest.
	return member +
		"while IFS= read -r net; do\n" +
		"  [ -n \"$net\" ] || continue\n" +
		"  [ \"$net\" = " + remote.Quote(Network) + " ] && continue\n" +
		"  if printf '%s\\n' \"$got\" | grep -Fqx -- \"$net\"; then continue; fi\n" +
		"  docker network connect \"$net\" " + container + "\n" +
		"done < " + plan + "\n" +
		member +
		"while IFS= read -r net; do\n" +
		"  [ -n \"$net\" ] || continue\n" +
		"  if ! printf '%s\\n' \"$got\" | grep -Fqx -- \"$net\"; then echo \"proxy is not on network $net\" >&2; exit 1; fi\n" +
		"done < " + plan + "\n"
}

// Boot ensures the network and a running Proxy matching cfg. Idempotent. When
// the configuration changed the container is recreated, which interrupts
// traffic for a moment; routes survive in the state volume.
func Boot(ctx context.Context, host remote.Host, cfg config.ProxyConfig, out io.Writer) error {
	return BootWith(ctx, host, cfg, out, BootOptions{})
}

// BootOptions tunes BootWith.
type BootOptions struct {
	// SkipNetwork leaves the `yoho` network alone. Swarm sets it: the network
	// is a cluster-wide attachable overlay created on a manager, and a worker
	// cannot see it until something attaches, so creating it there would make
	// a node-local bridge that shadows the overlay.
	SkipNetwork bool
	// Owner (TunnelOwner) labels Cloudflare Tunnel connectors and stops one
	// App from changing or removing connectors another App manages.
	Owner string
	// OnReboot, when set, runs the named Hook ("pre-proxy-reboot" before,
	// "post-proxy-reboot" after) around recreating an existing Proxy whose
	// configuration changed. A first boot or a plain start does not call it.
	OnReboot func(ctx context.Context, hook string) error
	// Timing is every wait of a journaled Caddy boot. Nil means
	// DefaultOpTiming.
	Timing *OpTiming
}

// BootWith is Boot with options.
//
// A Proxy whose configuration matches is kept (bootRun.keep): under the lock
// and the fence it is started when stopped, checked to answer, and joined to
// the scoped networks. Creating or recreating it is one journaled boot
// operation (journal.go, bootRun.launch) for either kind.
func BootWith(ctx context.Context, host remote.Host, cfg config.ProxyConfig, out io.Writer, opts BootOptions) error {
	if out == nil {
		out = io.Discard
	}
	if KindOf(cfg) == KindCaddy {
		return bootCaddy(ctx, host, cfg, out, opts)
	}
	return bootKamal(ctx, host, cfg, out, opts)
}

// Pull makes sure image is on the Server, pulling it when absent. Callers run
// it before the pre-proxy-reboot Hook, so a failed pull changes nothing.
func Pull(ctx context.Context, host remote.Host, image string) error {
	pull := "set -eu\ndocker image inspect " + remote.Quote(image) + " >/dev/null 2>&1 || docker pull -q " + remote.Quote(image) + " >/dev/null\n"
	if err := host.Run(ctx, remote.Cmd{Script: pull}); err != nil {
		return fmt.Errorf("pull %s (the running Proxy was not touched): %w", image, err)
	}
	return nil
}

// proxyLockScript returns POSIX sh that takes a Server-wide lock named by base
// and holds it until the script exits. With flock(1) it locks the file
// base.flock on fd 9; the kernel drops the lock on exit, so there is no stale
// state. Without flock it falls back to an atomic mkdir of base.lock.d that is
// never reclaimed automatically (reclaiming races); the operator removes it.
// Either way it waits up to two minutes.
// LockScript takes the Server-wide Proxy lock, including the mkdir fallback
// used when flock(1) is absent. Every Proxy writer uses it.
func LockScript() string { return proxyLockScript(release.Root + "/proxy") }

func proxyLockScript(base string) string {
	file := remote.Quote(base + ".flock")
	dir := remote.Quote(base + ".lock.d")
	return "lockf=" + file + "\n" +
		"lockd=" + dir + "\n" +
		"mkdir -p \"$(dirname \"$lockf\")\"\n" +
		"if type flock >/dev/null 2>&1; then\n" +
		"  exec 9>\"$lockf\"\n" +
		"  flock -w 120 9 || { echo \"proxy lock $lockf is held by another yoho run\" >&2; exit 1; }\n" +
		"else\n" +
		"  waited=0\n" +
		"  until mkdir \"$lockd\" 2>/dev/null; do\n" +
		"    waited=$((waited + 1))\n" +
		"    if [ \"$waited\" -ge 120 ]; then echo \"proxy lock $lockd is held; if no yoho run is active, remove it with: rmdir $lockd\" >&2; exit 1; fi\n" +
		"    sleep 1\n" +
		"  done\n" +
		"  trap 'rmdir \"$lockd\"' EXIT\n" +
		"fi\n" +
		"if [ -f " + remote.Quote(switchingPath()) + " ]; then echo 'a Proxy switch is running; retry after it ends, or run `yoho proxy switch --abort`' >&2; exit 78; fi\n"
}

// liveProxy is yoho-proxy as Docker reports it.
type liveProxy struct {
	Exists  bool
	ID      string // the full container ID
	Label   string // the yoho.proxy.config label
	Running bool
	Image   string // as configured, normally a tag
	Kind    Kind   // an absent yoho.proxy.kind label is kamal-proxy
}

// readLiveProxy reads yoho-proxy. Existence comes from `container ls`, which
// fails when Docker does; the inspect of a container that exists is strict.
func readLiveProxy(ctx context.Context, host remote.Host) (liveProxy, error) {
	state, err := host.Output(ctx, remote.Cmd{Script: inspectProxyScript()})
	if err != nil {
		return liveProxy{}, fmt.Errorf("inspect proxy: %w", err)
	}
	state = strings.TrimSpace(state)
	if state == "" {
		return liveProxy{Kind: KindKamal}, nil
	}
	parts := strings.Split(state, "|")
	field := func(i int) string {
		if i < len(parts) {
			return parts[i]
		}
		return ""
	}
	live := liveProxy{Exists: true, Label: field(0), Running: field(1) == "true", Image: field(2), Kind: KindKamal, ID: field(4)}
	if k := field(3); k != "" {
		live.Kind = Kind(k)
	}
	return live, nil
}

// inspectProxy reads the Proxy container's config label, running state and kind.
// An absent yoho.proxy.kind label is kamal-proxy.
func inspectProxy(ctx context.Context, host remote.Host) (label string, running, exists bool, kind Kind, err error) {
	label, running, _, kind, exists, err = inspectProxyImage(ctx, host)
	return
}

// inspectProxyImage is inspectProxy plus the image the container was created
// from (as configured, normally a tag).
func inspectProxyImage(ctx context.Context, host remote.Host) (label string, running bool, image string, kind Kind, exists bool, err error) {
	live, err := readLiveProxy(ctx, host)
	if err != nil {
		return "", false, "", "", false, err
	}
	return live.Label, live.Running, live.Image, live.Kind, live.Exists, nil
}

func inspectProxyScript() string {
	return "set -eu\n" +
		containerQuery("c", ContainerName) +
		"if [ -z \"$c\" ]; then exit 0; fi\n" +
		"docker container inspect -f '{{index .Config.Labels \"" + configLabel + "\"}}|{{.State.Running}}|{{.Config.Image}}|{{index .Config.Labels \"" + kindLabel + "\"}}|{{.Id}}' " + ContainerName + "\n"
}

// WithLiveKind returns cfg with Kind set from the running Proxy. The Gate
// does not own the Server's Proxy configuration, so its deploys follow the
// container that is actually serving. An absent container keeps cfg.
func WithLiveKind(ctx context.Context, host remote.Host, cfg config.ProxyConfig) (config.ProxyConfig, error) {
	_, _, image, kind, exists, err := inspectProxyImage(ctx, host)
	if err != nil || !exists {
		return cfg, err
	}
	cfg.Kind = string(kind)
	if image != "" && ImageMatchesKind(image, kind) {
		cfg.Image = image
	} else if !ImageMatchesKind(cfg.Image, kind) {
		cfg.Image = ""
	}
	return cfg, nil
}

// NeedsBoot reports, read-only, whether Boot would create, recreate or start
// the Proxy for cfg, and why.
func NeedsBoot(ctx context.Context, host remote.Host, cfg config.ProxyConfig) (bool, string, error) {
	label, running, current, kind, exists, err := inspectProxyImage(ctx, host)
	if err != nil {
		return false, "", err
	}
	wantKind := KindOf(cfg)
	if exists && kind != wantKind {
		return true, "proxy kind drift: running " + string(kind) + ", configured " + string(wantKind) + " (`yoho proxy switch --kind " + string(wantKind) + "`)", nil
	}
	var args []string
	if wantKind == KindCaddy {
		args, err = caddyDesiredArgs(ctx, host, cfg, label)
	} else {
		args, err = desiredRunArgs(ctx, host, cfg, label)
	}
	if err != nil {
		return false, "", err
	}
	switch {
	case !exists:
		return true, "proxy container " + ContainerName + " is missing", nil
	case label != configHash(args):
		why := "proxy configuration changed (recreated, brief proxy downtime)"
		if want := Image(cfg); current != "" && current != want {
			kind := "upgrade"
			if CompareImages(current, want) > 0 {
				kind = "downgrade"
			}
			why = kind + " " + VersionLabel(current) + " -> " + VersionLabel(want) + " (recreated, brief proxy downtime; routes are kept)"
		}
		if cfg.Metrics {
			why += "; metrics on 127.0.0.1:" + strconv.Itoa(MetricsPort)
		}
		return true, why, nil
	case !running:
		return true, "proxy container is stopped", nil
	}
	return false, "", nil
}

// Route is one kamal-proxy route.
type Route struct {
	Service      string   `json:"service"`
	Hosts        []string `json:"hosts,omitempty"`
	PathPrefixes []string `json:"path_prefixes,omitempty"`
	Target       string   `json:"target"` // comma-separated host:port list
	State        string   `json:"state"`
	TLS          bool     `json:"tls,omitempty"`
}

// ParseRoutes parses `kamal-proxy list --json`.
func ParseRoutes(out string) ([]Route, error) {
	out = strings.TrimSpace(out)
	if out == "" || out == "null" {
		return nil, nil
	}
	var m map[string]struct {
		Hosts        []string `json:"hosts"`
		PathPrefixes []string `json:"path_prefixes"`
		Targets      []string `json:"targets"`
		State        string   `json:"state"`
		TLS          bool     `json:"tls"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return nil, fmt.Errorf("parse kamal-proxy list: %w", err)
	}
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	routes := make([]Route, 0, len(names))
	for _, n := range names {
		r := m[n]
		routes = append(routes, Route{Service: n, Hosts: r.Hosts, PathPrefixes: r.PathPrefixes, Target: strings.Join(r.Targets, ","), State: r.State, TLS: r.TLS})
	}
	return routes, nil
}

// List returns the Proxy's routes, sorted by Service. Read-only: it only
// classifies the Caddy generation (classifyCurrent) and never repairs it.
// It reports only routes proved live: the state of the generation the live
// config matches. When that cannot be proved it is an error, never the
// stored routes and never an empty list. Callers that go on to change routes
// call RepairCurrent first. A Server
// that never ran the Proxy (no container) has no routes: nil, nil. An error
// means the Proxy exists but could not be queried (for example not running).
// The script prints `kind=<k>` before the payload. Output without that header
// (older fakes) still parses as kamal-proxy.
func List(ctx context.Context, host remote.Host) ([]Route, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := readShared(ctx, host, listScript())
	if err != nil {
		return nil, fmt.Errorf("list proxy routes: %w", err)
	}
	routes, snap, err := parseListOutput(out)
	if err != nil || snap.Kind != KindCaddy {
		return routes, err
	}
	c := classifyCurrent(snap)
	if !c.proven() {
		return nil, fmt.Errorf("list proxy routes: %w", c.err(host.Name()))
	}
	return routesFromState(c.Live), nil
}

// DeployOptions configure one route.
type DeployOptions struct {
	// Hostnames routed to the target. Empty: catch-all.
	Hosts []string
	// Path prefixes routed to the target (kamal-proxy --path-prefix). Empty: "/".
	PathPrefixes []string
	// StripPathPrefix controls kamal-proxy --strip-path-prefix. Nil defaults to true.
	StripPathPrefix *bool
	HealthPath      string
	// Zero: probe the traffic target port / use the pinned Proxy probe timeout.
	HealthPort    int
	HealthTimeout time.Duration
	TLS           bool
	TLSStaging    bool
	// TLSOnDemandURL is kamal-proxy --tls-on-demand-url: a path on the
	// Service or an absolute http(s) URL. Requires TLS and forbids Hosts.
	TLSOnDemandURL string
	// Zero: kamal-proxy defaults.
	DeployTimeout time.Duration
	DrainTimeout  time.Duration
	// ResponseTimeout is kamal-proxy --target-timeout. Zero: kamal-proxy default.
	ResponseTimeout time.Duration
	// Nil: kamal-proxy default (no buffering, unlimited bodies, 1 MiB memory).
	BufferRequests  *bool
	BufferResponses *bool
	MaxRequestBody  *int64
	MaxResponseBody *int64
	BufferMemory    *int64
}

// ServiceDeployOptions maps retained per-Service settings for both runtimes.
// The caller applies existing path/deploy/drain defaults; omitted HTTP probe
// settings remain zero so kamal-proxy supplies its own defaults.
func ServiceDeployOptions(p config.ServiceProxy) (DeployOptions, error) {
	if err := p.Validate(); err != nil {
		return DeployOptions{}, err
	}
	tls := p.TLS
	if p.SSL != nil {
		tls = *p.SSL
	}
	o := DeployOptions{
		Hosts: slices.Clone(p.Hosts), HealthPath: p.HealthPath, TLS: tls,
		TLSOnDemandURL: p.CustomDomainsAllow(),
		TLSStaging:     p.TLSStaging,
		DeployTimeout:  time.Duration(p.DeployTimeout) * time.Second,
		DrainTimeout:   time.Duration(p.DrainTimeout) * time.Second,
	}
	if len(p.PathPrefixes) > 0 {
		norm := p.NormalizedPathPrefixes()
		if len(norm) > 1 || norm[0] != "/" {
			o.PathPrefixes = norm
		}
	}
	if p.StripPathPrefix != nil && !*p.StripPathPrefix {
		v := false
		o.StripPathPrefix = &v
	}
	if p.HealthPort != nil {
		o.HealthPort = *p.HealthPort
	}
	if p.HealthTimeout != nil {
		// ValidateHealthCheck has already parsed and checked the duration.
		o.HealthTimeout, _ = time.ParseDuration(*p.HealthTimeout)
	}
	if p.ResponseTimeout != nil {
		o.ResponseTimeout = time.Duration(*p.ResponseTimeout) * time.Second
	}
	if b := p.Buffering; b != nil {
		o.BufferRequests = clonePtr(b.Requests)
		o.BufferResponses = clonePtr(b.Responses)
		o.MaxRequestBody = clonePtr(b.MaxRequestBody)
		o.MaxResponseBody = clonePtr(b.MaxResponseBody)
		o.BufferMemory = clonePtr(b.Memory)
	}
	return o, nil
}

// DeployArgs is the kamal-proxy argv for Deploy (exported for tests and
// dry-run output). target is host:port; several may be comma-separated
// (kamal-proxy --target is a list flag). It execs yoho-proxy.
func DeployArgs(service, target string, opts DeployOptions) []string {
	return DeployArgsOn(ContainerName, service, target, opts)
}

// DeployArgsOn is DeployArgs exec'd in container.
func DeployArgsOn(container, service, target string, opts DeployOptions) []string {
	argv := []string{"docker", "exec", container, "kamal-proxy", "deploy", service, "--target", target}
	for _, h := range opts.Hosts {
		argv = append(argv, "--host", h)
	}
	for _, pp := range opts.PathPrefixes {
		argv = append(argv, "--path-prefix", pp)
	}
	if opts.StripPathPrefix != nil && !*opts.StripPathPrefix {
		argv = append(argv, "--strip-path-prefix=false")
	}
	if opts.HealthPath != "" {
		argv = append(argv, "--health-check-path", opts.HealthPath)
	}
	if opts.HealthPort > 0 {
		argv = append(argv, "--health-check-port", strconv.Itoa(opts.HealthPort))
	}
	if opts.HealthTimeout > 0 {
		argv = append(argv, "--health-check-timeout", opts.HealthTimeout.String())
	}
	if opts.TLS {
		argv = append(argv, "--tls")
	}
	if opts.TLSStaging {
		argv = append(argv, "--tls-staging")
	}
	if opts.TLSOnDemandURL != "" {
		argv = append(argv, "--tls-on-demand-url", opts.TLSOnDemandURL)
	}
	if opts.DeployTimeout > 0 {
		argv = append(argv, "--deploy-timeout", opts.DeployTimeout.String())
	}
	if opts.DrainTimeout > 0 {
		argv = append(argv, "--drain-timeout", opts.DrainTimeout.String())
	}
	if opts.ResponseTimeout > 0 {
		argv = append(argv, "--target-timeout", opts.ResponseTimeout.String())
	}
	if opts.BufferRequests != nil {
		argv = append(argv, "--buffer-requests="+strconv.FormatBool(*opts.BufferRequests))
	}
	if opts.BufferResponses != nil {
		argv = append(argv, "--buffer-responses="+strconv.FormatBool(*opts.BufferResponses))
	}
	if opts.MaxRequestBody != nil {
		argv = append(argv, "--max-request-body", strconv.FormatInt(*opts.MaxRequestBody, 10))
	}
	if opts.MaxResponseBody != nil {
		argv = append(argv, "--max-response-body", strconv.FormatInt(*opts.MaxResponseBody, 10))
	}
	if opts.BufferMemory != nil {
		argv = append(argv, "--buffer-memory", strconv.FormatInt(*opts.BufferMemory, 10))
	}
	return argv
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Deploy routes service to target. kamal-proxy waits until the target is
// healthy, switches traffic, and drains the previous target before
// returning; on failure the previous target keeps serving.
func Deploy(ctx context.Context, host remote.Host, service, target string, opts DeployOptions) error {
	if service == "" || target == "" {
		return errors.New("proxy deploy: service and target are required")
	}
	if opts.TLSStaging && !opts.TLS {
		return fmt.Errorf("proxy deploy %s: tls-staging requires tls", service)
	}
	if opts.TLS && len(opts.PathPrefixes) > 0 {
		hasRoot := false
		for _, pp := range opts.PathPrefixes {
			if "/"+strings.Trim(pp, "/") == "/" {
				hasRoot = true
				break
			}
		}
		if !hasRoot {
			return fmt.Errorf("proxy deploy %s: tls requires serving the root path /", service)
		}
	}
	if opts.HealthPort < 0 || opts.HealthPort > 65535 || opts.HealthTimeout < 0 {
		return fmt.Errorf("proxy deploy %s: invalid HTTP probe port or timeout", service)
	}
	if opts.TLSOnDemandURL != "" {
		if !opts.TLS {
			return fmt.Errorf("proxy deploy %s: tls-on-demand-url requires tls", service)
		}
		if len(opts.Hosts) > 0 {
			return fmt.Errorf("proxy deploy %s: tls-on-demand-url cannot be set with hosts", service)
		}
	} else if opts.TLS && len(opts.Hosts) == 0 {
		return fmt.Errorf("proxy deploy %s: tls requires at least one host", service)
	}
	body := remote.QuoteArgs(DeployArgs(service, target, opts)...) + "\n"
	if err := host.Run(ctx, remote.Cmd{Script: withKamalLock(host.Name(), body, "")}); err != nil {
		return fmt.Errorf("proxy deploy %s -> %s: %w", service, target, mapProxyExit(host.Name(), err))
	}
	return nil
}

// Remove deletes the route for service. The live kind is read inside the
// same remote script: kamal-proxy removes immediately, Caddy returns here
// for a compare-and-swap commit.
func Remove(ctx context.Context, host remote.Host, service string) error {
	out, err := host.Output(ctx, remote.Cmd{Script: removeKindScript(host.Name(), service)})
	if err != nil {
		return fmt.Errorf("proxy remove %s: %w", service, mapProxyExit(host.Name(), err))
	}
	if strings.TrimSpace(out) == "caddy" {
		return removeCaddyRoute(ctx, host, service, "")
	}
	return nil
}

// withKamalLock holds a shared flock around one kamal-proxy argv so an
// exclusive kind switch cannot interleave. The mkdir fallback stays exclusive.
// fenceOwner skips the switch fence when it matches the fence file.
func withKamalLock(server, body, fenceOwner string) string {
	base := release.Root + "/proxy"
	file := remote.Quote(base + ".flock")
	dir := remote.Quote(base + ".lock.d")
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString("lockf=" + file + "\n")
	b.WriteString("lockd=" + dir + "\n")
	b.WriteString("mkdir -p \"$(dirname \"$lockf\")\"\n")
	b.WriteString("if type flock >/dev/null 2>&1; then\n")
	b.WriteString("  exec 9>\"$lockf\"\n")
	b.WriteString("  flock -s -w 120 9 || { echo \"proxy lock $lockf is held by another yoho run\" >&2; exit 1; }\n")
	b.WriteString("else\n")
	b.WriteString("  waited=0\n")
	b.WriteString("  until mkdir \"$lockd\" 2>/dev/null; do\n")
	b.WriteString("    waited=$((waited + 1))\n")
	b.WriteString("    if [ \"$waited\" -ge 120 ]; then echo \"proxy lock $lockd is held; if no yoho run is active, remove it with: rmdir $lockd\" >&2; exit 1; fi\n")
	b.WriteString("    sleep 1\n")
	b.WriteString("  done\n")
	b.WriteString("  trap 'rmdir \"$lockd\"' EXIT\n")
	b.WriteString("fi\n")
	b.WriteString("sw=" + remote.Quote(switchingPath()) + "\n")
	b.WriteString("if [ -f \"$sw\" ]; then\n")
	b.WriteString("  fid=$(sed -n 's/^id=//p' \"$sw\" | head -n 1)\n")
	if fenceOwner != "" {
		b.WriteString("  if [ \"$fid\" != " + remote.Quote(fenceOwner) + " ]; then\n")
	}
	b.WriteString("    echo " + remote.Quote("a Proxy switch is running on "+server+"; retry after it ends, or run `yoho proxy switch --abort` if it crashed") + " >&2\n")
	b.WriteString("    exit " + strconv.Itoa(exitFence) + "\n")
	if fenceOwner != "" {
		b.WriteString("  fi\n")
	}
	b.WriteString("fi\n")
	b.WriteString(containerQuery("c", ContainerName))
	b.WriteString("kind=" + queryField("c", qKind) + "\n")
	b.WriteString("if [ -n \"$kind\" ]; then echo " + remote.Quote("the Proxy on "+server+" is now ") + "\"$kind; run the deploy again\" >&2; exit " + strconv.Itoa(exitKind) + "; fi\n")
	b.WriteString(body + "\n")
	return b.String()
}

func removeKindScript(server, service string) string {
	return "set -eu\n" +
		containerQuery("c", ContainerName) +
		"kind=" + queryField("c", qKind) + "\n" +
		"if [ \"$kind\" = caddy ]; then printf 'caddy\\n'; exit 0; fi\n" +
		withKamalLock(server, remote.QuoteArgs("docker", "exec", ContainerName, "kamal-proxy", "remove", service)+"\n", "") +
		"printf 'removed\\n'\n"
}

// DeployRoute deploys spec through cfg's Proxy kind. Kamal joins Targets
// and calls Deploy, so the argv is unchanged.
func DeployRoute(ctx context.Context, host remote.Host, cfg config.ProxyConfig, spec RouteSpec) error {
	if err := validateRouteName(spec.Name); err != nil {
		return err
	}
	if len(spec.Targets) == 0 {
		return fmt.Errorf("proxy deploy %s: at least one target is required", spec.Name)
	}
	if KindOf(cfg) == KindCaddy {
		return deployCaddy(ctx, host, cfg, spec)
	}
	return Deploy(ctx, host, spec.Name, strings.Join(spec.Targets, ","), optionsFromSpec(spec.Options))
}

// RemoveRoute deletes the route, dispatching on the live Proxy kind.
func RemoveRoute(ctx context.Context, host remote.Host, name string) error {
	if err := validateRouteName(name); err != nil {
		return err
	}
	return Remove(ctx, host, name)
}
