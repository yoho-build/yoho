package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// ErrNoSwitchFence is a resume or abort on a Server that has no fence.
var ErrNoSwitchFence = errors.New("no proxy switch fence")

// SwitchOptions selects one Server's Proxy kind switch.
type SwitchOptions struct {
	Want   Kind
	DryRun bool
	Resume bool
	Abort  bool
	Config config.ProxyConfig
	// Deadline bounds how long the CLI waits. Zero means at least ten minutes.
	Deadline time.Duration
	// VerifyTimeout is how long public probes retry. Zero means Timing.Verify.
	VerifyTimeout time.Duration
	// Timing is every wait of the operation. Nil means DefaultOpTiming.
	Timing *OpTiming
	// SkipNetwork leaves scoped networks unattached (Swarm).
	SkipNetwork bool
	Lookup      func(routeName string) (RouteSpec, error)
	Out         io.Writer
	OnReboot    func(ctx context.Context, hook string) error
}

func switchDir(id string) string { return release.Root + "/proxy/switch/" + id }

// CheckSwitch is the read-only preflight: tools, kind, fence, and Release specs.
// It uploads nothing and repairs nothing: a Caddy generation that needs a
// repair is reported by snap.Repair(); a real Switch repairs it after
// confirmation.
func CheckSwitch(ctx context.Context, host remote.Host, opts SwitchOptions) (switchSnapshot, []RouteSpec, error) {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.Want != KindKamal && opts.Want != KindCaddy {
		return switchSnapshot{}, nil, fmt.Errorf("proxy switch: kind must be kamal-proxy or caddy")
	}
	snap, err := readSwitchSnapshot(ctx, host)
	if err != nil {
		return snap, nil, err
	}
	if snap.fence {
		return snap, nil, fmt.Errorf("%w: a Proxy switch is already in progress on %s; run `yoho proxy switch --resume` or `yoho proxy switch --abort`", ErrProxySwitching, host.Name())
	}
	if !snap.exists {
		return snap, nil, fmt.Errorf("there is no %s on %s to switch", ContainerName, host.Name())
	}
	if snap.kind == opts.Want {
		return snap, nil, fmt.Errorf("the Proxy on %s is already %s", host.Name(), opts.Want)
	}
	if err := requireSwitchTools(ctx, host); err != nil {
		return snap, nil, err
	}
	if err := pullSwitchImage(ctx, host, opts); err != nil {
		return snap, nil, err
	}
	specs := append([]RouteSpec(nil), snap.specs...)
	if opts.Want == KindCaddy {
		if _, err := Render(SettingsFrom(SwitchConfig(opts.Config, opts.Want)), specs); err != nil {
			return snap, nil, err
		}
	}
	if opts.Want == KindKamal {
		if err := loadRetained(ctx, host, Image(SwitchConfig(opts.Config, opts.Want)), &snap, opts.DryRun); err != nil {
			return snap, nil, err
		}
	}
	return snap, specs, nil
}

type switchSnapshot struct {
	kind        Kind
	exists      bool
	fence       bool
	raw         string
	routes      []Route
	specs       []RouteSpec
	releases    string
	liveSHA     string
	stateSHA    string
	retained    []RouteSpec
	retainedSHA string
	// repair is the classifier's decision when the Caddy generation needs a
	// repair before it can be switched; empty when current serves.
	repair string
}

// Repair describes the repair the source Caddy generation needs, or "".
func (s switchSnapshot) Repair() string { return s.repair }

// readSwitchSnapshot reads the source Proxy. Read-only. Without a fence it
// classifies current first (classifyCurrent): when a running Caddy needs a
// repair, the snapshot carries the routes of the generation that serves and
// records the repair, instead of reading an invalid or stale current.
func readSwitchSnapshot(ctx context.Context, host remote.Host) (switchSnapshot, error) {
	var snap switchSnapshot
	if _, err := host.ReadFile(ctx, switchingPath(), false); err == nil {
		snap.fence = true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return snap, err
	}
	if !snap.fence {
		cur, c, err := inspectCurrent(ctx, host)
		if err != nil {
			return snap, err
		}
		if !c.proven() {
			return snap, c.err(host.Name())
		}
		if c.Action != reconcileOk && cur.Status == "running" {
			return snap, needsRepairSnapshot(ctx, host, &snap, c)
		}
	}
	out, err := readShared(ctx, host, readonlyListScript())
	if err != nil {
		return snap, err
	}
	snap.raw = out
	if kind, rest, ok := strings.Cut(out, "\n"); ok && kind == "kind=caddy" && strings.TrimSpace(rest) != "stopped" && !strings.Contains(rest, "\ngen=") {
		state, live, file, err := parseSwitchBlobs(rest)
		if err != nil {
			return snap, err
		}
		if !sameCanonical(live, file) {
			return snap, fmt.Errorf("caddy live config differs from current")
		}
		st, err := decodeState(state)
		if err != nil {
			return snap, err
		}
		sum := sha256.Sum256(live)
		snap.liveSHA = hex.EncodeToString(sum[:])
		stateSum := sha256.Sum256(state)
		snap.stateSHA = hex.EncodeToString(stateSum[:])
		snap.routes = routesFromState(st)
		snap.specs = append([]RouteSpec(nil), st.Routes...)
		snap.kind = KindCaddy
		_, _, _, _, exists, err := inspectProxyImage(ctx, host)
		if err != nil {
			return snap, err
		}
		snap.exists = exists
		return snap, readCurrentReleases(ctx, host, &snap)
	}
	stateRaw, err := parseKamalRead(out)
	if err != nil {
		return snap, err
	}
	specs, serr := ParseKamalState(stateRaw)
	if serr != nil {
		return snap, serr
	}
	snap.routes = routesFromSpecs(specs)
	snap.specs = specs
	snap.stateSHA = KamalStateDigest(stateRaw)
	snap.kind = KindKamal
	if snap.kind == "" {
		snap.kind = KindKamal
	}
	_, _, _, kind, exists, err := inspectProxyImage(ctx, host)
	if err != nil {
		return snap, err
	}
	snap.exists = exists
	if exists {
		snap.kind = kind
	}
	return snap, readCurrentReleases(ctx, host, &snap)
}

// needsRepairSnapshot fills snap from the generation the classifier names as
// serving. It has no digests: a Switch repairs first and reads again.
func needsRepairSnapshot(ctx context.Context, host remote.Host, snap *switchSnapshot, c classification) error {
	st := c.Live
	snap.repair = c.Action.String()
	snap.kind = KindCaddy
	snap.routes = routesFromState(st)
	snap.specs = append([]RouteSpec(nil), st.Routes...)
	_, _, _, _, exists, err := inspectProxyImage(ctx, host)
	if err != nil {
		return err
	}
	snap.exists = exists
	return readCurrentReleases(ctx, host, snap)
}

