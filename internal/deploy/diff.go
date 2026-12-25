package deploy

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

var _ plan.Planner = Compose{}

// planGenDir stands in for the secrets generation directory while planning;
// the real one is only known at deploy time. Old compose files are rewritten
// to the same placeholder before comparing.
const planGenDir = "/__yoho_secrets_generation__"

// planKey is the fingerprint key when the Server has no hmac.key yet (first
// deploy): every fingerprint differs from what is deployed, which is correct.
var planKey = []byte("yoho-plan-placeholder-key-000000")

// container is the part of `docker inspect` that Diff needs.
type container struct {
	Name  string `json:"Name"`
	State struct {
		Running  bool   `json:"Running"`
		Status   string `json:"Status"`
		ExitCode int    `json:"ExitCode"`
	} `json:"State"`
	HostConfig struct {
		RestartPolicy struct {
			Name string `json:"Name"`
		} `json:"RestartPolicy"`
	} `json:"HostConfig"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

func (c container) service() string { return c.Config.Labels["com.docker.compose.service"] }

// projectContainers lists the compose project's containers (one-off release
// command containers excluded). Read-only.
func projectContainers(ctx context.Context, h remote.Host, project string) ([]container, error) {
	out, err := h.Output(ctx, remote.Cmd{Script: "ids=$(docker ps -aq --filter " + remote.Quote("label=com.docker.compose.project="+project) + ")\n" +
		`[ -z "$ids" ] || docker inspect $ids`})
	if err != nil {
		return nil, fmt.Errorf("list project containers: %w", err)
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return nil, nil
	}
	var all []container
	if err := json.Unmarshal([]byte(out), &all); err != nil {
		return nil, fmt.Errorf("parse docker inspect: %w", err)
	}
	var cs []container
	for _, c := range all {
		if strings.EqualFold(c.Config.Labels["com.docker.compose.oneoff"], "true") {
			continue
		}
		cs = append(cs, c)
	}
	return cs, nil
}

// oneShotExit reports whether every container is an exited one-shot (restart
// policy "no", the compose default) and returns the first non-zero exit code,
// or 0 when all exited cleanly. Such Services (init, sync jobs) are done, not
// down. Callers have already matched image and config to the current Release.
func oneShotExit(cs []container) (int, bool) {
	code := 0
	for _, ct := range cs {
		if p := ct.HostConfig.RestartPolicy.Name; p != "" && p != "no" {
			return 0, false
		}
		if ct.State.Running || !strings.EqualFold(ct.State.Status, "exited") {
			return 0, false
		}
		if code == 0 {
			code = ct.State.ExitCode
		}
	}
	return code, len(cs) > 0
}

// currentRelease loads the compiled state of the Release `current` points at.
type currentState struct {
	rel      *release.Release
	services map[string]map[string]any // normalized service entries
	plans    map[string]servicePlan
}

func loadCurrent(ctx context.Context, h remote.Host, app, dest string) (*currentState, error) {
	dir := release.AppDir(app, dest)
	link, err := h.Output(ctx, remote.Cmd{Script: "readlink " + remote.Quote(path.Join(dir, "current")) + " 2>/dev/null || true"})
	if err != nil || strings.TrimSpace(link) == "" {
		return nil, nil
	}
	relDir := path.Join(dir, "releases", path.Base(strings.TrimSpace(link)))
	rel, err := readRelease(ctx, h, path.Join(relDir, "release.json"))
	if err != nil {
		return nil, nil
	}
	raw, err := h.ReadFile(ctx, path.Join(relDir, "compose.yaml"), false)
	if err != nil {
		return nil, nil
	}
	if rel.SecretsGeneration != "" {
		raw = bytes.ReplaceAll(raw, []byte(release.SecretsDir(app, dest, rel.SecretsGeneration)), []byte(planGenDir))
	}
	st := &currentState{rel: rel, plans: map[string]servicePlan{}}
	if st.services, err = serviceEntries(raw); err != nil {
		return nil, nil
	}
	if pj, err := h.ReadFile(ctx, path.Join(relDir, "plan.json"), false); err == nil {
		var ps []servicePlan
		if err := json.Unmarshal(pj, &ps); err != nil {
			return nil, fmt.Errorf("parse %s/plan.json: %w", relDir, err)
		}
		for _, p := range ps {
			if p.Proxy != nil {
				if err := p.Proxy.Validate(); err != nil {
					return nil, fmt.Errorf("parse %s/plan.json: service %s: %w", relDir, p.Name, err)
				}
			}
			if p.Check != nil {
				if err := p.Check.Validate(); err != nil {
					return nil, fmt.Errorf("parse %s/plan.json: service %s: %w", relDir, p.Name, err)
				}
			}
			st.plans[p.Name] = p
		}
	}
	return st, nil
}

// serviceEntries parses a compiled compose file into per-Service maps with
// the fields that change on every Version or are compared separately
// (image, yoho.version, yoho.secrets, YOHO_VERSION) removed. Extension keys
// (x-yoho and other x-*) are removed too: Docker Compose leaves them out of
// the container config hash, so they never recreate a container, and Diff
// compares the x-yoho parts that matter (proxy, release_command, check)
// through the Release's plan.json.
func serviceEntries(raw []byte) (map[string]map[string]any, error) {
	var doc struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	for _, s := range doc.Services {
		for k := range s {
			if strings.HasPrefix(k, "x-") {
				delete(s, k)
			}
		}
		delete(s, "image")
		if l, ok := s["labels"].(map[string]any); ok {
			delete(l, LabelVersion)
			delete(l, LabelSecrets)
			if len(l) == 0 {
				delete(s, "labels")
			}
		}
		if e, ok := s["environment"].(map[string]any); ok {
			delete(e, "YOHO_VERSION")
			if len(e) == 0 {
				delete(s, "environment")
			}
		}
	}
	return doc.Services, nil
}

func changedKeys(a, b map[string]any) []string {
	var keys []string
	seen := map[string]bool{}
	for k, v := range a {
		seen[k] = true
		if w, ok := b[k]; !ok || !reflect.DeepEqual(v, w) {
			keys = append(keys, k)
		}
	}
	for k := range b {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// Diff implements plan.Planner. It never writes to the Server.
func (c Compose) Diff(ctx context.Context, d *plan.Deploy) ([]plan.Change, error) {
	if err := validate(d); err != nil {
		return nil, err
	}
	srv := d.Servers[0]
	h := srv.Host
	dir := release.AppDir(d.App, d.Destination)
	project := release.ProjectName(d.App, d.Destination)
	var changes []plan.Change
	add := func(kind, name string, a plan.Action, downtime bool, reasons ...string) {
		changes = append(changes, plan.Change{Kind: kind, Name: name, Server: srv.Name, Action: a, Reasons: reasons, Downtime: downtime})
	}

	// Secrets: the audit key and generated values as they exist today.
	var key []byte
	if b, err := h.ReadFile(ctx, path.Join(dir, "hmac.key"), false); err == nil {
		if k, err := hex.DecodeString(strings.TrimSpace(string(b))); err == nil && len(k) >= 16 {
			key = k
		}
	}
	kinds, err := generatedDecls(d)
	if err != nil {
		return nil, err
	}
	generated := map[string]string{}
	pending := map[string]bool{}
	for _, name := range sortedKeys(kinds) {
		if b, err := h.ReadFile(ctx, path.Join(dir, "generated", name), false); err == nil && len(b) > 0 {
			generated[name] = string(b)
			continue
		}
		generated[name] = "\x00will-be-generated:" + name
		pending[name] = true
	}
	svcSecrets, err := serviceSecrets(d, generated, func(string, ...any) {})
	if err != nil {
		return nil, err
	}
	fpKey := key
	if fpKey == nil {
		fpKey = planKey
	}
	logDriver, err := DockerLogDriver(ctx, h)
	if err != nil {
		return nil, err
	}
	composeYAML, plans, err := compile(d, srv.Name, planGenDir, svcSecrets, fpKey, DockerServerVersion(ctx, h), logDriver)
	if err != nil {
		return nil, err
	}
	if err := checkOwnership(ctx, h, d.App, d.Destination, plans); err != nil {
		return nil, err
	}
	if err := checkStoppedProxy(ctx, h, d.App, d.Destination, plans); err != nil {
		return nil, err
	}
	// Stopped Services stay down on apply (ADR 0021). Read-only here.
	stoppedState, err := ReadStopped(ctx, h, d.App, d.Destination)
	if err != nil {
		return nil, err
	}
	stoppedSet := map[string]bool{}
	for _, sp := range plans {
		if _, ok := stoppedState[sp.Name]; ok {
			stoppedSet[sp.Name] = true
		}
	}
	plans = applyStopped(plans, stoppedSet)
	want, err := serviceEntries(composeYAML)
	if err != nil {
		return nil, err
	}
	wantFP := map[string]string{}
	{
		var doc struct {
			Services map[string]struct {
				Labels map[string]string `yaml:"labels"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(composeYAML, &doc); err == nil {
			for n, s := range doc.Services {
				wantFP[n] = s.Labels[LabelSecrets]
			}
		}
	}

	conts, err := projectContainers(ctx, h, project)
	if err != nil {
		return nil, err
	}
	cur, err := loadCurrent(ctx, h, d.App, d.Destination)
	if err != nil {
		return nil, err
	}

	curSubnet, hasCurrent, err := currentSubnet(ctx, h, d.App, d.Destination)
	if err != nil {
		return nil, err
	}
	if err := checkSubnetChange(project, composeYAML, curSubnet, hasCurrent); err != nil {
		return nil, err
	}

	// Proxy container. Only Apps with declared Proxy routes (current or
	// desired) require live route inspection; an App that only joins the `yoho`
	// network can still plan and start a stopped Proxy in place (ADR 0024).
	var liveRoutes []proxy.Route
	var haveLiveRoutes bool
	if anyProxyDeclared(plans, cur) {
		rs, rerr := proxy.List(ctx, h)
		if rerr != nil {
			return nil, fmt.Errorf("verify Proxy routes on Server %s: %w", h.Name(), rerr)
		}
		liveRoutes, haveLiveRoutes = rs, true
	}
	if needsProxy(plans) {
		recreate, allowDown := d.ShouldForceProxy(srv.Name)
		bp, err := proxy.PlanBoot(ctx, h, d.Proxy, proxy.BootOptions{
			Recreate:       recreate,
			AllowDowngrade: allowDown,
			ExpectedImage:  d.ApprovedProxyImage(srv.Name),
		})
		if err != nil {
			return nil, err
		}
		switch {
		case bp.Create:
			add("proxy", proxy.ContainerName, plan.ActionCreate, false, bp.Reason)
		case bp.Recreate:
			add("proxy", proxy.ContainerName, plan.ActionReplace, true, bp.Reason)
		case bp.Need:
			add("proxy", proxy.ContainerName, plan.ActionUpdate, false, bp.Reason)
		case bp.Drift != "":
			add("proxy", proxy.ContainerName, plan.ActionNoop, false, bp.Drift)
		}
	}

	// Generated secrets that do not exist yet.
	for _, name := range sortedKeys(pending) {
		add("secret", name, plan.ActionCreate, false, "generated on the Server ("+kinds[name]+")")
	}

	// Services in compose.
	byService := map[string][]container{}
	for _, ct := range conts {
		byService[ct.service()] = append(byService[ct.service()], ct)
	}
	for _, sp := range plans {
		cs := byService[sp.Name]
		if sp.Replicas == 0 {
			// Scaled to zero: compose removes its containers.
			running := 0
			for _, ct := range cs {
				if ct.State.Running {
					running++
				}
			}
			if stoppedSet[sp.Name] {
				why := "stopped by `yoho app stop` (" + stoppedState[sp.Name].Describe() + "); `yoho app start " + sp.Name + "` runs it"
				// A config change still records a new Release, so `app
				// start` runs the new config; the Service stays stopped.
				var changed []string
				if cur != nil {
					if op, ok := cur.plans[sp.Name]; ok && sp.Image != "" && op.Image != sp.Image {
						changed = append(changed, "image "+op.Image+" → "+sp.Image)
					}
					if old, ok := cur.services[sp.Name]; !ok {
						changed = append(changed, "config changed: service is new in the current Release")
					} else if keys := changedKeys(old, want[sp.Name]); len(keys) > 0 {
						changed = append(changed, "config changed: "+strings.Join(keys, ", "))
					}
				}
				switch {
				case running > 0:
					add("service", sp.Name, plan.ActionUpdate, false, append([]string{fmt.Sprintf("replicas %d → 0 (stopped)", running)}, append(changed, why)...)...)
				case len(changed) > 0:
					add("service", sp.Name, plan.ActionUpdate, false, append(changed, "stays stopped", why)...)
				default:
					add("service", sp.Name, plan.ActionNoop, false, why)
				}
				changes[len(changes)-1].Stopped = true
				continue
			}
			if running > 0 {
				add("service", sp.Name, plan.ActionUpdate, false, fmt.Sprintf("replicas %d → 0", running))
			} else {
				add("service", sp.Name, plan.ActionNoop, false)
			}
			continue
		}
		if len(cs) == 0 {
			rs := []string{"not deployed"}
			if sp.Image != "" {
				rs = []string{"image " + sp.Image}
			}
			add("service", sp.Name, plan.ActionCreate, false, rs...)
			continue
		}
		var reasons []string
		relChanged, checkChanged := false, false
		running := 0
		for _, ct := range cs {
			if ct.State.Running {
				running++
			}
		}
		if sp.Image != "" {
			for _, ct := range cs {
				if ct.Config.Image != sp.Image {
					reasons = append(reasons, "image "+ct.Config.Image+" → "+sp.Image)
					break
				}
			}
		}
		if d.Refreshed && slices.Contains(d.Built, sp.Name) {
			reasons = append(reasons, "refresh base images (pull, no cache)")
		}
		secretsChanged := false
		for _, ct := range cs {
			if ct.Config.Labels[LabelSecrets] != wantFP[sp.Name] {
				secretsChanged = true
				break
			}
		}
		if wantFP[sp.Name] != "" && key == nil {
			secretsChanged = true
		}
		switch {
		case secretsChanged && servicePending(d, sp.Name, pending):
			reasons = append(reasons, "secrets will be generated")
		case secretsChanged:
			reasons = append(reasons, "secrets changed")
		}
		if cur != nil {
			if old, ok := cur.services[sp.Name]; ok {
				keys := changedKeys(old, want[sp.Name])
				var hardened []string
				if d.Scoped == nil && gateDeployed(cur.rel) {
					// The Gate hardened the current Release; an operator
					// deploy drops that, which is worth its own reason.
					hardened, keys = splitHardening(keys, old, want[sp.Name])
				}
				if len(keys) > 0 {
					keys = AnnotateLoggingKeys(keys, want[sp.Name]["logging"])
					reasons = append(reasons, "config changed: "+strings.Join(keys, ", "))
				}
				if len(hardened) > 0 {
					reasons = append(reasons, GateHardeningReason+strings.Join(hardened, ", "))
				}
			} else {
				reasons = append(reasons, "config changed: service is new in the current Release")
			}
			if op, ok := cur.plans[sp.Name]; ok && !samePlanProxy(op, sp) {
				reasons = append(reasons, "proxy settings changed")
			}
			// serviceEntries leaves x-yoho out of the compared keys, so a
			// changed release_command shows only in plan.json. It restarts nothing,
			// but the deploy must run so the command does.
			if op, ok := cur.plans[sp.Name]; ok && !slices.Equal(op.ReleaseCommand, sp.ReleaseCommand) {
				relChanged = true
			}
			// x-yoho.check, too: the deploy runs the new check against
			// the running containers and restarts nothing for it.
			if op, ok := cur.plans[sp.Name]; ok && !sameCheck(op.Check, sp.Check) {
				checkChanged = true
			}
		}
		if running > 0 && running != sp.Replicas {
			reasons = append(reasons, fmt.Sprintf("replicas %d → %d", running, sp.Replicas))
		}
		if (relChanged || checkChanged) && len(reasons) == 0 && running > 0 {
			var why []string
			if relChanged {
				why = append(why, "release_command changed")
			}
			if checkChanged {
				why = append(why, "check changed")
			}
			add("service", sp.Name, plan.ActionUpdate, false, why...)
			continue
		}
		if relChanged && running > 0 {
			reasons = append(reasons, "release_command changed")
		}
		if checkChanged && running > 0 {
			reasons = append(reasons, "check changed")
		}
		if len(reasons) == 0 && running == 0 {
			if code, oneShot := oneShotExit(cs); oneShot {
				if code == 0 {
					add("service", sp.Name, plan.ActionNoop, false)
				} else {
					add("service", sp.Name, plan.ActionUpdate, false, fmt.Sprintf("exited %d", code))
				}
				continue
			}
			add("service", sp.Name, plan.ActionUpdate, false, "not running")
			continue
		}
		switch {
		case len(reasons) == 0:
			add("service", sp.Name, plan.ActionNoop, false)
		case sp.proxied():
			add("service", sp.Name, plan.ActionUpdate, false, reasons...)
		default:
			add("service", sp.Name, plan.ActionReplace, true, reasons...)
		}
	}

	// Services running but no longer in compose.
	inCompose := map[string]bool{}
	for _, sp := range plans {
		inCompose[sp.Name] = true
	}
	for _, name := range sortedKeys(byService) {
		if !inCompose[name] {
			add("service", name, plan.ActionDelete, false, "no longer in the compose file")
		}
	}

	// Routes.
	routes := liveRoutes
	if !haveLiveRoutes {
		routes, _ = proxy.List(ctx, h) // missing Proxy: no routes
	}
	have := map[string]proxy.Route{}
	for _, r := range routes {
		have[r.Service] = r
	}
	wantRoutes := map[string]bool{}
	for _, sp := range plans {
		if !sp.proxied() {
			continue
		}
		name := RouteName(d.App, d.Destination, sp.Name)
		wantRoutes[name] = true
		r, ok := have[name]
		if !ok {
			reason := "hosts " + routeHostsLabel(sp.Proxy)
			if !samePathPrefixes(nil, sp.Proxy.PathPrefixes) {
				reason += ", paths " + pathsLabel(sp.Proxy.PathPrefixes)
			}
			if !sp.Proxy.StripPathPrefixEnabled() {
				reason += ", strip_path_prefix false"
			}
			add("route", name, plan.ActionCreate, false, reason)
			continue
		}
		var reasons []string
		if !sameHosts(r.Hosts, sp.Proxy.Hosts) {
			reasons = append(reasons, "hosts "+hostsLabel(r.Hosts)+" → "+routeHostsLabel(sp.Proxy))
		}
		if !samePathPrefixes(r.PathPrefixes, sp.Proxy.PathPrefixes) {
			reasons = append(reasons, "paths "+pathsLabel(r.PathPrefixes)+" → "+pathsLabel(sp.Proxy.PathPrefixes))
		}
		if cur != nil && currentStripPathPrefix(cur, sp.Name) != sp.Proxy.StripPathPrefixEnabled() {
			reasons = append(reasons, fmt.Sprintf("strip_path_prefix %t → %t", currentStripPathPrefix(cur, sp.Name), sp.Proxy.StripPathPrefixEnabled()))
		}
		if cur != nil && currentTLSStaging(cur, sp.Name) != sp.Proxy.TLSStaging {
			reasons = append(reasons, fmt.Sprintf("tls_staging %t → %t", currentTLSStaging(cur, sp.Name), sp.Proxy.TLSStaging))
		}
		if cur != nil && currentAllow(cur, sp.Name) != sp.Proxy.CustomDomainsAllow() {
			// kamal-proxy lists no on-demand URL; the current plan has it.
			reasons = append(reasons, "hosts "+routeHostsLabel(cur.plans[sp.Name].Proxy)+" → "+routeHostsLabel(sp.Proxy))
		}
		if len(reasons) > 0 {
			add("route", name, plan.ActionUpdate, false, reasons...)
		}
	}
	for _, r := range StaleRoutes(routes, d.App, d.Destination, wantRoutes) {
		if _, foreign := routeOwner(ctx, h, r, d.App, d.Destination); foreign {
			continue
		}
		add("route", r.Service, plan.ActionDelete, false, "no longer matches a proxied Service")
	}
	return changes, nil
}

