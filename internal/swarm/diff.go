package swarm

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/deploy"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// genSegment strips the secrets-generation directory from compiled paths so
// a plan compares stable env_file locations. Deploy names that directory
// with the current time; the file inside it does not.
var genSegment = regexp.MustCompile(`(/secrets/)[^/\s'"]+/`)

func init() {
	var _ plan.Planner = Runtime{}
}

// Diff implements plan.Planner. It reads the current Release and the
// Destination's hmac key and generated secrets. It does not write secrets,
// files, or Swarm objects. A missing hmac key, or no current Release, is a
// first deploy: every Service and route is a create.
func (Runtime) Diff(ctx context.Context, d *plan.Deploy) ([]plan.Change, error) {
	if err := validate(d); err != nil {
		return nil, err
	}
	desiredRoutes, err := proxy.ProjectRoutes(d.App, d.Destination, d.Project, d.Ext, "swarm")
	if err != nil {
		return nil, err
	}
	h := d.Servers[0].Host
	dir := release.AppDir(d.App, d.Destination)
	curPlan, err := currentPlan(ctx, h, d.App, d.Destination)
	if err != nil {
		return nil, err
	}
	needProxy := swarmNeedsProxy(d)
	hasRoutes := len(desiredRoutes) > 0 || anySwarmProxyDeclared(d) || (curPlan != nil && curPlan.hasProxied())
	if err := preflightRoutesCheck(ctx, d, desiredRoutes, hasRoutes); err != nil {
		return nil, err
	}
	proxyChanges, err := planSwarmProxies(ctx, d, needProxy)
	if err != nil {
		return nil, err
	}
	key, haveKey, err := readHMAC(ctx, h, dir)
	if err != nil {
		return nil, err
	}
	generated, err := loadGenerated(ctx, h, dir, d)
	if err != nil {
		return nil, err
	}
	_, pending, err := mergeSecrets(d, generated)
	if err != nil {
		return nil, err
	}
	if !haveKey {
		return append(proxyChanges, firstChanges(d, pending)...), nil
	}
	c, err := compileDesired(ctx, d, key, generated)
	if err != nil {
		return nil, err
	}
	curYAML, err := readCurrentStack(ctx, h, d.App, d.Destination)
	if err != nil {
		return nil, err
	}
	if curYAML == nil {
		return append(proxyChanges, firstChanges(d, pending)...), nil
	}
	// One remote call: the live Services of the stack.
	live, err := newRunner(d).serviceStatus(ctx, c.Plan.Stack)
	if err != nil {
		return nil, err
	}
	changes, err := compareStack(d, curYAML, c, pending, curPlan, live)
	if err != nil {
		return nil, err
	}
	// A failed redeploy could not put the stack back on the record (see
	// partialMarker): the record says nothing reliable about any Service.
	if _, partial, err := readOptional(ctx, h, path.Join(dir, "current", partialMarker)); err != nil {
		return nil, err
	} else if partial {
		markPartial(changes)
	}
	return append(proxyChanges, changes...), nil
}

func anySwarmProxyDeclared(d *plan.Deploy) bool {
	if d.Project == nil {
		return false
	}
	for name := range d.Project.Services {
		if d.Ext[name].Proxy != nil {
			return true
		}
	}
	return false
}

// swarmNeedsProxy matches stackPlan.needsProxy: true whenever any Service
// configures x-yoho.proxy (even at replicas: 0) or explicitly joins the
// shared `yoho` network.
func swarmNeedsProxy(d *plan.Deploy) bool {
	if d.Project == nil {
		return false
	}
	for name, svc := range d.Project.Services {
		if d.Ext[name].Proxy != nil {
			return true
		}
		if _, ok := svc.Networks[proxy.Network]; ok {
			return true
		}
	}
	return false
}

