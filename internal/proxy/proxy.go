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
	"net/netip"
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
	// DefaultImage is the pinned kamal-proxy image (latest tag on 2026-12-14,
	// commit ef6eb213914879a91f35be6e6c9153c287ea8d1c).
	DefaultImage = "basecamp/kamal-proxy:v0.10.5"
	// MinSafeVersion is the minimum kamal-proxy version without known published
	// security advisories (v0.10.1 fixes GHSA-g5gj-723m-2f9x, v0.10.2 fixes
	// GHSA-g8jf-9mcc-x4f2, and v0.10.5 fixes Go/dependency CVEs GO-2026-7037..7052).
	MinSafeVersion = "v0.10.5"
	// MinClientTimeoutsVersion is the first kamal-proxy version whose `run`
	// command supports --read-header-timeout, --idle-timeout, and
	// --request-body-timeout.
	MinClientTimeoutsVersion = "v0.10.2"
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
	if cfg.Metrics {
		// Loopback of the Server only, whatever Bind says: metrics are never public.
		m := strconv.Itoa(MetricsPort)
		args = append(args, "--publish", "127.0.0.1:"+m+":"+m)
	}
	args = append(args, image, "kamal-proxy", "run")
	if cfg.Metrics {
		args = append(args, "--metrics-port", strconv.Itoa(MetricsPort))
	}
	if v, ok := proxyTimeoutArg(cfg.ReadHeaderTimeout); ok {
		args = append(args, "--read-header-timeout", v)
	}
	if v, ok := proxyTimeoutArg(cfg.IdleTimeout); ok {
		args = append(args, "--idle-timeout", v)
	}
	if v, ok := proxyTimeoutArg(cfg.RequestBodyTimeout); ok {
		args = append(args, "--request-body-timeout", v)
	}
	return args
}

func proxyTimeoutArg(raw *string) (string, bool) {
	if raw == nil {
		return "", false
	}
	d, err := config.ParseProxyTimeout(*raw)
	if err != nil {
		return "", false
	}
	return d.String(), true
}