func servicePending(d *plan.Deploy, svc string, pending map[string]bool) bool {
	ext := d.Ext[svc]
	for _, ref := range ext.Secrets {
		if pending[ref.Key] {
			return true
		}
	}
	for name := range ext.Generate {
		if pending[name] {
			return true
		}
	}
	return false
}

func samePlanProxy(a, b servicePlan) bool {
	a.Image, b.Image = "", ""
	a.ReleaseCommand, b.ReleaseCommand = nil, nil
	a.Check, b.Check = nil, nil
	a.DependsOn, b.DependsOn = nil, nil
	a.Proxy = proxyWithDefaults(a.Proxy)
	b.Proxy = proxyWithDefaults(b.Proxy)
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// sameCheck compares two recorded checks (defaults filled).
func sameCheck(a, b *config.ServiceCheck) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func normHosts(hs []string) []string {
	var out []string
	for _, h := range hs {
		if h != "" && h != "*" {
			out = append(out, h)
		}
	}
	slices.Sort(out)
	return out
}

func sameHosts(a, b []string) bool { return slices.Equal(normHosts(a), normHosts(b)) }

func hostsLabel(hs []string) string {
	if n := normHosts(hs); len(n) > 0 {
		return strings.Join(n, ",")
	}
	return "*"
}

func normPathPrefixes(ps []string) []string {
	if len(ps) == 0 {
		return []string{"/"}
	}
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = "/" + strings.Trim(p, "/")
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func samePathPrefixes(a, b []string) bool {
	return slices.Equal(normPathPrefixes(a), normPathPrefixes(b))
}

func pathsLabel(ps []string) string {
	return strings.Join(normPathPrefixes(ps), ",")
}

func currentStripPathPrefix(cur *currentState, name string) bool {
	if p := cur.plans[name].Proxy; p != nil {
		return p.StripPathPrefixEnabled()
	}
	return true
}

func currentAllow(cur *currentState, name string) string {
	if p := cur.plans[name].Proxy; p != nil {
		return p.CustomDomainsAllow()
	}
	return ""
}

func routeHostsLabel(p *config.ServiceProxy) string {
	if p != nil {
		if allow := p.CustomDomainsAllow(); allow != "" {
			return "custom domains via " + allow
		}
		return hostsLabel(p.Hosts)
	}
	return "*"
}

// StaleRoutes returns Proxy routes that belong to this App Destination (name
// prefix <app>-<destination>- and a target container of its compose project)
// but are not in keep.
func StaleRoutes(routes []proxy.Route, app, dest string, keep map[string]bool) []proxy.Route {
	prefix := RouteName(app, dest, "")
	owner := release.ProjectName(app, dest) + "-"
	var out []proxy.Route
	for _, r := range routes {
		if !strings.HasPrefix(r.Service, prefix) || keep[r.Service] {
			continue
		}
		if r.Target != "" && !strings.HasPrefix(r.Target, owner) {
			continue // another App's route that happens to share the prefix
		}
		out = append(out, r)
	}
	return out
}

func currentTLSStaging(cur *currentState, name string) bool {
	if p := cur.plans[name].Proxy; p != nil {
		return p.TLSStaging
	}
	return false
}

func anyProxyDeclared(plans []servicePlan, cur *currentState) bool {
	for _, sp := range plans {
		if sp.Proxy != nil {
			return true
		}
	}
	if cur != nil {
		for _, sp := range cur.plans {
			if sp.Proxy != nil {
				return true
			}
		}
	}
	return false
}

// ProxyDriftWarnings returns warning lines for shared Proxy containers that
// were kept as-is during planning (ActionNoop with reasons) because their
// image or configuration differs and --force was not set.
func ProxyDriftWarnings(changes []plan.Change) []string {
	var out []string
	for _, c := range changes {
		if c.Kind != "proxy" || c.Action != plan.ActionNoop || len(c.Reasons) == 0 {
			continue
		}
		prefix := "proxy " + c.Name
		if c.Server != "" {
			prefix = c.Server + ": " + prefix
		}
		out = append(out, prefix+": "+strings.Join(c.Reasons, "; "))
	}
	return out
}