func readCurrentReleases(ctx context.Context, host remote.Host, snap *switchSnapshot) error {
	out, err := host.Output(ctx, remote.Cmd{Script: "set -eu\nroot=" + remote.Quote(release.Root+"/apps") + "\n[ -d \"$root\" ] || exit 0\nfind \"$root\" -mindepth 2 -maxdepth 2 -type d | sort | while read -r d; do\n  if [ -L \"$d/current\" ]; then printf '%s %s\\n' \"$d/current\" \"$(readlink \"$d/current\")\"; fi\ndone\n"})
	if err != nil {
		return err
	}
	snap.releases = out
	return nil
}

// readonlyListScript reads the routes under the shared proxy lock.
func readonlyListScript() string {
	return "set -eu\n" + readLockScript() + readonlyListBody()
}

// readonlyListBody is the list read itself. The switch bundle's list.sh
// runs it from run.sh, which already holds the exclusive lock: taking the
// shared lock there would wait on its own holder.
func readonlyListBody() string {
	var b strings.Builder
	b.WriteString(containerQuery("c", ContainerName))
	b.WriteString("if [ -z \"$c\" ]; then printf 'null\\n'; exit 0; fi\n")
	b.WriteString("running=$(docker container inspect -f '{{.State.Running}}' " + ContainerName + ")\n")
	b.WriteString("kind=$(docker container inspect -f '{{with index .Config.Labels \"" + kindLabel + "\"}}{{.}}{{end}}' " + ContainerName + ")\n")
	b.WriteString("if [ -z \"$kind\" ]; then kind=kamal-proxy; fi\n")
	b.WriteString("printf 'kind=%s\\n' \"$kind\"\n")
	b.WriteString("if [ \"$running\" != true ]; then printf 'stopped\\n'; exit 0; fi\n")
	b.WriteString("if [ \"$kind\" != caddy ]; then tmp=$(mktemp); rc=0; docker exec " + ContainerName + " sh -c " + remote.Quote("if [ ! -e "+kamalStatePath+" ]; then exit 3; fi; cat "+kamalStatePath) + " > \"$tmp\" || rc=$?; if [ \"$rc\" = 3 ]; then printf 'kamal ABSENT\\n'; rm -f \"$tmp\"; printf '.\\n'; exit 0; fi; if [ \"$rc\" != 0 ]; then echo 'kamal-proxy state unreadable' >&2; rm -f \"$tmp\"; exit 1; fi; n=$(wc -c < \"$tmp\" | tr -d ' '); printf 'kamal %s\\n' \"$n\"; cat \"$tmp\"; printf '\\n'; rm -f \"$tmp\"; printf '.\\n'; exit 0; fi\n")
	b.WriteString("root=" + remote.Quote(caddyRoot()) + "\n")
	// Resolve current once and read the generation by its own path, so a
	// commit that moves current meanwhile cannot mix two generations. The
	// state digest (state.json carries its generation) is the CAS later.
	b.WriteString("base=$(basename \"$(readlink \"$root/current\")\")\n")
	b.WriteString("case \"$base\" in ''|*[!0-9]*) echo 'caddy current is not a generation' >&2; exit 1;; esac\n")
	b.WriteString("cg=\"$root/gen/$base\"\n")
	b.WriteString("if [ ! -r \"$cg/state.json\" ] || [ ! -r \"$cg/caddy.json\" ]; then echo 'caddy state unreadable' >&2; exit 1; fi\n")
	b.WriteString("live=$(mktemp)\n")
	b.WriteString("if ! docker exec " + ContainerName + " curl -fsS localhost:2019/config/ > \"$live\"; then rm -f \"$live\"; echo 'caddy admin unreadable' >&2; exit 1; fi\n")
	b.WriteString("emit() { n=$(wc -c < \"$2\" | tr -d ' '); printf '%s %s\\n' \"$1\" \"$n\"; cat \"$2\"; printf '\\n'; }\n")
	b.WriteString("emit state \"$cg/state.json\"\n")
	b.WriteString("emit live \"$live\"\n")
	b.WriteString("emit file \"$cg/caddy.json\"\n")
	b.WriteString("rm -f \"$live\"\n")
	b.WriteString("printf 'end\\n'\n")
	return b.String()
}

func parseKamalRead(out string) ([]byte, error) {
	if strings.TrimSpace(out) == "null" {
		return []byte("[]"), nil
	}
	_, rest, ok := strings.Cut(out, "\n")
	if !ok {
		return nil, fmt.Errorf("kamal-proxy state: short read")
	}
	if strings.TrimSpace(rest) == "stopped" {
		return nil, fmt.Errorf("list proxy routes: %s is stopped", ContainerName)
	}
	if strings.HasPrefix(strings.TrimSpace(rest), "kamal ABSENT") {
		return []byte("[]"), nil
	}
	blob, _, err := takeBlob(rest, "kamal")
	if err != nil {
		return nil, err
	}
	if blob == nil {
		return nil, fmt.Errorf("kamal-proxy state unreadable")
	}
	return blob, nil
}

// sourceDigestCheck re-reads the source Proxy's own state under the lock and
// compares its sha256 with the digest Go computed over the preflight bytes.
func sourceDigestCheck(kind Kind, sum string) string {
	var b strings.Builder
	b.WriteString("tmp=$(mktemp)\n")
	if kind == KindCaddy {
		b.WriteString("if ! cat " + remote.Quote(caddyRoot()+"/current/state.json") + " > \"$tmp\"; then echo 'caddy state unreadable; switch refused' >&2; rm -f \"$tmp\"; exit 1; fi\n")
	} else {
		b.WriteString("rc=0\n")
		b.WriteString("docker exec " + ContainerName + " sh -c " + remote.Quote("if [ ! -e "+kamalStatePath+" ]; then exit 3; fi; cat "+kamalStatePath) + " > \"$tmp\" || rc=$?\n")
		b.WriteString("if [ \"$rc\" = 3 ]; then printf '[]' > \"$tmp\"; fi # absent\n")
		b.WriteString("if [ \"$rc\" != 0 ] && [ \"$rc\" != 3 ]; then echo 'kamal-proxy state unreadable; switch refused' >&2; rm -f \"$tmp\"; exit 1; fi\n")
	}
	b.WriteString(hashShellScript("\"$tmp\"", "sum"))
	b.WriteString("rm -f \"$tmp\"\n")
	b.WriteString("if [ \"$sum\" != " + remote.Quote(sum) + " ]; then echo 'proxy state changed; switch refused' >&2; exit 1; fi\n")
	return b.String()
}