// planSwarmProxies inspects the shared Proxy (and stale node-local bridges)
// on every Swarm Server using the same no-implicit-recreate policy as
// Compose.Diff.
func planSwarmProxies(ctx context.Context, d *plan.Deploy, needProxy bool) ([]plan.Change, error) {
	if !needProxy {
		return nil, nil
	}
	var out []plan.Change
	for i, s := range d.Servers {
		recreate, allowDown := d.ShouldForceProxy(s.Name)
		opts := proxy.BootOptions{
			SkipNetwork:    true,
			Recreate:       recreate,
			AllowDowngrade: allowDown,
			ExpectedImage:  d.ApprovedProxyImage(s.Name),
		}
		var staleRecreate bool
		var staleReason string
		if i == 0 {
			if err := inspectManagerOverlayNetwork(ctx, s); err != nil {
				return nil, err
			}
		} else {
			var err error
			staleRecreate, staleReason, err = inspectStaleBridge(ctx, s, recreate)
			if err != nil {
				return nil, err
			}
		}
		bp, err := proxy.PlanBoot(ctx, s.Host, d.Proxy, opts)
		if err != nil {
			return nil, fmt.Errorf("inspect proxy on %s: %w", s.Name, err)
		}
		if staleRecreate {
			reasons := []string{staleReason}
			if bp.Reason != "" {
				reasons = append(reasons, bp.Reason)
			}
			out = append(out, plan.Change{
				Kind: "proxy", Name: proxy.ContainerName, Server: s.Name,
				Action: plan.ActionReplace, Downtime: true, Reasons: reasons,
			})
			continue
		}
		ch := plan.Change{Kind: "proxy", Name: proxy.ContainerName, Server: s.Name}
		switch {
		case bp.Create:
			ch.Action = plan.ActionCreate
			ch.Reasons = []string{bp.Reason}
			out = append(out, ch)
		case bp.Recreate:
			ch.Action = plan.ActionReplace
			ch.Downtime = true
			ch.Reasons = []string{bp.Reason}
			out = append(out, ch)
		case bp.Need:
			ch.Action = plan.ActionUpdate
			ch.Reasons = []string{bp.Reason}
			out = append(out, ch)
		case bp.Drift != "":
			ch.Action = plan.ActionNoop
			ch.Reasons = []string{bp.Drift}
			out = append(out, ch)
		}
	}
	return out, nil
}

// markPartial makes every Service an update when the live stack may not
// match the current Release record.
func markPartial(changes []plan.Change) {
	for i := range changes {
		ch := &changes[i]
		if ch.Kind != "service" || ch.Action == plan.ActionDelete {
			continue
		}
		ch.Reasons = append(ch.Reasons, "a failed redeploy left the stack partly updated")
		if ch.Action == plan.ActionNoop {
			ch.Action = plan.ActionUpdate
		}
	}
}

// compileDesired compiles the stack the way Deploy would, using secret
// values already on the Server. The generation directory is a placeholder;
// comparisons ignore that path segment.
func compileDesired(ctx context.Context, d *plan.Deploy, key []byte, generated map[string]string) (*compiled, error) {
	svcSecrets, _, err := mergeSecrets(d, generated)
	if err != nil {
		return nil, err
	}
	pin, err := checkSwarm(ctx, d)
	if err != nil {
		return nil, err
	}
	logDriver, err := deploy.DockerLogDriver(ctx, d.Servers[0].Host)
	if err != nil {
		return nil, err
	}
	return compile(d, compileInput{
		PinHost:       pin,
		GenerationDir: release.SecretsDir(d.App, d.Destination, "planned"),
		SvcSecrets:    svcSecrets,
		HMACKey:       key,
		DockerVersion: deploy.DockerServerVersion(ctx, d.Servers[0].Host),
		LogDriver:     logDriver,
	})
}

func firstChanges(d *plan.Deploy, pending map[string][]string) []plan.Change {
	srv := d.Servers[0].Name
	var out []plan.Change
	for _, name := range sortedKeys(d.Project.Services) {
		out = append(out, plan.Change{
			Kind: "service", Name: name, Server: srv, Action: plan.ActionCreate,
			Reasons: willGenerate(pending[name]),
		})
	}
	for _, name := range sortedKeys(d.Project.Services) {
		if d.Ext[name].Proxy == nil {
			continue
		}
		out = append(out, plan.Change{
			Kind: "route", Name: deploy.RouteName(d.App, d.Destination, name), Action: plan.ActionCreate,
		})
	}
	return out
}

