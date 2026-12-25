package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/remote"
)

// fakeState answers the read-only docker queries Diff makes.
type fakeState struct {
	containers string // docker inspect JSON
	routes     string // kamal-proxy list --json
	proxyState string // "<label>|<running>" or ""
}

func (f *fakeState) respond(s string) (string, error) {
	switch {
	case strings.Contains(s, "{{.LoggingDriver}}"):
		return "json-file", nil
	case strings.Contains(s, "kamal-proxy list --json"):
		return f.routes, nil
	case strings.Contains(s, "docker container inspect"):
		return f.proxyState, nil
	case strings.Contains(s, "docker inspect $ids"):
		return f.containers, nil
	}
	return "", nil
}

// stateFromRelease builds `docker inspect` output for one running container
// per Service of the current Release's compose file.
func stateFromRelease(t *testing.T, root string, extra ...map[string]any) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "apps", "shop", "production", "current", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Image  string            `yaml:"image"`
			Labels map[string]string `yaml:"labels"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var all []map[string]any
	for name, s := range doc.Services {
		labels := map[string]any{"com.docker.compose.service": name}
		for k, v := range s.Labels {
			labels[k] = v
		}
		all = append(all, map[string]any{
			"Name": "/yoho-shop-production-" + name + "-1", "State": map[string]any{"Running": true},
			"Config": map[string]any{"Image": s.Image, "Labels": labels},
		})
	}
	all = append(all, extra...)
	b, _ := json.Marshal(all)
	return string(b)
}

const goodRoutes = `{"shop-production-web":{"hosts":["shop.example.com"],"targets":["yoho-shop-production-web-1:3000"],"state":"running"}}`

// deployed runs a real Deploy against the temp root and returns the host and
// a state that matches it.
func deployed(t *testing.T) (*dockerHost, *fakeState, string) {
	t.Helper()
	root := withRoot(t)
	h := &dockerHost{local: &remote.Local{}, respond: respond(nil)}
	if _, err := (Compose{}).Deploy(context.Background(), testDeploy(t, h, io.Discard)); err != nil {
		t.Fatalf("deploy: %v\n%s", err, h.all())
	}
	m := regexp.MustCompile(`yoho\.proxy\.config=([0-9a-f]+)`).FindStringSubmatch(h.all())
	if m == nil {
		t.Fatal("proxy was not booted")
	}
	st := &fakeState{containers: stateFromRelease(t, root), routes: goodRoutes, proxyState: m[1] + "|true"}
	h.respond = st.respond
	return h, st, root
}

func byKey(cs []plan.Change) map[string]plan.Change {
	m := map[string]plan.Change{}
	for _, c := range cs {
		m[c.Kind+" "+c.Name] = c
	}
	return m
}

func TestDiffFirstDeployCreatesEverything(t *testing.T) {
	withRoot(t)
	h := &dockerHost{local: &remote.Local{}, respond: (&fakeState{}).respond}
	cs, err := Compose{}.Diff(context.Background(), testDeploy(t, h, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	m := byKey(cs)
	for _, k := range []string{"service web", "service db", "service cloudflared", "route shop-production-web", "proxy yoho-proxy", "secret POSTGRES_PASSWORD"} {
		if m[k].Action != plan.ActionCreate {
			t.Errorf("%s: %+v", k, m[k])
		}
	}
	if m["service web"].Reasons[0] != "image shop-web:v1" {
		t.Errorf("reasons %v", m["service web"].Reasons)
	}
	if strings.Contains(h.all(), "docker run") || strings.Contains(h.all(), "docker rm") {
		t.Error("Diff must be read-only")
	}
}

func TestDiffNoChangesAfterDeploy(t *testing.T) {
	h, _, _ := deployed(t)
	cs, err := Compose{}.Diff(context.Background(), testDeploy(t, h, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.Action != plan.ActionNoop {
			t.Errorf("unexpected change %+v", c)
		}
	}
}

func TestDiffImageChange(t *testing.T) {
	h, _, _ := deployed(t)
	d := testDeploy(t, h, io.Discard)
	web := d.Project.Services["web"]
	web.Image = "shop-web:v2"
	d.Project.Services["web"] = web
	db := d.Project.Services["db"]
	db.Image = "postgres:18"
	d.Project.Services["db"] = db
	cs, err := Compose{}.Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	m := byKey(cs)
	if c := m["service web"]; c.Action != plan.ActionUpdate || c.Downtime || c.Reasons[0] != "image shop-web:v1 → shop-web:v2" {
		t.Errorf("web %+v", c)
	}
	if c := m["service db"]; c.Action != plan.ActionReplace || !c.Downtime || c.Reasons[0] != "image postgres:17 → postgres:18" {
		t.Errorf("db %+v", c)
	}
	if m["service cloudflared"].Action != plan.ActionNoop {
		t.Errorf("cloudflared %+v", m["service cloudflared"])
	}
}

func TestDiffSecretsAndConfigChange(t *testing.T) {
	h, _, _ := deployed(t)
	d := testDeploy(t, h, io.Discard)
	d.ServiceSecrets["web"]["SECRET_KEY_BASE"] = "rotated-value"
	d.ServiceSecrets["cloudflared"]["TUNNEL_TOKEN"] = tunnelSecret
	cf := d.Project.Services["cloudflared"]
	cf.Restart = "always"
	d.Project.Services["cloudflared"] = cf
	cs, err := Compose{}.Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	m := byKey(cs)
	if c := m["service web"]; c.Action != plan.ActionUpdate || len(c.Reasons) != 1 || c.Reasons[0] != "secrets changed" {
		t.Errorf("web %+v", c)
	}
	if c := m["service cloudflared"]; c.Action != plan.ActionReplace || len(c.Reasons) != 1 || c.Reasons[0] != "config changed: restart" {
		t.Errorf("cloudflared %+v", c)
	}
	if strings.Contains(m["service web"].Reasons[0], "rotated") {
		t.Error("secret value leaked")
	}
}

func TestDiffRemovedServiceAndStaleRoute(t *testing.T) {
	h, st, root := deployed(t)
	st.containers = stateFromRelease(t, root, map[string]any{
		"Name": "/yoho-shop-production-worker-1", "State": map[string]any{"Running": true},
		"Config": map[string]any{"Image": "shop-worker:v1", "Labels": map[string]any{"com.docker.compose.service": "worker"}},
	})
	st.routes = `{"shop-production-web":{"hosts":["shop.example.com"],"targets":["yoho-shop-production-web-1:3000"],"state":"running"},` +
		`"shop-production-old":{"hosts":["*"],"targets":["yoho-shop-production-old-1:80"],"state":"running"},` +
		`"shop-production-other":{"hosts":["*"],"targets":["yoho-shop-production-other-1:80"],"state":"running"},` +
		`"shop-staging-web":{"hosts":["*"],"targets":["yoho-shop-staging-web-1:80"],"state":"running"}}`
	d := testDeploy(t, h, io.Discard)
	cs, err := Compose{}.Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	m := byKey(cs)
	if m["service worker"].Action != plan.ActionDelete {
		t.Errorf("worker %+v", m["service worker"])
	}
	if m["route shop-production-old"].Action != plan.ActionDelete || m["route shop-production-other"].Action != plan.ActionDelete {
		t.Errorf("stale routes: %+v", cs)
	}
	if _, ok := m["route shop-staging-web"]; ok {
		t.Error("another Destination's route must not be touched")
	}
}

func TestDiffRouteHostsChange(t *testing.T) {
	h, st, _ := deployed(t)
	st.routes = `{"shop-production-web":{"hosts":["old.example.com"],"targets":["yoho-shop-production-web-1:3000"],"state":"running"}}`
	cs, err := Compose{}.Diff(context.Background(), testDeploy(t, h, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	c := byKey(cs)["route shop-production-web"]
	if c.Action != plan.ActionUpdate || c.Reasons[0] != "hosts old.example.com → shop.example.com" {
		t.Errorf("%+v", c)
	}
}

// stopDB rewrites the inspect JSON so the db container is not running.
func stopDB(t *testing.T, st *fakeState, status string, code int, policy string) {
	t.Helper()
	var all []map[string]any
	if err := json.Unmarshal([]byte(st.containers), &all); err != nil {
		t.Fatal(err)
	}
	for _, c := range all {
		if c["Config"].(map[string]any)["Labels"].(map[string]any)["com.docker.compose.service"] == "db" {
			c["State"] = map[string]any{"Running": false, "Status": status, "ExitCode": code}
			c["HostConfig"] = map[string]any{"RestartPolicy": map[string]any{"Name": policy}}
		}
	}
	b, _ := json.Marshal(all)
	st.containers = string(b)
}

func TestDiffOneShotService(t *testing.T) {
	for _, tc := range []struct {
		name, status, policy string
		code                 int
		action               plan.Action
		reason               string
	}{
		{"exited 0 restart no", "exited", "no", 0, plan.ActionNoop, ""},
		{"exited 0 restart unset", "exited", "", 0, plan.ActionNoop, ""},
		{"exited 1", "exited", "no", 1, plan.ActionUpdate, "exited 1"},
		{"stopped long-running", "exited", "unless-stopped", 0, plan.ActionUpdate, "not running"},
		{"created", "created", "no", 0, plan.ActionUpdate, "not running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, st, _ := deployed(t)
			stopDB(t, st, tc.status, tc.code, tc.policy)
			cs, err := Compose{}.Diff(context.Background(), testDeploy(t, h, io.Discard))
			if err != nil {
				t.Fatal(err)
			}
			c := byKey(cs)["service db"]
			if c.Action != tc.action || (tc.reason != "" && (len(c.Reasons) != 1 || c.Reasons[0] != tc.reason)) {
				t.Errorf("%+v", c)
			}
		})
	}
}

func TestDiffProxyHealthProbeSettings(t *testing.T) {
	h, _, _ := deployed(t)
	for _, which := range []string{"port", "timeout", "both"} {
		t.Run(which, func(t *testing.T) {
			d := testDeploy(t, h, io.Discard)
			port, timeout := 9090, "750ms"
			if which != "timeout" {
				d.Ext["web"].Proxy.HealthPort = &port
			}
			if which != "port" {
				d.Ext["web"].Proxy.HealthTimeout = &timeout
			}
			cs, err := Compose{}.Diff(context.Background(), d)
			if err != nil {
				t.Fatal(err)
			}
			c := byKey(cs)["service web"]
			if c.Action != plan.ActionUpdate || !strings.Contains(strings.Join(c.Reasons, ","), "proxy settings changed") {
				t.Fatalf("change %+v", c)
			}
		})
	}
}

func TestDiffProxyTrafficSettings(t *testing.T) {
	h, _, _ := deployed(t)
	if cs, err := (Compose{}).Diff(context.Background(), testDeploy(t, h, io.Discard)); err != nil {
		t.Fatal(err)
	} else if c := byKey(cs)["service web"]; strings.Contains(strings.Join(c.Reasons, ","), "proxy settings changed") {
		t.Fatalf("unset traffic keys changed the plan: %+v", c)
	}
	empty := testDeploy(t, h, io.Discard)
	empty.Ext["web"].Proxy.Buffering = &config.ProxyBuffering{}
	if cs, err := (Compose{}).Diff(context.Background(), empty); err != nil {
		t.Fatal(err)
	} else if c := byKey(cs)["service web"]; strings.Contains(strings.Join(c.Reasons, ","), "proxy settings changed") {
		t.Fatalf("empty buffering block changed the plan: %+v", c)
	}
	for _, which := range []string{"response_timeout", "buffering"} {
		t.Run(which, func(t *testing.T) {
			d := testDeploy(t, h, io.Discard)
			if which == "response_timeout" {
				d.Ext["web"].Proxy.ResponseTimeout = new(120)
			} else {
				d.Ext["web"].Proxy.Buffering = &config.ProxyBuffering{Requests: new(true)}
			}
			cs, err := Compose{}.Diff(context.Background(), d)
			if err != nil {
				t.Fatal(err)
			}
			c := byKey(cs)["service web"]
			if c.Action != plan.ActionUpdate || !strings.Contains(strings.Join(c.Reasons, ","), "proxy settings changed") {
				t.Fatalf("change %+v", c)
			}
		})
	}
}

func TestDiffRejectsInvalidRetainedProxyHealthProbe(t *testing.T) {
	for _, tc := range []struct {
		field string
		value any
	}{
		{"health_port", 0}, {"health_port", 65536}, {"health_port", "bad"},
		{"health_timeout", "0s"}, {"health_timeout", ""}, {"health_timeout", "bad"},
		{"response_timeout", 0}, {"buffering", map[string]any{"memory": 0}},
	} {
		t.Run(tc.field+fmt.Sprint(tc.value), func(t *testing.T) {
			h, _, root := deployed(t)
			planPath := filepath.Join(root, "apps", "shop", "production", "current", "plan.json")
			saved, err := os.ReadFile(planPath)
			if err != nil {
				t.Fatal(err)
			}
			var ps []map[string]any
			if err = json.Unmarshal(saved, &ps); err != nil {
				t.Fatal(err)
			}
			for _, sp := range ps {
				if sp["name"] == "web" {
					sp["proxy"].(map[string]any)[tc.field] = tc.value
				}
			}
			invalid, err := json.Marshal(ps)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(planPath, invalid, 0600); err != nil {
				t.Fatal(err)
			}
			h.scripts = nil
			cs, err := Compose{}.Diff(context.Background(), testDeploy(t, h, io.Discard))
			if err == nil || !strings.Contains(err.Error(), tc.field) || len(cs) != 0 {
				t.Fatalf("invalid retained plan: changes %v, error %v", cs, err)
			}
			after, err := os.ReadFile(planPath)
			if err != nil || string(after) != string(invalid) {
				t.Fatal("Diff rewrote retained plan")
			}
			for _, forbidden := range []string{"docker run", "docker stop", "docker rm", "kamal-proxy' 'deploy", "kamal-proxy' 'remove", "docker compose"} {
				if strings.Contains(h.all(), forbidden) {
					t.Fatalf("Diff mutated runtime: %s", h.all())
				}
			}
		})
	}
}

func TestDiffAllowsMissingAndLegacyProxyHealthPlan(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			h, _, root := deployed(t)
			if missing {
				if err := os.Remove(filepath.Join(root, "apps", "shop", "production", "current", "plan.json")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := (Compose{}).Diff(context.Background(), testDeploy(t, h, io.Discard)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDiffRefreshUsesServiceRolloutActions(t *testing.T) {
	h, _, _ := deployed(t)
	d := testDeploy(t, h, io.Discard)
	d.Refreshed = true
	d.Built = []string{"web", "db", "cloudflared"} // Proxied, Stateful, and plain built Services.
	changes, err := Compose{}.Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	m := byKey(changes)
	for _, tc := range []struct {
		name     string
		action   plan.Action
		downtime bool
	}{
		{"web", plan.ActionUpdate, false}, {"db", plan.ActionReplace, true}, {"cloudflared", plan.ActionReplace, true},
	} {
		got := m["service "+tc.name]
		if got.Action != tc.action || got.Downtime != tc.downtime || !strings.Contains(strings.Join(got.Reasons, " "), "refresh") {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
	d.Built = []string{"web"}
	changes, err = Compose{}.Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"db", "cloudflared"} {
		if got := byKey(changes)["service "+name]; got.Action != plan.ActionNoop {
			t.Errorf("image-only Service changed: %+v", got)
		}
	}
}

func TestDiffTLSStagingRoute(t *testing.T) {
	h, _, _ := deployed(t)
	d := testDeploy(t, h, io.Discard)
	e := d.Ext["web"]
	e.Proxy.TLS = true
	e.Proxy.TLSStaging = true
	d.Ext["web"] = e
	cs, err := (Compose{}).Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	c := byKey(cs)["route shop-production-web"]
	if c.Action != plan.ActionUpdate || !strings.Contains(strings.Join(c.Reasons, " "), "tls_staging false → true") {
		t.Fatalf("%+v", c)
	}
}

func TestDiffReportsSimultaneousRouteChanges(t *testing.T) {
	h, _, _ := deployed(t)
	d := testDeploy(t, h, io.Discard)
	e := d.Ext["web"]
	e.Proxy.Hosts = []string{"new.example.com"}
	e.Proxy.TLS = true
	e.Proxy.TLSStaging = true
	d.Ext["web"] = e
	cs, err := (Compose{}).Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	c := byKey(cs)["route shop-production-web"]
	if c.Action != plan.ActionUpdate || len(c.Reasons) != 2 ||
		c.Reasons[0] != "hosts shop.example.com → new.example.com" ||
		c.Reasons[1] != "tls_staging false → true" {
		t.Fatalf("%+v", c)
	}
}

func TestDiffPathPrefixesAndStripPathPrefix(t *testing.T) {
	h, _, _ := deployed(t)

	// Explicit default path_prefixes ["/"] and strip_path_prefix: true produce no diff against legacy plan.
	d := testDeploy(t, h, io.Discard)
	stripTrue := true
	e := d.Ext["web"]
	e.Proxy.PathPrefixes = []string{"/"}
	e.Proxy.StripPathPrefix = &stripTrue
	d.Ext["web"] = e
	cs, err := (Compose{}).Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := byKey(cs)["route shop-production-web"]; ok {
		t.Fatalf("spurious route diff on default path/strip: %+v", c)
	}
	if c := byKey(cs)["service web"]; c.Action != plan.ActionNoop {
		t.Fatalf("spurious service diff on default path/strip: %+v", c)
	}

	// Changing path_prefixes and setting strip_path_prefix: false updates route and Service.
	stripFalse := false
	e = d.Ext["web"]
	e.Proxy.PathPrefixes = []string{"/v1", "/mcp"}
	e.Proxy.StripPathPrefix = &stripFalse
	d.Ext["web"] = e
	cs, err = (Compose{}).Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	rc := byKey(cs)["route shop-production-web"]
	if rc.Action != plan.ActionUpdate ||
		!strings.Contains(strings.Join(rc.Reasons, "; "), "paths / → /mcp,/v1") ||
		!strings.Contains(strings.Join(rc.Reasons, "; "), "strip_path_prefix true → false") {
		t.Fatalf("unexpected route diff: %+v", rc)
	}
	if sc := byKey(cs)["service web"]; sc.Action != plan.ActionUpdate || !strings.Contains(strings.Join(sc.Reasons, "; "), "proxy settings changed") {
		t.Fatalf("unexpected service diff: %+v", sc)
	}
}

func TestDiffProxyDriftRequiresForce(t *testing.T) {
	h, st, _ := deployed(t)
	// Simulate a running shared Proxy from an older Yoho release.
	st.proxyState = "olderhash|true|basecamp/kamal-proxy:v0.10.2"

	d := testDeploy(t, h, io.Discard)
	cs, err := (Compose{}).Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	pc := byKey(cs)["proxy yoho-proxy"]
	if pc.Action != plan.ActionNoop || pc.Downtime {
		t.Fatalf("proxy drift without ForceProxy should be noop, got %+v", pc)
	}
	if len(pc.Reasons) == 0 || !strings.Contains(pc.Reasons[0], "upgrade v0.10.2 -> ") {
		t.Fatalf("missing drift reason: %+v", pc)
	}
	if ws := ProxyDriftWarnings(cs); len(ws) != 1 || !strings.Contains(ws[0], "yoho-proxy") {
		t.Fatalf("ProxyDriftWarnings = %v", ws)
	}

	// With ForceProxy, Diff plans a replace with brief downtime.
	d.ForceProxy = true
	cs, err = (Compose{}).Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	pc = byKey(cs)["proxy yoho-proxy"]
	if pc.Action != plan.ActionReplace || !pc.Downtime || !strings.Contains(strings.Join(pc.Reasons, "; "), "upgrade v0.10.2 -> ") {
		t.Fatalf("proxy drift with ForceProxy should plan replace, got %+v", pc)
	}
	if ws := ProxyDriftWarnings(cs); len(ws) != 0 {
		t.Fatalf("no drift warning when ForceProxy is true, got %v", ws)
	}
}

func TestDiffAndOwnershipFailClosedOnStoppedProxy(t *testing.T) {
	h, st, _ := deployed(t)
	st.proxyState = "olderhash|false|basecamp/kamal-proxy:v0.10.4"
	st.routes = "STOPPED"

	d := testDeploy(t, h, io.Discard)
	if _, err := (Compose{}).Diff(context.Background(), d); !errors.Is(err, proxy.ErrProxyStopped) || !strings.Contains(err.Error(), "yoho proxy boot") {
		t.Fatalf("Diff on stopped proxy must fail closed with proxy boot hint, got %v", err)
	}
	plans := []servicePlan{{Name: "web", Replicas: 1, Proxy: &config.ServiceProxy{Hosts: []string{"shop.example.com"}, Port: 3000}}}
	if err := checkOwnership(context.Background(), h, d.App, d.Destination, plans); !errors.Is(err, proxy.ErrProxyStopped) {
		t.Fatalf("checkOwnership must fail closed on stopped proxy, got %v", err)
	}
}