func retainedImage(image string) string {
	if image == "" {
		image = DefaultImage
	}
	return remote.Quote(image)
}

func retainedTest(image string) string {
	return "docker run --pull=never --rm --entrypoint test -v " + Volume + ":/s:ro " + retainedImage(image) + " -e /s/kamal-proxy.state"
}

func retainedCat(image string) string {
	return "docker run --pull=never --rm --entrypoint cat -v " + Volume + ":/s:ro " + retainedImage(image) + " /s/kamal-proxy.state"
}

func readRetainedKamal(ctx context.Context, host remote.Host, image string) ([]byte, bool, error) {
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString("tmp=$(mktemp)\n")
	b.WriteString("rc=0; " + retainedTest(image) + " || rc=$?\n")
	b.WriteString("if [ \"$rc\" = 1 ]; then rm -f \"$tmp\"; printf 'kamal ABSENT\\n'; exit 0; fi\n")
	b.WriteString("if [ \"$rc\" != 0 ]; then echo 'kamal-proxy state unreadable' >&2; rm -f \"$tmp\"; exit 1; fi\n")
	b.WriteString("if ! " + retainedCat(image) + " > \"$tmp\"; then echo 'kamal-proxy state unreadable' >&2; rm -f \"$tmp\"; exit 1; fi\n")
	b.WriteString("n=$(wc -c < \"$tmp\" | tr -d ' '); printf 'kamal %s\\n' \"$n\"; cat \"$tmp\"; printf '\\n.\\n'; rm -f \"$tmp\"\n")
	out, err := host.Output(ctx, remote.Cmd{Script: b.String()})
	if err != nil {
		return nil, false, err
	}
	if strings.HasPrefix(strings.TrimSpace(out), "kamal ABSENT") {
		return nil, true, nil
	}
	blob, _, err := takeBlob(out, "kamal")
	if err != nil {
		return nil, false, err
	}
	if blob == nil {
		return nil, false, fmt.Errorf("kamal-proxy state unreadable")
	}
	return blob, false, nil
}

func loadRetained(ctx context.Context, host remote.Host, image string, snap *switchSnapshot, dry bool) error {
	exists, err := volumeExists(ctx, host)
	if err != nil {
		return err
	}
	if !exists || dry {
		snap.retainedSHA = retainedDigest(nil, true)
		return nil
	}
	raw, absent, err := readRetainedKamal(ctx, host, image)
	if err != nil {
		return err
	}
	if !absent {
		specs, err := parseRetainedRoutes(raw)
		if err != nil {
			return err
		}
		snap.retained = specs
	}
	snap.retainedSHA = retainedDigest(raw, absent)
	return nil
}

func volumeExists(ctx context.Context, host remote.Host) (bool, error) {
	err := host.Run(ctx, remote.Cmd{Script: "docker volume inspect " + Volume + " >/dev/null 2>&1"})
	if err == nil {
		return true, nil
	}
	var ee *remote.ExitError
	if errors.As(err, &ee) {
		return false, nil
	}
	return false, err
}