// compareStack compares the retained Release (stack file and plan) and the
// live Swarm Services with the desired stack. live is keyed by Swarm service
// name (<stack>_<service>); nil skips the live check.
func compareStack(d *plan.Deploy, curYAML []byte, c *compiled, pending map[string][]string, curPlan *stackPlan, live map[string]svcStatus) ([]plan.Change, error) {
	var curDoc map[string]any
	if err := yaml.Unmarshal(curYAML, &curDoc); err != nil {
		return nil, fmt.Errorf("parse current stack: %w", err)
	}
	curSvcs := serviceMaps(curDoc)
	desSvcs := serviceMaps(c.Doc)
	byName := map[string]servicePlan{}
	for _, sp := range c.Plan.Services {
		byName[sp.Name] = sp
	}
	names := map[string]bool{}
	for n := range curSvcs {
		names[n] = true
	}
	for n := range desSvcs {
		names[n] = true
	}
	srv := d.Servers[0].Name
	var out []plan.Change
	curRoute := map[string]bool{}
	desRoute := map[string]bool{}
	for _, name := range sortedKeys(names) {
		curS, inC := curSvcs[name]
		desS, inD := desSvcs[name]
		switch {
		case inD && !inC:
			out = append(out, plan.Change{
				Kind: "service", Name: name, Server: srv, Action: plan.ActionCreate,
				Reasons: willGenerate(pending[name]),
			})
		case inC && !inD:
			out = append(out, plan.Change{Kind: "service", Name: name, Server: srv, Action: plan.ActionDelete})
		default:
			// Desired is the in-memory document. The current Release is the
			// encoded stack file, which escapes `$`. Round-trip the desired
			// Service through that encoding before comparing.
			deployed, err := asDeployed(desS)
			if err != nil {
				return nil, err
			}
			reasons, err := diffReasons(curS, deployed)
			if err != nil {
				return nil, fmt.Errorf("service %s: %w", name, err)
			}
			if extra := willGenerate(pending[name]); len(extra) > 0 {
				reasons = append(reasons, extra...)
			}
			ch := plan.Change{Kind: "service", Name: name, Server: srv, Action: plan.ActionNoop, Reasons: reasons}
			if len(reasons) > 0 {
				ch.Action = plan.ActionUpdate
				if byName[name].Stateful {
					ch.Action = plan.ActionReplace
					ch.Downtime = true
				}
			}
			// x-yoho is stripped from the stack file, so a changed
			// release_command shows only in the plan. It does not restart
			// the Service, but it must reach the rollout so the command runs.
			if curPlan != nil {
				for _, old := range curPlan.Services {
					if old.Name == name && !slices.Equal(old.ReleaseCommand, byName[name].ReleaseCommand) {
						ch.Reasons = append(ch.Reasons, "release_command changed")
						if ch.Action == plan.ActionNoop {
							ch.Action = plan.ActionUpdate
						}
					}
				}
			}
			// Drift: the stack or a Service was removed or scaled out of band.
			if live != nil {
				if missing, reason := liveDrift(live, c.Plan.Stack, byName[name]); reason != "" {
					ch.Reasons = append(ch.Reasons, reason)
					switch {
					case missing && len(reasons) == 0:
						ch.Action = plan.ActionCreate
					case ch.Action == plan.ActionNoop:
						ch.Action = plan.ActionUpdate
					}
				}
			}
			out = append(out, ch)
		}
		if inC && onProxyNet(curS) {
			curRoute[name] = true
		}
		if inD && byName[name].Proxy != nil {
			desRoute[name] = true
		}
	}
	routeNames := map[string]bool{}
	for n := range curRoute {
		routeNames[n] = true
	}
	for n := range desRoute {
		routeNames[n] = true
	}
	for _, name := range sortedKeys(routeNames) {
		route := deploy.RouteName(d.App, d.Destination, name)
		switch {
		case desRoute[name] && !curRoute[name]:
			out = append(out, plan.Change{Kind: "route", Name: route, Action: plan.ActionCreate})
		case curRoute[name] && !desRoute[name]:
			out = append(out, plan.Change{Kind: "route", Name: route, Action: plan.ActionDelete})
		default:
			// Same route on both sides: compare the retained options.
			if curPlan == nil {
				continue
			}
			for _, sp := range curPlan.Services {
				if sp.Name != name || sp.Proxy == nil {
					continue
				}
				if rs := proxyDiff(sp.Proxy, byName[name].Proxy); len(rs) > 0 {
					out = append(out, plan.Change{Kind: "route", Name: route, Action: plan.ActionUpdate, Reasons: rs})
				}
			}
		}
	}
	return out, nil
}