// CheckTimeoutSupport refuses client timeout flags when the configured
// kamal-proxy image tag is older than MinClientTimeoutsVersion, preventing a
// replacement swap from launching a container that immediately exits on an
// unknown flag and deletes the previous working Proxy.
func CheckTimeoutSupport(cfg config.ProxyConfig) error {
	if cfg.ReadHeaderTimeout == nil && cfg.IdleTimeout == nil && cfg.RequestBodyTimeout == nil {
		return nil
	}
	if KindOf(cfg) == KindCaddy {
		return fmt.Errorf("proxy client timeouts (read_header_timeout/idle_timeout/request_body_timeout) are only supported by kamal-proxy (proxy.kind is caddy)")
	}
	img := Image(cfg)
	if cmp, ok := CompareVersions(imageTag(img), MinClientTimeoutsVersion); ok && cmp < 0 {
		return fmt.Errorf("proxy client timeouts (read_header_timeout/idle_timeout/request_body_timeout) require kamal-proxy %s or later; configured image is %s", MinClientTimeoutsVersion, VersionLabel(img))
	}
	return nil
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
// the configuration changed the container is recreated (unless that would
// downgrade the running image), which interrupts traffic for a moment; routes
// survive in the state volume.
func Boot(ctx context.Context, host remote.Host, cfg config.ProxyConfig, out io.Writer) error {
	return BootWith(ctx, host, cfg, out, BootOptions{Recreate: true})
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
	// Recreate permits recreating an existing Proxy whose image or
	// configuration differs from cfg (causing brief proxy downtime for every
	// App on the Server). When false (the default for deploy, apply and
	// rollback), an existing Proxy is kept as-is (started if stopped) and the
	// drift is reported to out.
	Recreate bool
	// AllowDowngrade permits recreating the Proxy with an older image than
	// the running one when Recreate is true. Ignored when Recreate is false.
	AllowDowngrade bool
	// ExpectedImage, when non-empty with Recreate: true, binds replacement
	// (including an approved saved-plan downgrade) to this exact inspected
	// source image under the Server-wide Proxy lock.
	ExpectedImage string
	// Timing is every wait of a journaled boot. Nil means DefaultOpTiming.
	Timing *OpTiming
}

// driftNotice describes why an existing Proxy differs from cfg when it will
// be kept rather than recreated.
func driftNotice(current, want string, cfg config.ProxyConfig) string {
	var msg string
	if current != "" && current != want {
		if CompareImages(current, want) > 0 {
			msg = "downgrade " + VersionLabel(current) + " -> " + VersionLabel(want) + " skipped (keeping existing proxy; run `yoho upgrade` to update Yoho CLI, or pass --force to downgrade)"
		} else {
			msg = "upgrade " + VersionLabel(current) + " -> " + VersionLabel(want) + " available (keeping existing proxy; run `yoho proxy upgrade` or pass --force to recreate)"
		}
	} else {
		msg = "proxy configuration differs (keeping existing proxy; run `yoho proxy boot` or pass --force to recreate)"
		if cfg.Metrics {
			msg += "; metrics on 127.0.0.1:" + strconv.Itoa(MetricsPort)
		}
	}
	if KindOf(cfg) == KindKamal {
		if adv := SecurityAdvisory(current); adv != "" {
			return "SECURITY: " + adv + "; " + msg
		}
	}
	return msg
}

// canonicalIP normalizes IPv4/IPv6 spellings (e.g. "[0:0:0:0:0:0:0:1]" -> "::1")
// while leaving empty or non-IP strings trimmed of brackets.
func canonicalIP(s string) string {
	b := strings.Trim(strings.TrimSpace(s), "[]")
	if b == "" {
		return ""
	}
	if addr, err := netip.ParseAddr(b); err == nil {
		return addr.String()
	}
	return b
}

// restrictedBind returns the normalized explicit bind IP when cfg restricts
// published ports to a specific interface (not empty, 0.0.0.0, or ::).
func restrictedBind(cfg config.ProxyConfig) string {
	b := canonicalIP(cfg.Bind)
	if b == "" || b == "0.0.0.0" || b == "::" {
		return ""
	}
	return b
}

// disabledPortsGuardSh returns POSIX sh that refuses to keep or start an
// existing yoho-proxy publishing 80/tcp or 443/tcp in a way cfg forbids:
// a disabled port (http_port/https_port: 0, ADR 0019), a binding outside an
// explicit restricted proxy.bind address, or a missing required protocol port
// when cfg uses direct ingress (cfg.Tunnel == nil).
func disabledPortsGuardSh(cfg config.ProxyConfig) string {
	disHTTP := cfg.HTTPPort != nil && *cfg.HTTPPort == 0
	disHTTPS := cfg.HTTPSPort != nil && *cfg.HTTPSPort == 0
	wantHTTP := cfg.Tunnel == nil && !disHTTP
	wantHTTPS := cfg.Tunnel == nil && !disHTTPS
	bind := restrictedBind(cfg)
	if !disHTTP && !disHTTPS && !wantHTTP && !wantHTTPS && bind == "" {
		return ""
	}
	var checks []string
	if disHTTP {
		checks = append(checks, `case ",$pub," in *",80/tcp="*) bad="${bad:+$bad, }80/tcp" ;; esac`)
	}
	if disHTTPS {
		checks = append(checks, `case ",$pub," in *",443/tcp="*) bad="${bad:+$bad, }443/tcp" ;; esac`)
	}
	if wantHTTP {
		checks = append(checks, `case ",$pub," in *",80/tcp="*) ;; *) bad="${bad:+$bad, }missing 80/tcp" ;; esac`)
	}
	if wantHTTPS {
		checks = append(checks, `case ",$pub," in *",443/tcp="*) ;; *) bad="${bad:+$bad, }missing 443/tcp" ;; esac`)
	}
	if bind != "" {
		checks = append(checks,
			`old_ifs=$IFS; IFS=,`,
			`for entry in $pub; do`,
			`  [ -n "$entry" ] || continue`,
			`  ip=${entry#*=}`,
			`  ip=${ip#[}; ip=${ip%]}`,
			`  if [ "$ip" != `+remote.Quote(bind)+` ]; then bad="${bad:+$bad, }$entry"; fi`,
			`done`,
			`IFS=$old_ifs`,
		)
	}
	return "  pub=$(docker container inspect -f '{{range $k, $v := .HostConfig.PortBindings}}{{if or (eq $k \"80/tcp\") (eq $k \"443/tcp\")}}{{range $v}}{{$k}}={{.HostIp}},{{end}}{{end}}{{end}}' " + ContainerName + ")\n" +
		"  bad=\"\"\n" +
		"  " + strings.Join(checks, "\n  ") + "\n" +
		"  if [ -n \"$bad\" ]; then\n" +
		"    echo \"" + ContainerName + " has incompatible port bindings ($bad); run yoho proxy boot to reconfigure\" >&2\n" +
		"    exit 1\n" +
		"  fi\n"
}

// portExposureError reports when an existing Proxy's port bindings are
// incompatible with cfg: a port explicitly disabled (http_port/https_port: 0,
// ADR 0019), a binding outside an explicit restricted proxy.bind address, or
// a missing required HTTP/HTTPS port when switching to direct ingress.
// allowForce controls whether the hint also mentions --force.
func portExposureError(hostName string, cfg config.ProxyConfig, pubPorts string, hasPorts, allowForce bool) error {
	hint := "run `yoho proxy boot` to reconfigure it (brief proxy downtime)"
	if allowForce {
		hint = "run `yoho proxy boot` or pass --force to reconfigure it (brief proxy downtime)"
	}
	bind := restrictedBind(cfg)
	var disabled []string
	var badBind []string
	seenDisabled := map[string]bool{}
	seenBind := map[string]bool{}
	has80, has443 := false, false
	for _, entry := range strings.Split(pubPorts, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		port, ip, hasIP := strings.Cut(entry, "=")
		switch port {
		case "80/tcp":
			has80 = true
			if cfg.HTTPPort != nil && *cfg.HTTPPort == 0 && !seenDisabled[port] {
				seenDisabled[port] = true
				disabled = append(disabled, port)
				continue
			}
		case "443/tcp":
			has443 = true
			if cfg.HTTPSPort != nil && *cfg.HTTPSPort == 0 && !seenDisabled[port] {
				seenDisabled[port] = true
				disabled = append(disabled, port)
				continue
			}
		default:
			continue
		}
		if bind != "" {
			normIP := canonicalIP(ip)
			if !hasIP || normIP != bind {
				disp := normIP
				if disp == "" {
					disp = "0.0.0.0"
				}
				label := port + " on " + disp
				if !seenBind[label] {
					seenBind[label] = true
					badBind = append(badBind, label)
				}
			}
		}
	}
	if len(disabled) > 0 {
		return fmt.Errorf("%s runs %s with published ports (%s), incompatible with proxy configuration that disables them (http_port/https_port: 0); %s", hostName, ContainerName, strings.Join(disabled, ", "), hint)
	}
	if len(badBind) > 0 {
		return fmt.Errorf("%s runs %s bound to %s, incompatible with configured proxy.bind %s; %s", hostName, ContainerName, strings.Join(badBind, ", "), cfg.Bind, hint)
	}
	if hasPorts && cfg.Tunnel == nil {
		wantHTTP := cfg.HTTPPort == nil || *cfg.HTTPPort != 0
		wantHTTPS := cfg.HTTPSPort == nil || *cfg.HTTPSPort != 0
		var missing []string
		if wantHTTP && !has80 {
			missing = append(missing, "80/tcp")
		}
		if wantHTTPS && !has443 {
			missing = append(missing, "443/tcp")
		}
		if len(missing) > 0 {
			return fmt.Errorf("%s runs %s without required published ports (%s), incompatible with direct ingress; %s", hostName, ContainerName, strings.Join(missing, ", "), hint)
		}
	}
	return nil
}

// proxyUnhealthy reports Docker container states that cannot be used or
// started in place (paused, restarting, dead, removing).
func proxyUnhealthy(status string) bool {
	return status != "" && status != "running" && status != "exited" && status != "created"
}

// lockedStartScript returns POSIX sh that acquires the Server-wide Proxy lock,
// distinguishes missing containers from Docker errors, restores yoho-proxy-old
// if yoho-proxy is missing, enforces disabledPortsGuardSh when checkPorts is
// true, optionally requires the config label to still match wantLabel, and
// starts yoho-proxy if it is stopped. When allowMissing is false, a vanished
// container fails closed instead of exiting 0.
func lockedStartScript(cfg config.ProxyConfig, checkPorts, allowMissing bool, wantLabel string) string {
	old := ContainerName + "-old"
	var guard string
	if checkPorts {
		guard = disabledPortsGuardSh(cfg)
	}
	var labelGuard string
	if wantLabel != "" {
		labelGuard = "cur_lbl=$(docker container inspect -f '{{with index .Config.Labels \"" + configLabel + "\"}}{{.}}{{end}}' " + ContainerName + ")\n" +
			"if [ \"$cur_lbl\" != " + remote.Quote(wantLabel) + " ]; then\n" +
			"  echo \"proxy configuration changed while waiting for lock; rerun\" >&2\n" +
			"  exit 1\n" +
			"fi\n"
	}
	missingAction := `echo "` + ContainerName + ` disappeared while waiting for lock; rerun" >&2; exit 1`
	if allowMissing {
		missingAction = "exit 0"
	}
	return "set -eu\n" +
		proxyLockScript(release.Root+"/proxy") +
		"inspect_state() {\n" +
		"  if ! out=$(docker container inspect -f '{{.State.Status}}' \"$1\" 2>&1); then\n" +
		"    case \"$out\" in *\"No such container\"*|*\"No such object\"*) printf ''; return 0 ;; esac\n" +
		"    printf '%s\\n' \"$out\" >&2; return 1\n" +
		"  fi\n" +
		"  printf '%s' \"$out\"\n" +
		"}\n" +
		"st=$(inspect_state " + ContainerName + ")\n" +
		"if [ -z \"$st\" ]; then\n" +
		"  old_st=$(inspect_state " + old + ")\n" +
		"  if [ -n \"$old_st\" ]; then\n" +
		"    docker rename " + old + " " + ContainerName + "\n" +
		"    st=$old_st\n" +
		"  else\n" +
		"    " + missingAction + "\n" +
		"  fi\n" +
		"fi\n" +
		"case \"$st\" in\n" +
		"  running|exited|created) ;;\n" +
		"  *) echo \"proxy container " + ContainerName + " is $st; run yoho proxy boot to recreate it\" >&2; exit 1 ;;\n" +
		"esac\n" +
		labelGuard +
		guard +
		"if [ \"$st\" != \"running\" ]; then\n" +
		"  docker start " + ContainerName + " >/dev/null\n" +
		"fi\n"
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
	if err := CheckTimeoutSupport(cfg); err != nil {
		return err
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

// LockScript takes the Server-wide Proxy lock, including the mkdir fallback
// used when flock(1) is absent. Every Proxy writer uses it.
func LockScript() string { return proxyLockScript(release.Root + "/proxy") }

// proxyLockScript returns POSIX sh that takes a Server-wide lock named by base
// and holds it until the script exits. With flock(1) it locks the file
// base.flock on fd 9; the kernel drops the lock on exit, so there is no stale
// state. Without flock it falls back to an atomic mkdir of base.lock.d that is
// never reclaimed automatically (reclaiming races); the operator removes it.
// Either way it waits up to two minutes.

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

// liveProxy is yoho-proxy as Docker reports it (or an interrupted-swap
// yoho-proxy-old fallback, with FromFallback=true and Running=false).
type liveProxy struct {
	Exists       bool
	FromFallback bool
	ID           string // the full container ID
	Label        string // the yoho.proxy.config label
	Running      bool
	Image        string // as configured, normally a tag
	Kind         Kind   // an absent yoho.proxy.kind label is kamal-proxy
	PubPorts     string // "80/tcp=<hostIP>,443/tcp=<hostIP>,"
	HasPorts     bool   // true when the inspect output included the ports field
	Status       string // Docker State.Status ("running", "exited", "paused", ...)
}

func inspectProxyScript() string {
	fmtStr := `{{with index .Config.Labels "` + configLabel + `"}}{{.}}{{end}}|{{.State.Running}}|{{.Config.Image}}|{{range $k, $v := .HostConfig.PortBindings}}{{if or (eq $k "80/tcp") (eq $k "443/tcp")}}{{range $v}}{{$k}}={{.HostIp}},{{end}}{{end}}{{end}}|{{.State.Status}}|{{with index .Config.Labels "` + kindLabel + `"}}{{.}}{{end}}|{{.Id}}`
	old := ContainerName + "-old"
	return "set -eu\n" +
		"if ! out=$(docker container inspect -f '" + fmtStr + "' " + ContainerName + " 2>&1); then\n" +
		"  case \"$out\" in\n" +
		"    *\"No such container\"*|*\"No such object\"*)\n" +
		"      if ! old_out=$(docker container inspect -f '" + fmtStr + "' " + old + " 2>&1); then\n" +
		"        case \"$old_out\" in *\"No such container\"*|*\"No such object\"*) exit 0 ;; esac\n" +
		"        printf '%s\\n' \"$old_out\" >&2; exit 1\n" +
		"      fi\n" +
		"      printf 'FALLBACK|%s\\n' \"$old_out\"\n" +
		"      exit 0 ;;\n" +
		"    *) printf '%s\\n' \"$out\" >&2; exit 1 ;;\n" +
		"  esac\n" +
		"fi\n" +
		"printf '%s\\n' \"$out\"\n"
}

// readLiveProxy reads yoho-proxy (or a yoho-proxy-old fallback). Distinguishes
// a missing container from Docker daemon/inspection errors.
func readLiveProxy(ctx context.Context, host remote.Host) (liveProxy, error) {
	state, err := host.Output(ctx, remote.Cmd{Script: inspectProxyScript(), ReadOnly: true})
	if err != nil {
		return liveProxy{}, fmt.Errorf("inspect proxy: %w", err)
	}
	trimmed := strings.TrimSpace(state)
	if trimmed == "" {
		return liveProxy{Kind: KindKamal}, nil
	}
	fromFallback := false
	if rest, ok := strings.CutPrefix(trimmed, "FALLBACK|"); ok {
		trimmed = rest
		fromFallback = true
	}
	parts := strings.Split(trimmed, "|")
	field := func(i int) string {
		if i < len(parts) {
			return parts[i]
		}
		return ""
	}
	status := strings.TrimSpace(field(4))
	lbl := field(0)
	if lbl == "<no value>" {
		lbl = ""
	}
	kind := KindKamal
	if k := strings.TrimSpace(field(5)); k != "" && k != "<no value>" {
		kind = Kind(k)
	}
	// A fallback container (yoho-proxy-old) is never reported as running so
	// BootWith/StartIfStopped always enter the locked path and restore its
	// canonical name.
	running := !fromFallback && field(1) == "true" && (status == "" || status == "running")
	return liveProxy{
		Exists:       true,
		FromFallback: fromFallback,
		Label:        lbl,
		Running:      running,
		Image:        field(2),
		PubPorts:     field(3),
		HasPorts:     len(parts) >= 4,
		Status:       status,
		Kind:         kind,
		ID:           strings.TrimSpace(field(6)),
	}, nil
}

// CheckDirectIngress verifies, read-only, that the running yoho-proxy actually
// publishes every HTTP/HTTPS host port and bind address configured by cfg.
// Called before removing a managed Cloudflare Tunnel so switching to direct
// ingress never leaves the App unreachable behind a retained loopback/mismatched
// Proxy.
func CheckDirectIngress(ctx context.Context, host remote.Host, cfg config.ProxyConfig) error {
	return checkDirectIngress(ctx, host, cfg, false)
}

// CheckDirectIngressIfRunning is like CheckDirectIngress for read-only
// planning: when yoho-proxy is missing or stopped (so the runtime plans to
// create or start it before Tunnel reconciliation), it defers to the live
// CheckDirectIngress check right before Tunnel removal.
func CheckDirectIngressIfRunning(ctx context.Context, host remote.Host, cfg config.ProxyConfig) error {
	return checkDirectIngress(ctx, host, cfg, true)
}

func checkDirectIngress(ctx context.Context, host remote.Host, cfg config.ProxyConfig, skipIfNotRunning bool) error {
	wantHTTP := 80
	if cfg.HTTPPort != nil {
		wantHTTP = *cfg.HTTPPort
	}
	wantHTTPS := 443
	if cfg.HTTPSPort != nil {
		wantHTTPS = *cfg.HTTPSPort
	}
	if wantHTTP == 0 && wantHTTPS == 0 {
		return nil
	}
	script := "set -eu\n" +
		"if ! out=$(docker container inspect -f '{{.State.Status}}|{{range $k, $v := .NetworkSettings.Ports}}{{if or (eq $k \"80/tcp\") (eq $k \"443/tcp\")}}{{range $v}}{{$k}}={{.HostIp}}={{.HostPort}},{{end}}{{end}}{{end}}' " + ContainerName + " 2>&1); then\n" +
		"  case \"$out\" in *\"No such container\"*|*\"No such object\"*) exit 0 ;; esac\n" +
		"  printf '%s\\n' \"$out\" >&2; exit 1\n" +
		"fi\n" +
		"printf '%s\\n' \"$out\"\n"
	out, err := host.Output(ctx, remote.Cmd{Script: script, ReadOnly: true})
	if err != nil {
		return fmt.Errorf("inspect %s direct-ingress ports on %s: %w", ContainerName, host.Name(), err)
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		if skipIfNotRunning {
			return nil
		}
		return fmt.Errorf("cannot remove Cloudflare Tunnel on %s: %s is missing; run `yoho proxy boot` or pass --force first", host.Name(), ContainerName)
	}
	status, bindings, _ := strings.Cut(trimmed, "|")
	if status != "running" {
		if skipIfNotRunning && (status == "exited" || status == "created") {
			return nil
		}
		return fmt.Errorf("cannot remove Cloudflare Tunnel on %s: %s is %s; run `yoho proxy boot` first", host.Name(), ContainerName, status)
	}
	// Preserve explicit address family (0.0.0.0 vs ::) when cfg.Bind is set,
	// comparing canonical IPv4/IPv6 addresses rather than raw spellings.
	rawBind := canonicalIP(cfg.Bind)
	matchPort := func(containerPort string, wantHostPort int) bool {
		wantStr := strconv.Itoa(wantHostPort)
		for _, entry := range strings.Split(bindings, ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			cp, rest, ok := strings.Cut(entry, "=")
			if !ok || cp != containerPort {
				continue
			}
			ip, hp, ok := strings.Cut(rest, "=")
			if !ok || hp != wantStr {
				continue
			}
			normIP := canonicalIP(ip)
			if rawBind != "" {
				if normIP == rawBind {
					return true
				}
			} else {
				// Default public binding accepts either effective wildcard IP.
				if normIP == "0.0.0.0" || normIP == "::" {
					return true
				}
			}
		}
		return false
	}
	var missing []string
	if wantHTTP > 0 && !matchPort("80/tcp", wantHTTP) {
		missing = append(missing, fmt.Sprintf("HTTP %d", wantHTTP))
	}
	if wantHTTPS > 0 && !matchPort("443/tcp", wantHTTPS) {
		missing = append(missing, fmt.Sprintf("HTTPS %d", wantHTTPS))
	}
	if len(missing) > 0 {
		bindDesc := "public interfaces"
		if rawBind != "" {
			bindDesc = cfg.Bind
		}
		return fmt.Errorf("cannot remove Cloudflare Tunnel on %s: retained %s does not publish %s on %s; run `yoho proxy boot` or pass --force to reconfigure it first (brief proxy downtime)", host.Name(), ContainerName, strings.Join(missing, " and "), bindDesc)
	}
	return nil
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

// BootPlan describes, read-only, what BootWith would do for cfg under opts.
type BootPlan struct {
	// Need is true when BootWith would create, start, or recreate the Proxy.
	Need bool
	// Create is true when the Proxy container does not exist yet.
	Create bool
	// Recreate is true when BootWith would stop and recreate an existing Proxy
	// (causing brief proxy downtime).
	Recreate bool
	// Reason explains the planned action when Need is true.
	Reason string
	// Drift explains why an existing Proxy differs from cfg when opts.Recreate
	// is false and the container will be kept rather than recreated.
	Drift string
}

// PlanBoot reports, read-only, what BootWith would do for cfg under opts.
func PlanBoot(ctx context.Context, host remote.Host, cfg config.ProxyConfig, opts BootOptions) (BootPlan, error) {
	if err := CheckTimeoutSupport(cfg); err != nil {
		return BootPlan{}, err
	}
	live, err := readLiveProxy(ctx, host)
	label, running, current, pubPorts, hasPorts, status, kind, exists := live.Label, live.Running, live.Image, live.PubPorts, live.HasPorts, live.Status, live.Kind, live.Exists
	if err != nil {
		return BootPlan{}, err
	}
	wantKind := KindOf(cfg)
	if exists && kind != wantKind {
		return BootPlan{}, &ProxyKindDriftError{Server: host.Name(), Live: kind, Want: wantKind}
	}
	var args []string
	if wantKind == KindCaddy {
		args, err = caddyDesiredArgs(ctx, host, cfg, label)
	} else {
		args, err = desiredRunArgs(ctx, host, cfg, label)
	}
	if err != nil {
		return BootPlan{}, err
	}
	wantImg := Image(cfg)
	switch {
	case !exists:
		reason := "proxy container " + ContainerName + " is missing"
		if adv := SecurityAdvisory(wantImg); adv != "" {
			reason += " (SECURITY: " + adv + ")"
		}
		return BootPlan{Need: true, Create: true, Reason: reason}, nil
	case proxyUnhealthy(status):
		if !opts.Recreate {
			return BootPlan{}, fmt.Errorf("proxy container %s is %s; run `yoho proxy boot` to recreate it", ContainerName, status)
		}
		reason := "proxy container is " + status + " (recreated, brief proxy downtime)"
		if adv := SecurityAdvisory(wantImg); adv != "" {
			reason += "; SECURITY: " + adv
		}
		return BootPlan{Need: true, Recreate: true, Reason: reason}, nil
	case label != configHash(args):
		want := wantImg
		if !opts.Recreate {
			if err := portExposureError(host.Name(), cfg, pubPorts, hasPorts, true); err != nil {
				return BootPlan{}, err
			}
			drift := driftNotice(current, want, cfg)
			if !running {
				return BootPlan{Need: true, Reason: "proxy container is stopped (" + drift + ")", Drift: drift}, nil
			}
			return BootPlan{Drift: drift}, nil
		}
		if opts.ExpectedImage != "" && current != opts.ExpectedImage {
			return BootPlan{}, fmt.Errorf("%s runs %s, changed since approved %s; rerun to revalidate", host.Name(), VersionLabel(current), VersionLabel(opts.ExpectedImage))
		}
		if !opts.AllowDowngrade && current != "" && CompareImages(current, want) > 0 {
			return BootPlan{}, fmt.Errorf("%s runs %s, newer than the configured %s; run `yoho upgrade` to update Yoho CLI, or pass --force to downgrade (older versions may not read the newer state file)", host.Name(), VersionLabel(current), VersionLabel(want))
		}
		why := "proxy configuration changed (recreated, brief proxy downtime)"
		if current != "" && current != want {
			kind := "upgrade"
			if CompareImages(current, want) > 0 {
				kind = "downgrade"
			}
			why = kind + " " + VersionLabel(current) + " -> " + VersionLabel(want) + " (recreated, brief proxy downtime; routes are kept)"
		}
		if cfg.Metrics {
			why += "; metrics on 127.0.0.1:" + strconv.Itoa(MetricsPort)
		}
		if adv := SecurityAdvisory(want); adv != "" {
			why += "; SECURITY: " + adv
		}
		return BootPlan{Need: true, Recreate: true, Reason: why}, nil
	case !running:
		if adv := SecurityAdvisory(current); adv != "" {
			return BootPlan{Need: true, Reason: "proxy container is stopped", Drift: "SECURITY: " + adv + " (update proxy.image and run `yoho proxy upgrade`)"}, nil
		}
		return BootPlan{Need: true, Reason: "proxy container is stopped"}, nil
	}
	if adv := SecurityAdvisory(current); adv != "" {
		return BootPlan{Drift: "SECURITY: " + adv + " (update proxy.image and run `yoho proxy upgrade`)"}, nil
	}
	return BootPlan{}, nil
}

// NeedsBoot reports, read-only, whether Boot/Upgrade (recreate allowed) would
// create, recreate or start the Proxy.
func NeedsBoot(ctx context.Context, host remote.Host, cfg config.ProxyConfig) (bool, string, error) {
	bp, err := PlanBoot(ctx, host, cfg, BootOptions{Recreate: true, AllowDowngrade: true})
	return bp.Need, bp.Reason, err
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

// ErrProxyStopped is returned by List when yoho-proxy exists on the Server
// (or as a recoverable yoho-proxy-old fallback) but is not running, so its
// live routes cannot be verified until the operator starts it.
var ErrProxyStopped = errors.New("proxy container " + ContainerName + " is stopped (routes cannot be verified until it is running); run `yoho proxy boot` first")

// PublishedHTTPPort inspects the running yoho-proxy container and returns the
// host port bound to container port 80/tcp (0 when running without a published
// HTTP port, e.g. Tunnel-only). ok is false when yoho-proxy is not running or
// its port bindings could not be read.
func PublishedHTTPPort(ctx context.Context, host remote.Host) (port int, ok bool) {
	out, err := host.Output(ctx, remote.Cmd{Script: "docker container inspect -f '{{.State.Running}}|{{range (index .NetworkSettings.Ports \"80/tcp\")}}{{.HostPort}},{{end}}' " + ContainerName + " 2>/dev/null || true", ReadOnly: true})
	if err != nil {
		return 0, false
	}
	running, ports, found := strings.Cut(strings.TrimSpace(out), "|")
	if !found || running != "true" {
		return 0, false
	}
	first, _, _ := strings.Cut(ports, ",")
	if first == "" {
		return 0, true
	}
	p, err := strconv.Atoi(first)
	if err != nil || p <= 0 {
		return 0, false
	}
	return p, true
}

// List returns the Proxy's routes, sorted by Service. Read-only: it only
// classifies the Caddy generation (classifyCurrent) and never repairs it.
// It reports only routes proved live: the state of the generation the live
// config matches. When that cannot be proved it is an error, never the
// stored routes and never an empty list. Callers that go on to change routes
// call RepairCurrent first. A Server that never ran the Proxy (no container)
// has no routes: nil, nil. When the Proxy exists but is stopped, List returns
// ErrProxyStopped. Any other error means the Proxy could not be queried.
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