func retainedDigest(raw []byte, absent bool) string {
	if absent {
		raw = []byte("[]")
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func retainedDigestCheck(image, sum string) string {
	var b strings.Builder
	b.WriteString("tmp=$(mktemp)\n")
	b.WriteString("rc=0; " + retainedTest(image) + " || rc=$?; if [ \"$rc\" = 1 ]; then printf '[]' > \"$tmp\"; fi # absent\n")
	b.WriteString("if [ \"$rc\" != 0 ] && [ \"$rc\" != 1 ]; then echo 'kamal-proxy state unreadable; switch refused' >&2; rm -f \"$tmp\"; exit 1; fi\n")
	b.WriteString("if [ \"$rc\" = 0 ] && ! " + retainedCat(image) + " > \"$tmp\"; then echo 'kamal-proxy state unreadable; switch refused' >&2; rm -f \"$tmp\"; exit 1; fi\n")
	b.WriteString(hashShellScript("\"$tmp\"", "rsum"))
	b.WriteString("rm -f \"$tmp\"\n")
	b.WriteString("if [ \"$rsum\" != " + remote.Quote(sum) + " ]; then echo 'proxy state changed; switch refused' >&2; exit 1; fi\n")
	return b.String()
}

func routesToRemove(retained, replay []RouteSpec) ([]string, error) {
	next := map[string]RouteSpec{}
	for _, rt := range replay {
		next[rt.Name] = rt
	}
	var names []string
	for _, rt := range retained {
		if err := validateRouteName(rt.Name); err != nil {
			return nil, err
		}
		keep, ok := next[rt.Name]
		if ok && sameStrings(keep.Options.Hosts, rt.Options.Hosts) && sameStrings(normPaths(keep.Options.PathPrefixes), normPaths(rt.Options.PathPrefixes)) {
			continue
		}
		names = append(names, rt.Name)
	}
	slices.Sort(names)
	return names, nil
}

func normPaths(paths []string) []string {
	if len(paths) == 0 {
		return []string{"/"}
	}
	return paths
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	left, right := append([]string(nil), a...), append([]string(nil), b...)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func kamalRemoveScript(container, name string) string {
	return "listed=$(docker exec " + container + " kamal-proxy list --json) || exit 1\n" +
		"if printf '%s\\n' \"$listed\" | grep -F -q " + remote.Quote("\""+name+"\":") + "; then docker exec " + container + " kamal-proxy remove " + remote.Quote(name) + " || exit 1; fi\n"
}
func switchTemp(id string) string { return "yoho-proxy-switch-" + id }

func privateRunArgs(args []string, name string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--publish", "-p":
			i++
			continue
		case "--name":
			out = append(out, "--name", name)
			i++
			continue
		case "--restart":
			out = append(out, "--restart", "no")
			i++
			continue
		default:
			out = append(out, args[i])
		}
	}
	return out
}

func parseSwitchBlobs(rest string) (state, live, file []byte, err error) {
	out := map[string][]byte{}
	body := rest
	for _, name := range []string{"state", "live", "file"} {
		line, next, ok := strings.Cut(body, "\n")
		if !ok {
			return nil, nil, nil, fmt.Errorf("caddy snapshot: missing %s", name)
		}
		var got string
		var n int
		if _, scanErr := fmt.Sscanf(line, "%s %d", &got, &n); scanErr != nil || got != name || n < 0 || n > len(next) {
			return nil, nil, nil, fmt.Errorf("caddy snapshot: bad %s header %q", name, line)
		}
		out[name] = []byte(next[:n])
		body = next[n:]
		body = strings.TrimPrefix(body, "\n")
	}
	return out["state"], out["live"], out["file"], nil
}

func pullSwitchImage(ctx context.Context, host remote.Host, opts SwitchOptions) error {
	cfg := SwitchConfig(opts.Config, opts.Want)
	img := Image(cfg)
	inspect := "docker image inspect " + remote.Quote(img) + " >/dev/null 2>&1"
	if opts.DryRun {
		if err := host.Run(ctx, remote.Cmd{Script: inspect}); err != nil {
			fmt.Fprintf(opts.Out, "[%s] would pull %s\n", host.Name(), img)
		}
		return nil
	}
	if err := host.Run(ctx, remote.Cmd{Script: inspect + " || docker pull -q " + remote.Quote(img) + " >/dev/null"}); err != nil {
		return fmt.Errorf("pull proxy image: %w", err)
	}
	return nil
}

func SwitchConfig(cfg config.ProxyConfig, want Kind) config.ProxyConfig {
	cfg.Kind = string(want)
	if cfg.Image != "" && !ImageMatchesKind(cfg.Image, want) {
		cfg.Image = ""
	}
	return cfg
}

func specsForSnapshot(routes []Route, lookup func(string) (RouteSpec, error)) ([]RouteSpec, error) {
	if lookup == nil {
		return nil, fmt.Errorf("proxy switch: route lookup is required")
	}
	var specs []RouteSpec
	var missing []string
	for _, rt := range routes {
		spec, err := lookup(rt.Service)
		if err != nil {
			missing = append(missing, rt.Service+": "+err.Error())
			continue
		}
		spec.Name = rt.Service
		if len(spec.Targets) == 0 {
			spec.Targets = splitTargetList(rt.Target)
		}
		specs = append(specs, spec)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("cannot switch yet; run `yoho deploy` once for each of these with this Yoho version, then switch again:\n%s", strings.Join(missing, "\n"))
	}
	return specs, nil
}

func requireSwitchTools(ctx context.Context, host remote.Host) error {
	out, err := host.Output(ctx, remote.Cmd{Script: "set -eu\ncommand -v flock >/dev/null || { echo 'flock is required'; exit 1; }\ncommand -v setsid >/dev/null || { echo 'setsid is required'; exit 1; }\nprintf 'ok\\n'\n"})
	if err != nil {
		return fmt.Errorf("proxy switch on %s needs flock and setsid: %w", host.Name(), err)
	}
	if !strings.Contains(out, "ok") {
		return fmt.Errorf("proxy switch on %s needs flock and setsid", host.Name())
	}
	return nil
}

func probeList(cfg config.ProxyConfig, specs []RouteSpec) string {
	routes := routesFromSpecs(specs)
	httpPort, httpsPort := 80, 443
	if cfg.HTTPPort != nil {
		httpPort = *cfg.HTTPPort
	}
	if cfg.HTTPSPort != nil {
		httpsPort = *cfg.HTTPSPort
	}
	raw := strings.Trim(probeBind(cfg.Bind), "[]")
	bind := raw
	if strings.Contains(raw, ":") {
		bind = "[" + raw + "]"
	}
	byName := map[string]RouteSpec{}
	for _, sp := range specs {
		byName[sp.Name] = sp
	}
	caddy := KindOf(cfg) == KindCaddy
	var b strings.Builder
	row := 0
	for _, rt := range routes {
		sp := byName[rt.Service]
		if caddy {
			path := sp.Options.HealthPath
			if path == "" {
				path = "/up"
			}
			if !strings.HasPrefix(path, "/") {
				path = "/" + path
			}
			sec := curlSeconds(sp.Options.HealthTimeout)
			for _, target := range sp.Targets {
				row++
				fmt.Fprintf(&b, "r%d %s http://%s%s - 0 - health %s\n", row, rt.Service, healthAddr(target, sp.Options.HealthPort), path, sec)
			}
		}
		if !publicProbe(sp) || switchProbePath(sp) == "" {
			continue
		}
		sec := curlSeconds(sp.Options.HealthTimeout)
		path := switchProbePath(sp)
		for _, host := range concreteHosts(sp.Options.Hosts) {
			row++
			id := fmt.Sprintf("r%d", row)
			if rt.TLS && httpsPort == 0 || !rt.TLS && httpPort == 0 {
				if !caddy {
					fmt.Fprintf(&b, "%s %s - - 0 - list -\n", id, rt.Service)
					continue
				}
				if rt.TLS {
					fmt.Fprintf(&b, "%s %s https://%s%s %s 1 %s exec %s\n", id, rt.Service, host, path, host, host+":443:127.0.0.1", sec)
				} else {
					fmt.Fprintf(&b, "%s %s http://127.0.0.1:80%s %s 0 - exec %s\n", id, rt.Service, path, host, sec)
				}
				continue
			}
			tls := 0
			resolve := "-"
			url := "http://" + bind + ":" + strconv.Itoa(httpPort) + path
			if rt.TLS {
				tls = 1
				if httpsPort == 443 {
					url = "https://" + host + path
				} else {
					url = "https://" + host + ":" + strconv.Itoa(httpsPort) + path
				}
				resolve = host + ":" + strconv.Itoa(httpsPort) + ":" + bind
			}
			fmt.Fprintf(&b, "%s %s %s %s %d %s host %s\n", id, rt.Service, url, host, tls, resolve, sec)
			if rt.TLS && httpPort != 0 && httpsPort != 0 {
				row++
				httpURL := "http://" + bind + ":" + strconv.Itoa(httpPort) + path
				fmt.Fprintf(&b, "r%d %s %s %s 0 %d redir %s\n", row, rt.Service, httpURL, host, httpsPort, sec)
			}
		}
	}
	return b.String()
}

func switchProbePath(sp RouteSpec) string {
	prefix := "/"
	if len(sp.Options.PathPrefixes) > 0 && sp.Options.PathPrefixes[0] != "" {
		prefix = sp.Options.PathPrefixes[0]
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	health := "/up"
	if sp.Options.HealthPath != "" {
		health = sp.Options.HealthPath
		if !strings.HasPrefix(health, "/") {
			health = "/" + health
		}
	}
	if prefix != "/" {
		if sp.Options.StripPathPrefix == nil || *sp.Options.StripPathPrefix {
			return strings.TrimRight(prefix, "/") + health
		}
		if health == prefix || strings.HasPrefix(health, strings.TrimRight(prefix, "/")+"/") {
			return health
		}
		return ""
	}
	return health
}

func routesFromSpecs(specs []RouteSpec) []Route {
	tls := effectiveTLS(specs)
	out := make([]Route, 0, len(specs))
	for _, sp := range specs {
		out = append(out, RouteFromSpec(sp, tls[sp.Name]))
	}
	return out
}

func switchDeadline(routes int, override, verify time.Duration) time.Duration {
	if verify <= 0 {
		verify = 120 * time.Second
	}
	if override > 0 {
		return override
	}
	d := 2*time.Minute + time.Duration(routes)*30*time.Second + time.Duration(routes)*20*time.Second + verify
	if d < 10*time.Minute {
		return 10 * time.Minute
	}
	return d
}

func fenceSwitchID(ctx context.Context, host remote.Host) (string, error) {
	body, err := host.ReadFile(ctx, switchingPath(), false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return fenceField(string(body), "id"), nil
}

// probeScript retries each probe for seconds, sleep seconds apart.
func probeScript(seconds, sleep int) string {
	return "set -eu\n" +
		"out=$1\n" +
		"end=$(( $(date +%s) + " + strconv.Itoa(seconds) + " ))\n" +
		": > \"$out\"\n" +
		"mode=${2:-all}\n" +
		"while read -r id name url host tls resolve via sec; do\n" +
		"  [ -n \"$id\" ] || continue\n" +
		"  if [ \"$mode\" = public ] && [ \"$via\" != host ]; then continue; fi\n" +
		"  if [ \"$via\" = list ]; then continue; fi\n" +
		"  [ -n \"$sec\" ] && [ \"$sec\" != - ] || sec=5\n" +
		"  if [ \"$via\" = health ]; then\n" +
		"    while :; do\n" +
		"      code=$(docker exec " + ContainerName + " curl -s -o /dev/null -m \"$sec\" -w '%{http_code}' \"$url\" 2>/dev/null || true)\n" +
		"      case \"$code\" in 2*) break;; esac\n" +
		"      [ \"$(date +%s)\" -ge \"$end\" ] && echo \"health $name failed\" >&2 && exit 1\n" +
		"      sleep " + strconv.Itoa(sleep) + "\n" +
		"    done\n" +
		"    continue\n" +
		"  fi\n" +
		"  if [ \"$via\" = redir ]; then\n" +
		"    code=000\n" +
		"    while :; do\n" +
		"      hdr=$(curl -s -D - -o /dev/null -m \"$sec\" -H \"Host: $host\" \"$url\" 2>/dev/null || true)\n" +
		"      loc=$(printf '%s\\n' \"$hdr\" | tr -d '\\r' | awk 'tolower(substr($1,1,9))==\"location:\" {print $2; exit}')\n" +
		"      want=\"https://$host\"\n" +
		"      if [ \"$resolve\" != 443 ]; then want=\"$want:$resolve\"; fi\n" +
		"      case \"$loc\" in \"$want\"|\"$want\"/*) code=200; break;; esac\n" +
		"      [ \"$(date +%s)\" -ge \"$end\" ] && break\n" +
		"      sleep " + strconv.Itoa(sleep) + "\n" +
		"    done\n" +
		"    printf '%s %s\\n' \"$id\" \"$code\" >> \"$out\"\n" +
		"    continue\n" +
		"  fi\n" +
		"  code=000\n" +
		"  while :; do\n" +
		"    if [ \"$via\" = exec ]; then\n" +
		"      if [ \"$tls\" = 1 ]; then code=$(docker exec " + ContainerName + " curl -k -s -o /dev/null -m \"$sec\" -w '%{http_code}' --resolve \"$resolve\" \"$url\" 2>/dev/null || true)\n" +
		"      else code=$(docker exec " + ContainerName + " curl -s -o /dev/null -m \"$sec\" -w '%{http_code}' -H \"Host: $host\" \"$url\" 2>/dev/null || true); fi\n" +
		"    elif [ \"$tls\" = 1 ]; then\n" +
		"      code=$(curl -k -s -o /dev/null -m \"$sec\" -w '%{http_code}' --resolve \"$resolve\" \"$url\" 2>/dev/null || true)\n" +
		"    else\n" +
		"      code=$(curl -s -o /dev/null -m \"$sec\" -w '%{http_code}' -H \"Host: $host\" \"$url\" 2>/dev/null || true)\n" +
		"    fi\n" +
		"    [ -n \"$code\" ] || code=000\n" +
		"    case \"$code\" in 2*) break;; 3*) [ \"$tls\" != 1 ] && break;; esac\n" +
		"    [ \"$(date +%s)\" -ge \"$end\" ] && break\n" +
		"    sleep " + strconv.Itoa(sleep) + "\n" +
		"  done\n" +
		"  printf '%s %s\\n' \"$id\" \"$code\" >> \"$out\"\n" +
		"done < \"$(dirname \"$out\")/probes\"\n"
}

func compareScript() string {
	return "set -eu\n" +
		"before=$1; after=$2; probes=$3\n" +
		"bad=0\n" +
		"while read -r id name url host tls resolve via sec; do\n" +
		"  [ -n \"$id\" ] || continue\n" +
		"  if [ \"$via\" = list ] || [ \"$via\" = health ]; then continue; fi\n" +
		"  a=$(awk -v n=\"$id\" '$1==n {print $2; exit}' \"$after\")\n" +
		"  b=$(awk -v n=\"$id\" '$1==n {print $2; exit}' \"$before\")\n" +
		"  [ -n \"$a\" ] || a=0\n" +
		"  case \"$a\" in ''|*[!0-9]*) a=0;; esac\n" +
		"  ok=0\n" +
		"  if [ \"$a\" -ge 200 ] && [ \"$a\" -lt 300 ]; then ok=1; fi\n" +
		"  if [ \"$tls\" != 1 ] && [ \"$a\" -ge 300 ] && [ \"$a\" -lt 400 ]; then ok=1; fi\n" +
		"  if [ \"$ok\" != 1 ]; then echo \"route $name answered HTTP ${b:-0} before, HTTP $a now\"; bad=1; fi\n" +
		"done < \"$probes\"\n" +
		"exit \"$bad\"\n"
}

func publicProbe(sp RouteSpec) bool {
	if sp.Options.HealthPort > 0 || sp.Options.TLSOnDemandURL != "" {
		return false
	}
	return len(concreteHosts(sp.Options.Hosts)) > 0
}

func concreteHosts(flags []string) []string {
	hosts, err := splitHosts(flags)
	if err != nil {
		return nil
	}
	var out []string
	for _, h := range hosts {
		if h == "" || h == "*" || strings.HasPrefix(h, "*.") {
			continue
		}
		out = append(out, h)
	}
	return out
}

// Switch runs one Server's kind switch, or recovers one.
//
// A fresh switch is one journaled operation (journal.go): a detached run.sh on
// the Server that holds proxy.flock for the whole run and owns the fence.
// Dry-run only inspects. --resume rolls forward only when the journal shows
// a verified replacement; otherwise it rolls back like --abort.
func Switch(ctx context.Context, host remote.Host, opts SwitchOptions) error {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.Resume || opts.Abort {
		return recoverSwitch(ctx, host, opts)
	}
	if !opts.DryRun {
		// Confirmed: repair the source generation (under the lock, re-checked
		// there), then preflight again from the repaired state.
		if _, err := repairCurrent(ctx, host, "", timingOr(opts.Timing)); err != nil {
			return err
		}
	}
	snap, specs, err := CheckSwitch(ctx, host, opts)
	if err != nil {
		return err
	}
	fmt.Fprintf(opts.Out, "[%s] switch %s -> %s, %d route(s)\n", host.Name(), snap.kind, opts.Want, len(specs))
	if opts.DryRun {
		if r := snap.Repair(); r != "" {
			fmt.Fprintf(opts.Out, "[%s] the Caddy generation needs a repair (%s); a real switch repairs it first\n", host.Name(), r)
		}
		fmt.Fprintf(opts.Out, "[%s] dry-run; nothing uploaded\n", host.Name())
		return nil
	}
	if r := snap.Repair(); r != "" {
		return fmt.Errorf("%w: the Caddy generation on %s still needs a repair (%s) after repairing it", ErrProxyBusy, host.Name(), r)
	}
	if opts.OnReboot != nil {
		if err := opts.OnReboot(ctx, "pre-proxy-reboot"); err != nil {
			return err
		}
	}
	cfg := SwitchConfig(opts.Config, opts.Want)
	id, err := randHex(6)
	if err != nil {
		return err
	}
	timing := timingOr(opts.Timing)
	if opts.VerifyTimeout > 0 {
		timing.Verify = opts.VerifyTimeout
	}
	bundle, err := buildSwitchBundle(ctx, host, id, snap, specs, cfg, opts.SkipNetwork, timing)
	if err != nil {
		return err
	}
	dir := switchDir(id)
	if err := uploadOp(ctx, host, dir, bundle); err != nil {
		return err
	}
	if err := launchOp(ctx, host, dir); err != nil {
		return err
	}
	st, err := pollOp(ctx, host, dir, opts.Out, switchDeadline(len(specs), opts.Deadline, timing.Verify), timing.Poll)
	if err != nil {
		return err
	}
	if err := opFinished(ctx, host, id, st); err != nil {
		return fmt.Errorf("proxy switch on %s is not finished: %w; journal %s and log %s; run `yoho proxy switch --resume`", host.Name(), err, dir+"/journal", dir+"/log")
	}
	if st.Result != resultDone {
		if st.note("fence-held") {
			return fmt.Errorf("%w: another Proxy operation took the fence on %s", ErrProxySwitching, host.Name())
		}
		return fmt.Errorf("proxy switch on %s ended %s; journal %s and log %s; %s", host.Name(), st.Result, dir+"/journal", dir+"/log", recoveryHint(st.Result))
	}
	if opts.OnReboot != nil {
		if err := opts.OnReboot(ctx, "post-proxy-reboot"); err != nil {
			return err
		}
	}
	return nil
}

func recoveryHint(result string) string {
	if result == resultNeedsHuman {
		return "the fence stays; fix the reported problem, then run `yoho proxy switch --abort`"
	}
	return "the Proxy it started from is serving"
}

// recoverSwitch settles the operation that holds the fence: a crashed switch
// or a crashed Caddy boot.
func recoverSwitch(ctx context.Context, host remote.Host, opts SwitchOptions) error {
	if err := requireSwitchTools(ctx, host); err != nil {
		return err
	}
	id, err := fenceSwitchID(ctx, host)
	if err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("%w on %s", ErrNoSwitchFence, host.Name())
	}
	dir, err := opDirFor(id)
	if err != nil {
		return err
	}
	mode := "resume"
	if opts.Abort {
		mode = "abort"
	}
	runErr := settleOp(ctx, host, id, dir, mode)
	st, serr := readOpStatus(ctx, host, dir)
	if serr != nil {
		return serr
	}
	fmt.Fprintf(opts.Out, "[%s] proxy operation %s: %s\n", host.Name(), id, st.Result)
	if runErr != nil {
		return fmt.Errorf("%w; journal %s; the fence stays", runErr, dir+"/journal")
	}
	switch st.Result {
	case resultDone, resultRolledBack, resultRefused:
		return nil
	}
	return fmt.Errorf("proxy operation on %s recovery ended %q; journal %s", host.Name(), st.Result, dir+"/journal")
}

// caddyGens reads the Caddy generation directory: the generation current
// names ("none" when absent) and the highest generation number present.
func caddyGens(ctx context.Context, host remote.Host) (string, int, error) {
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString("root=" + remote.Quote(caddyRoot()) + "\n")
	b.WriteString("if [ -L \"$root/current\" ]; then t=$(readlink \"$root/current\"); b=$(basename \"$t\"); printf 'current=%s\\n' \"$b\"; elif [ -e \"$root/current\" ]; then echo 'caddy current is not a symlink' >&2; exit 1; else printf 'current=none\\n'; fi\n")
	b.WriteString("max=0\n")
	b.WriteString("if [ -d \"$root/gen\" ]; then for d in \"$root\"/gen/[0-9]*; do [ -d \"$d\" ] || continue; n=$(basename \"$d\"); n=$(printf '%s' \"$n\" | sed 's/^0*//'); [ -n \"$n\" ] || n=0; if [ \"$n\" -gt \"$max\" ]; then max=$n; fi; done; fi\n")
	b.WriteString("if [ -f \"$root/gen/.next\" ]; then hw=$(cat \"$root/gen/.next\"); if [ $((hw - 1)) -gt \"$max\" ]; then max=$((hw - 1)); fi; fi\n")
	b.WriteString("printf 'max=%s\\n' \"$max\"\n")
	out, err := host.Output(ctx, remote.Cmd{Script: b.String()})
	if err != nil {
		return "", 0, fmt.Errorf("read caddy generations: %w", err)
	}
	cur, maxN := "", -1
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "current="); ok {
			cur = v
		}
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "max="); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				return "", 0, fmt.Errorf("read caddy generations: %q", line)
			}
			maxN = n
		}
	}
	if cur == "" || maxN < 0 {
		return "", 0, fmt.Errorf("read caddy generations: %q", out)
	}
	return cur, maxN, nil
}