// liveDrift reports a Service that is gone from the Swarm or scaled away
// from its planned replica count. Running-but-unhealthy tasks are not drift.
func liveDrift(live map[string]svcStatus, stack string, sp servicePlan) (missing bool, reason string) {
	st, ok := live[stack+"_"+sp.Name]
	if !ok {
		return true, "missing from the Swarm"
	}
	if sp.global() {
		return false, ""
	}
	_, want, ok := strings.Cut(strings.Fields(st.Replicas + " ")[0], "/")
	if !ok {
		return false, ""
	}
	if n, err := strconv.Atoi(want); err == nil && n != sp.Replicas {
		return false, fmt.Sprintf("replicas %d in the Swarm, want %d", n, sp.Replicas)
	}
	return false, ""
}

// proxyDiff lists the x-yoho.proxy options that differ (defaults applied).
func proxyDiff(old, des *config.ServiceProxy) []string {
	if des == nil {
		return nil
	}
	if old == nil {
		old = &config.ServiceProxy{}
	}
	a, b := proxyMap(old), proxyMap(des)
	var out []string
	for _, k := range sortedKeys(unionKeys(a, b)) {
		if canon(a[k]) != canon(b[k]) {
			out = append(out, fmt.Sprintf("proxy %s %s → %s", k, asString(a[k]), asString(b[k])))
		}
	}
	return out
}

func proxyMap(p *config.ServiceProxy) map[string]any {
	b, _ := json.Marshal(p)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return m
}

func unionKeys(a, b map[string]any) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// asDeployed returns the Service as `docker stack deploy` would read it
// back from the stack file.
func asDeployed(svc map[string]any) (map[string]any, error) {
	b, err := encode(map[string]any{"services": map[string]any{"s": svc}})
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	m, ok := serviceMaps(doc)["s"]
	if !ok {
		return nil, errors.New("round-trip dropped the service")
	}
	return m, nil
}

func diffReasons(cur, des map[string]any) ([]string, error) {
	a, err := normService(cur)
	if err != nil {
		return nil, err
	}
	b, err := normService(des)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	var reasons, cfg []string
	secretsChanged := false
	// The secrets_as_env fingerprint label is how a rotation shows up.
	if la, lb := dropSecretsLabel(a), dropSecretsLabel(b); la != lb {
		secretsChanged = true
	}
	for _, k := range sortedKeys(keys) {
		if canon(a[k]) == canon(b[k]) {
			continue
		}
		switch k {
		case "image":
			reasons = append(reasons, fmt.Sprintf("image %s → %s", asString(a[k]), asString(b[k])))
		case "secrets":
			secretsChanged = true
		default:
			cfg = append(cfg, k)
		}
	}
	if secretsChanged {
		reasons = append(reasons, "secrets changed")
	}
	if len(cfg) > 0 {
		cfg = deploy.AnnotateLoggingKeys(cfg, b["logging"])
		reasons = append(reasons, "config changed: "+strings.Join(cfg, ", "))
	}
	return reasons, nil
}

// dropSecretsLabel removes the secrets fingerprint label from a Service map
// and returns its value.
func dropSecretsLabel(s map[string]any) string {
	l := mapOf(s, "labels")
	v, _ := l[deploy.LabelSecrets].(string)
	delete(l, deploy.LabelSecrets)
	return v
}