// buildSwitchBundle precomputes every file of the switch operation.
func buildSwitchBundle(ctx context.Context, host remote.Host, id string, snap switchSnapshot, specs []RouteSpec, cfg config.ProxyConfig, skip bool, timing OpTiming) (map[string][]byte, error) {
	to := KindOf(cfg)
	var args []string
	var err error
	if to == KindCaddy {
		args, err = caddyDesiredArgs(ctx, host, cfg, "")
	} else {
		args, err = desiredRunArgs(ctx, host, cfg, "")
	}
	if err != nil {
		return nil, err
	}
	dir := switchDir(id)
	files := map[string][]byte{
		"probes":     []byte(probeList(cfg, specs)),
		"list.sh":    []byte("set -eu\n" + readonlyListBody()),
		"probe.sh":   []byte(probeScript(int(timing.Verify.Seconds()), timing.ProbeSleep)),
		"compare.sh": []byte(compareScript()),
		"snapshot":   []byte(snap.raw),
	}
	names := make([]string, 0, len(specs))
	for _, sp := range specs {
		names = append(names, sp.Name)
	}
	slices.Sort(names)
	expect := []byte{}
	if len(names) > 0 {
		expect = []byte(strings.Join(names, "\n") + "\n")
	}
	files["expect"] = expect

	check := switchCheck{from: snap.kind, stateSHA: snap.stateSHA, liveSHA: snap.liveSHA, image: Image(cfg)}
	op := journalOp{ID: id, Dir: dir, Kind: to, Live: snap.kind, Op: "switch", Timing: timing}
	run := "docker run -d --pull=never --label " + remote.Quote(configLabel+"="+configHash(args)) + " --label " + remote.Quote("yoho.proxy.switch="+id)
	if to == KindCaddy {
		settings := SettingsFrom(cfg)
		rendered, err := Render(settings, specs)
		if err != nil {
			return nil, err
		}
		marker, err := CaddyMarker(rendered)
		if err != nil {
			return nil, err
		}
		cur, maxN, err := caddyGens(ctx, host)
		if err != nil {
			return nil, err
		}
		gen := genName(maxN + 1)
		raw, err := jsonMarshal(caddyState{Generation: maxN + 1, Settings: settings, Routes: specs})
		if err != nil {
			return nil, err
		}
		files["gen/caddy.json"] = rendered
		files["gen/state.json"] = raw
		check.caddyCurrent = cur
		inst := genInstall{Prev: cur, Gen: gen, StateSHA: sha256Hex(raw)}
		op.OldReady = kamalReadyCond(ContainerName)
		op.NewReady = caddyReadyCond(ContainerName, marker)
		op.Steps = []opStep{
			op.fenceStep(),
			check.step(),
			baselineStep(),
			inst.step(),
			stopOldStep(),
			renameOldStep(),
			runNewStep(run + " --label " + remote.Quote(kindLabel+"=caddy") + " " + remote.QuoteArgs(args...)),
			networksStep("networks", ContainerName, skip),
			{Name: "ready", Run: timing.waitReady(caddyReadyCond(ContainerName, marker), "the new Caddy")},
			{Name: "verify", Run: "sh \"$dir/probe.sh\" \"$dir/after\" all\n" +
				"docker exec " + ContainerName + " curl -fsS " + remote.Quote("localhost:2019/id/"+marker) + " >/dev/null\n" +
				"sh \"$dir/compare.sh\" \"$dir/baseline\" \"$dir/after\" \"$dir/probes\"\n" +
				replacementRunning()},
			finalizeStep(),
		}
	} else {
		if snap.retainedSHA == "" {
			if err := loadRetained(ctx, host, Image(cfg), &snap, false); err != nil {
				return nil, err
			}
		}
		remove, rerr := routesToRemove(snap.retained, specs)
		if rerr != nil {
			return nil, rerr
		}
		temp := switchTemp(id)
		var replay strings.Builder
		replay.WriteString("set -eu\n")
		for _, name := range remove {
			replay.WriteString(kamalRemoveScript(temp, name))
		}
		for _, sp := range specs {
			replay.WriteString(remote.QuoteArgs(DeployArgsOn(temp, sp.Name, strings.Join(sp.Targets, ","), optionsFromSpec(sp.Options))...) + "\n")
		}
		files["replay.sh"] = []byte(replay.String())
		check.retainedSHA = snap.retainedSHA
		check.temp = temp
		op.Temp = temp
		oldMarker := ""
		if _, live, file, perr := parseSwitchBlobs(caddyBlobs(snap.raw)); perr == nil && sameCanonical(live, file) {
			if m, merr := CaddyMarker(file); merr == nil {
				oldMarker = m
			}
		}
		op.OldReady = caddyReadyCond(ContainerName, oldMarker)
		op.NewReady = kamalReadyCond(ContainerName)
		op.Steps = []opStep{
			op.fenceStep(),
			check.step(),
			baselineStep(),
			{Name: "temp_run", Run: run + " " + remote.QuoteArgs(privateRunArgs(args, temp)...) + " >/dev/null\n"},
			networksStep("temp_networks", temp, skip),
			{Name: "temp_ready", Run: timing.waitReady(kamalReadyCond(temp), "the private kamal-proxy")},
			{Name: "replay", Run: "docker exec " + temp + " kamal-proxy list --json >/dev/null\nsh \"$dir/replay.sh\"\n"},
			{Name: "temp_rm", Run: "t=$(q_cid " + temp + ")\nif [ -n \"$t\" ]; then docker rm -f \"$t\" >/dev/null; fi\n"},
			stopOldStep(),
			renameOldStep(),
			runNewStep(run + " " + remote.QuoteArgs(args...)),
			networksStep("networks", ContainerName, skip),
			{Name: "ready", Run: timing.waitReady(kamalReadyCond(ContainerName), "the new kamal-proxy")},
			{Name: "verify", Run: kamalStateMatches() +
				"sh \"$dir/probe.sh\" \"$dir/after\" all\n" +
				"sh \"$dir/compare.sh\" \"$dir/baseline\" \"$dir/after\" \"$dir/probes\"\n" +
				replacementRunning()},
			finalizeStep(),
		}
	}
	for name, body := range op.files() {
		files[name] = body
	}
	return files, nil
}

// caddyBlobs strips the kind header from a Caddy list.sh snapshot.
func caddyBlobs(raw string) string {
	_, rest, _ := strings.Cut(raw, "\n")
	return rest
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// switchCheck is the switch's locked recheck of everything preflight read.
type switchCheck struct {
	from         Kind
	stateSHA     string
	liveSHA      string
	retainedSHA  string
	image        string
	temp         string
	caddyCurrent string // the caddy generation current names, for a switch to caddy
}

func (c switchCheck) step() opStep {
	var b strings.Builder
	b.WriteString("if ! snap=$(sh \"$dir/list.sh\"); then echo 'could not read the live Proxy; switch refused' >&2; exit 1; fi\n")
	b.WriteString("printf '%s' \"$snap\" > \"$dir/now\"\n")
	b.WriteString("if ! cmp -s \"$dir/now\" \"$dir/snapshot\"; then echo 'the live Proxy changed since preflight; switch refused' >&2; exit 1; fi\n")
	b.WriteString(sourceDigestCheck(c.from, c.stateSHA))
	if c.retainedSHA != "" {
		b.WriteString(retainedDigestCheck(c.image, c.retainedSHA))
	}
	if c.liveSHA != "" {
		b.WriteString("tmp=$(mktemp)\n")
		b.WriteString("if ! docker exec " + ContainerName + " curl -fsS localhost:2019/config/ > \"$tmp\"; then rm -f \"$tmp\"; echo 'caddy admin unreadable; switch refused' >&2; exit 1; fi\n")
		b.WriteString(hashShellScript("\"$tmp\"", "got"))
		b.WriteString("rm -f \"$tmp\"\n")
		b.WriteString("if [ \"$got\" != " + remote.Quote(c.liveSHA) + " ]; then echo 'caddy live config changed; switch refused' >&2; exit 1; fi\n")
	}
	b.WriteString("if ! docker image inspect " + remote.Quote(c.image) + " >/dev/null 2>&1; then docker pull -q " + remote.Quote(c.image) + " >/dev/null; fi\n")
	b.WriteString("old=$(q_cid " + ContainerName + ")\n")
	b.WriteString("if [ -z \"$old\" ]; then echo 'yoho-proxy is gone; switch refused' >&2; exit 1; fi\n")
	b.WriteString("oldrun=$(q_running \"$old\")\n")
	b.WriteString("if [ \"$oldrun\" != true ]; then echo 'yoho-proxy is not running; switch refused' >&2; exit 1; fi\n")
	b.WriteString("o=$(q_cid " + ContainerName + "-old)\n")
	b.WriteString("if [ -n \"$o\" ]; then echo 'a leftover yoho-proxy-old exists; run `yoho proxy boot` or remove it, then switch again' >&2; exit 1; fi\n")
	if c.temp != "" {
		b.WriteString("t=$(q_cid " + c.temp + ")\n")
		b.WriteString("if [ -n \"$t\" ]; then echo " + remote.Quote(c.temp+" already exists; switch refused") + " >&2; exit 1; fi\n")
	}
	if c.caddyCurrent != "" {
		b.WriteString("cur=$(q_current)\n")
		b.WriteString("if [ \"$cur\" != " + remote.Quote(c.caddyCurrent) + " ]; then echo 'caddy generations changed; switch refused' >&2; exit 1; fi\n")
	}
	return opStep{Name: "check", Run: b.String(), Done: "\"old=$old oldrun=$oldrun\""}
}

func baselineStep() opStep {
	return opStep{Name: "baseline", Run: "sh \"$dir/probe.sh\" \"$dir/baseline\" public\n"}
}

// replacementRunning fails unless yoho-proxy is still the container run_new started.
func replacementRunning() string {
	return "c=$(q_cid " + ContainerName + ")\n" +
		"if [ \"$c\" != \"$new\" ]; then echo 'yoho-proxy is no longer the replacement' >&2; exit 1; fi\n" +
		"r=$(q_running \"$new\")\n" +
		"if [ \"$r\" != true ]; then echo 'the replacement Proxy exited' >&2; exit 1; fi\n"
}

// finalizeStep removes the recorded Proxy by ID, then proves the replacement
// is still running.
func finalizeStep() opStep {
	return opStep{Name: "finalize", Begin: "\"old=$old\"",
		Run: "n=$(q_name \"$old\")\n" +
			"if [ -n \"$n\" ]; then docker rm -f \"$old\" >/dev/null; fi\n" +
			replacementRunning()}
}

// kamalStateMatches checks that the public kamal-proxy's own state file
// lists exactly the replayed route names.
func kamalStateMatches() string {
	var b strings.Builder
	b.WriteString("rc=0\n")
	b.WriteString("tmp=$(mktemp)\n")
	b.WriteString("docker exec " + ContainerName + " sh -c " + remote.Quote("if [ ! -e "+kamalStatePath+" ]; then exit 3; fi; cat "+kamalStatePath) + " > \"$tmp\" || rc=$?\n")
	b.WriteString("if [ \"$rc\" != 0 ] && [ \"$rc\" != 3 ]; then rm -f \"$tmp\"; echo 'kamal-proxy state unreadable' >&2; exit 1; fi\n")
	b.WriteString("if [ \"$rc\" = 3 ] && [ -s \"$dir/expect\" ]; then rm -f \"$tmp\"; echo 'kamal-proxy state absent' >&2; exit 1; fi\n")
	b.WriteString("got=$(grep -o '\"name\":\"' \"$tmp\" | wc -l | tr -d ' ')\n")
	b.WriteString("want=0\n")
	b.WriteString("if [ -s \"$dir/expect\" ]; then want=$(grep -c . \"$dir/expect\"); fi\n")
	b.WriteString("if [ \"$got\" != \"$want\" ]; then rm -f \"$tmp\"; echo \"route set mismatch: got $got want $want\" >&2; exit 1; fi\n")
	b.WriteString("while read -r name; do\n")
	b.WriteString("  [ -n \"$name\" ] || continue\n")
	b.WriteString("  if ! grep -Fq \"\\\"name\\\":\\\"$name\\\"\" \"$tmp\"; then rm -f \"$tmp\"; echo \"missing $name\" >&2; exit 1; fi\n")
	b.WriteString("done < \"$dir/expect\"\n")
	b.WriteString("rm -f \"$tmp\"\n")
	return b.String()
}