func normService(s map[string]any) (map[string]any, error) {
	if s == nil {
		s = map[string]any{}
	}
	raw, err := yaml.Marshal(s)
	if err != nil {
		return nil, err
	}
	raw = []byte(genSegment.ReplaceAllString(string(raw), "${1}"))
	var out map[string]any
	if err := yaml.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

func canon(v any) string {
	if v == nil {
		return ""
	}
	b, err := yaml.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if v == nil {
		return ""
	}
	return strings.TrimSpace(canon(v))
}

func willGenerate(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	return []string{"will be generated"}
}

func serviceMaps(doc map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for name, v := range mapOf(doc, "services") {
		m, _ := v.(map[string]any)
		if m == nil {
			m = map[string]any{}
		}
		out[name] = m
	}
	return out
}

func onProxyNet(svc map[string]any) bool {
	_, ok := mapOf(svc, "networks")[proxy.Network]
	return ok
}

// mergeSecrets is the read-only counterpart of deploy.ServiceSecrets.
// Generated values that are not on the Server yet are reported as pending
// (container secret names) instead of failing; Deploy would create them.
func mergeSecrets(d *plan.Deploy, generated map[string]string) (map[string]map[string]string, map[string][]string, error) {
	if d.Project == nil {
		return nil, nil, errors.New("no compose project")
	}
	out := map[string]map[string]string{}
	pending := map[string][]string{}
	for _, svc := range sortedKeys(d.Project.Services) {
		m := map[string]string{}
		for k, v := range d.ServiceSecrets[svc] {
			m[k] = v
		}
		ext := d.Ext[svc]
		var pend []string
		for _, ref := range ext.Secrets {
			if _, ok := m[ref.Name]; ok {
				continue
			}
			v, ok := generated[ref.Key]
			if !ok {
				pend = append(pend, ref.Name)
				continue
			}
			m[ref.Name] = v
		}
		for _, name := range sortedKeys(ext.Generate) {
			if _, ok := m[name]; ok {
				continue
			}
			v, ok := generated[name]
			if !ok {
				pend = append(pend, name)
				continue
			}
			m[name] = v
		}
		if len(m) > 0 {
			out[svc] = m
		}
		if len(pend) > 0 {
			sort.Strings(pend)
			pending[svc] = pend
		}
	}
	return out, pending, nil
}

func loadGenerated(ctx context.Context, h remote.Host, dir string, d *plan.Deploy) (map[string]string, error) {
	kinds, err := deploy.GeneratedDecls(d)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, name := range sortedKeys(kinds) {
		b, ok, err := readOptional(ctx, h, path.Join(dir, "generated", name))
		if err != nil {
			return nil, err
		}
		if ok {
			out[name] = string(b)
		}
	}
	return out, nil
}

func readHMAC(ctx context.Context, h remote.Host, dir string) ([]byte, bool, error) {
	b, ok, err := readOptional(ctx, h, path.Join(dir, "hmac.key"))
	if err != nil || !ok {
		return nil, false, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(key) < 16 {
		return nil, false, fmt.Errorf("invalid hmac.key in %s", dir)
	}
	return key, true, nil
}

func readCurrentStack(ctx context.Context, h remote.Host, app, dest string) ([]byte, error) {
	dir := release.AppDir(app, dest)
	out, err := h.Output(ctx, remote.Cmd{Script: "readlink " + remote.Quote(path.Join(dir, "current")) + " 2>/dev/null || true"})
	if err != nil {
		return nil, err
	}
	ver := path.Base(strings.TrimSpace(out))
	if ver == "" || ver == "." {
		return nil, nil
	}
	b, ok, err := readOptional(ctx, h, path.Join(release.Dir(app, dest, ver), "compose.yaml"))
	if err != nil || !ok {
		return nil, err
	}
	return b, nil
}

func readOptional(ctx context.Context, h remote.Host, p string) ([]byte, bool, error) {
	b, err := h.ReadFile(ctx, p, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return b, true, nil
}
