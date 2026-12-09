package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/hooks"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

func TestLock(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	h := &remote.Local{}
	lock, err := AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "alice", Version: "v1", Command: "deploy"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "bob"})
	var le *LockedError
	if !errors.As(err, &le) || le.Holder.Performer != "alice" || !strings.Contains(err.Error(), "alice (deploy v1)") {
		t.Fatalf("second acquire: %v", err)
	}
	// Other Destinations are independent.
	l2, err := AcquireLock(ctx, h, "shop", "staging", LockInfo{Performer: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	_ = l2.Unlock(ctx)
	if err := lock.Unlock(ctx); err != nil {
		t.Fatal(err)
	}
	l3, err := AcquireLock(ctx, h, "shop", "production", LockInfo{Performer: "bob"})
	if err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	_ = l3.Unlock(ctx)
}

// respond simulates docker for a deploy where web has one running container.
func respond(proxyErr error) func(string) (string, error) {
	return func(s string) (string, error) {
		switch {
		case strings.Contains(s, "{{.LoggingDriver}}"):
			return "json-file", nil
		case strings.Contains(s, "kamal-proxy' 'deploy"):
			return "", proxyErr
		case strings.Contains(s, "'--scale'"):
			return "old1\nnew1", nil
		case strings.Contains(s, "'ps' '-q' 'web'") && strings.Contains(s, "status=$(docker inspect"):
			return "old1", nil
		case strings.Contains(s, "{{.Name}}"):
			return "/yoho-shop-production-web-3", nil
		case strings.Contains(s, `{{.Label "yoho.app"}}`):
			return "shop|production\nshop|production", nil
		case strings.Contains(s, "docker ps -a --filter"):
			return "old1 web\nnew1 web\nw9 worker", nil
		case strings.Contains(s, "kamal-proxy-config"), strings.Contains(s, "docker container inspect"):
			return "", nil
		}
		return "", nil
	}
}

// indexOf returns the position of the first recorded script containing sub.
func indexOf(t *testing.T, scripts []string, sub string) int {
	t.Helper()
	for i, s := range scripts {
		if strings.Contains(s, sub) {
			return i
		}
	}
	t.Fatalf("no script contains %q", sub)
	return -1
}

func TestDeployEndToEnd(t *testing.T) {
	root := withRoot(t)
	ctx := context.Background()
	h := &dockerHost{local: &remote.Local{}, respond: respond(nil)}
	var out bytes.Buffer
	var hooks []string
	d := testDeploy(t, h, &out)
	// scriptsAt is how many docker scripts ran before each Hook.
	scriptsAt := map[string]int{}
	d.Hook = func(_ context.Context, name string, env map[string]string) error {
		hooks = append(hooks, name+":"+env["YOHO_SERVICE_VERSION"]+":"+env["YOHO_HOSTS"]+":"+env["YOHO_LOCK"])
		h.mu.Lock()
		scriptsAt[name] = len(h.scripts)
		h.mu.Unlock()
		return nil
	}

	rel, err := Compose{}.Deploy(ctx, d)
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out.String(), h.all())
	}
	if rel.Status != "deployed" || rel.SecretsGeneration == "" || rel.Images["web"] != "shop-web:v1" {
		t.Errorf("release %+v", rel)
	}
	if a := rel.Secrets["web/SECRET_KEY_BASE"]; a.Ref != "op://vault/shop/skb" || len(a.Fingerprint) != 16 {
		t.Errorf("audit %+v", a)
	}
	if a := rel.Secrets["web/DATABASE_PASSWORD"]; a.Ref != "generated" {
		t.Errorf("generated audit %+v", a)
	}
	if got, want := strings.Join(hooks, ","), "pre-deploy:shop@v1:203.0.113.10:true,pre-app-boot:shop@v1:203.0.113.10:true,post-app-boot:shop@v1:203.0.113.10:true,post-deploy:shop@v1:203.0.113.10:true"; got != want {
		t.Errorf("hooks\n got %s\nwant %s", got, want)
	}
	// pre-app-boot runs after the Proxy boot, before any container starts;
	// post-app-boot after the cutover.
	h.mu.Lock()
	scripts := slices.Clone(h.scripts)
	h.mu.Unlock()
	before, after := strings.Join(scripts[:scriptsAt["pre-app-boot"]], "\n"), strings.Join(scripts[scriptsAt["pre-app-boot"]:scriptsAt["post-app-boot"]], "\n")
	if !strings.Contains(before, "kamal-proxy") || strings.Contains(before, "'up'") || strings.Contains(before, "'run' '--rm'") {
		t.Errorf("before pre-app-boot:\n%s", before)
	}
	if !strings.Contains(after, "'run' '--rm'") || !strings.Contains(after, "kamal-proxy' 'deploy") {
		t.Errorf("between pre-app-boot and post-app-boot:\n%s", after)
	}

	// Command order: proxy boot, deps, release command, one plain up for
	// the independent cloudflared and db, scale, health, proxy switch, remove
	// old, orphans.
	s := h.scripts
	order := []string{
		"docker network create yoho",
		"'up' '-d' '--no-recreate' 'db'",
		"'ps' '--all' '-q' 'db'",
		"'run' '--rm' '--no-deps' '-T' 'web' 'bin/rails' 'db:migrate'",
		"'up' '-d' '--no-deps' 'cloudflared' 'db'",
		"case \"$status\" in exited|dead|created)",
		"'up' '-d' '--no-deps' '--no-recreate' '--scale' 'web=2' 'web'",
		"set -- 'new1'",
		"'kamal-proxy' 'deploy' 'shop-production-web' '--target' 'yoho-shop-production-web-3:3000' '--host' 'shop.example.com' '--health-check-path' '/up' '--deploy-timeout' '30s' '--drain-timeout' '30s'",
		"docker stop 'old1'",
		"docker stop 'w9'",
	}
	last := -1
	for _, sub := range order {
		i := indexOf(t, s, sub)
		if i <= last {
			t.Errorf("%q out of order (at %d, previous step at %d)\n%s", sub, i, last, h.all())
		}
		last = i
	}
	// Compose arguments are quoted; the Proxy's run.sh uses awk -v, which
	// removes nothing.
	if all := h.all(); strings.Contains(all, "'down'") || strings.Contains(all, "'-v'") || strings.Contains(all, "--volumes") || strings.Contains(all, "volume rm") || strings.Contains(all, "rm -v ") {
		t.Error("must never run compose down / remove volumes")
	}
	if !strings.Contains(s[0], "-p' 'yoho-shop-production' '--project-directory'") && !strings.Contains(h.all(), "'-p' 'yoho-shop-production'") {
		t.Error("compose project name not used")
	}

	appDir := filepath.Join(root, "apps", "shop", "production")
	cur, err := os.Readlink(filepath.Join(appDir, "current"))
	if err != nil || cur != "releases/v1" {
		t.Errorf("current -> %q, %v", cur, err)
	}
	compose, err := os.ReadFile(filepath.Join(appDir, "releases", "v1", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{webSecret, "tunnel-TOKEN"} {
		if bytes.Contains(compose, []byte(secret)) {
			t.Error("compose.yaml on the Server contains a secret value")
		}
	}
	pg, err := os.ReadFile(filepath.Join(appDir, "generated", "POSTGRES_PASSWORD"))
	if err != nil || len(pg) != 32 {
		t.Fatalf("generated secret: %q %v", pg, err)
	}
	web, _ := os.ReadFile(filepath.Join(appDir, "secrets", rel.SecretsGeneration, "web", "DATABASE_PASSWORD"))
	if !bytes.Equal(web, pg) {
		t.Error("web did not receive the generated db password")
	}
	if _, err := os.Stat(filepath.Join(appDir, "lock")); !errors.Is(err, os.ErrNotExist) {
		t.Error("lock not released")
	}
	if strings.Contains(out.String(), webSecret) || !strings.Contains(out.String(), "[primary] ") {
		t.Errorf("progress output: %s", out.String())
	}
	// Time after the route switch must land on a labeled line, not the hook.
	progress := out.String()
	switching := strings.Index(progress, "switching proxy route")
	switched := strings.Index(progress, "switched proxy route shop-production-web")
	routes := strings.Index(progress, "checking proxy routes")
	releases := strings.Index(progress, "checking old releases")
	images := strings.Index(progress, "checking unused images")
	if switching < 0 || switched < switching || routes < switched || releases < routes || images < releases {
		t.Errorf("post-cutover progress order:\n%s", progress)
	}

	rels, err := Compose{}.Releases(ctx, d)
	if err != nil || len(rels) != 1 || rels[0].Version != "v1" {
		t.Errorf("releases %v %v", rels, err)
	}
}

func TestDeployProxyFailureKeepsOld(t *testing.T) {
	root := withRoot(t)
	h := &dockerHost{local: &remote.Local{}, respond: respond(errors.New("target failed to become healthy"))}
	var out bytes.Buffer
	d := testDeploy(t, h, &out)
	_, err := Compose{}.Deploy(context.Background(), d)
	if err == nil {
		t.Fatal("want error")
	}
	all := h.all()
	if !strings.Contains(all, "docker rm -f 'new1'") {
		t.Errorf("new container not removed:\n%s", all)
	}
	if strings.Contains(all, "docker stop 'old1'") {
		t.Error("old container must keep serving")
	}
	appDir := filepath.Join(root, "apps", "shop", "production")
	b, err := os.ReadFile(filepath.Join(appDir, "releases", "v1", "release.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rel release.Release
	_ = json.Unmarshal(b, &rel)
	if rel.Status != "failed" {
		t.Errorf("status %q", rel.Status)
	}
	if _, err := os.Lstat(filepath.Join(appDir, "current")); !errors.Is(err, os.ErrNotExist) {
		t.Error("current must not move on failure")
	}
	if _, err := os.Stat(filepath.Join(appDir, "lock")); !errors.Is(err, os.ErrNotExist) {
		t.Error("lock not released after failure")
	}
}

func TestPreAppBootFailureAborts(t *testing.T) {
	withRoot(t)
	h := &dockerHost{local: &remote.Local{}, respond: respond(nil)}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pre-app-boot"), []byte("#!/bin/sh\nexit 4\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := testDeploy(t, h, nil)
	d.Hook = hooks.New(dir, nil, nil)
	_, err := Compose{}.Deploy(context.Background(), d)
	if err == nil || !strings.Contains(err.Error(), "hook pre-app-boot failed (exit 4)") {
		t.Fatalf("err = %v", err)
	}
	if all := h.all(); strings.Contains(all, "'run' '--rm'") || strings.Contains(all, "kamal-proxy' 'deploy") {
		t.Error("no container may start after a failed pre-app-boot")
	}
}

func TestReleaseCommandFailureAborts(t *testing.T) {
	withRoot(t)
	h := &dockerHost{local: &remote.Local{}}
	h.respond = func(s string) (string, error) {
		if strings.Contains(s, "'run' '--rm'") {
			return "", &remote.ExitError{Host: "s1", Code: 1, Stderr: "migration failed"}
		}
		return respond(nil)(s)
	}
	d := testDeploy(t, h, nil)
	progress := map[string]string{}
	d.OnService = func(_ context.Context, name, state string) { progress[name] = state }
	_, err := Compose{}.Deploy(context.Background(), d)
	if len(progress) != len(d.Project.Services) {
		t.Fatalf("unattempted Services omitted: %v", progress)
	}
	for name, state := range progress {
		if state != "unchanged" {
			t.Errorf("prerequisite %s counted as %s", name, state)
		}
	}
	if err == nil || !strings.Contains(err.Error(), "release command") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(h.all(), "--scale") || strings.Contains(h.all(), "kamal-proxy' 'deploy") {
		t.Error("cutover must not start after a failed release command")
	}
}

func TestDeployLocked(t *testing.T) {
	withRoot(t)
	h := &dockerHost{local: &remote.Local{}}
	lock, err := AcquireLock(context.Background(), h, "shop", "production", LockInfo{Performer: "carol"})
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock(context.Background())
	_, err = Compose{}.Deploy(context.Background(), testDeploy(t, h, nil))
	if err == nil || !strings.Contains(err.Error(), "carol") {
		t.Fatalf("err = %v", err)
	}
	if h.all() != "" {
		t.Error("no docker commands while locked")
	}
}

func TestFirstDeployNoOldContainers(t *testing.T) {
	withRoot(t)
	h := &dockerHost{local: &remote.Local{}}
	h.respond = func(s string) (string, error) {
		switch {
		case strings.Contains(s, "'--scale'"):
			return "new1", nil
		case strings.Contains(s, "'ps' '-q' 'web'") && strings.Contains(s, "status=$(docker inspect"):
			return "", nil
		}
		return respond(nil)(s)
	}
	if _, err := (Compose{}).Deploy(context.Background(), testDeploy(t, h, nil)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.all(), "'--scale' 'web=1'") || strings.Contains(h.all(), "docker stop 'old1'") {
		t.Errorf("first deploy:\n%s", h.all())
	}
}

func TestRollbackAndPrune(t *testing.T) {
	t.Setenv("CLICOLOR_FORCE", "1")
	root := withRoot(t)
	ctx := context.Background()
	h := &dockerHost{local: &remote.Local{}, respond: respond(nil)}
	clock := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	oldNow := now
	now = func() time.Time { clock = clock.Add(time.Minute); return clock }
	t.Cleanup(func() { now = oldNow })

	var gens []string
	for _, v := range []string{"v1", "v2", "v3"} {
		d := testDeploy(t, h, nil)
		d.Version = v
		rel, err := Compose{}.Deploy(ctx, d)
		if err != nil {
			t.Fatal(err)
		}
		gens = append(gens, rel.SecretsGeneration)
	}
	appDir := filepath.Join(root, "apps", "shop", "production")
	// RetainReleases = 2: v1 and its secrets generation are pruned.
	if _, err := os.Stat(filepath.Join(appDir, "releases", "v1")); !errors.Is(err, os.ErrNotExist) {
		t.Error("v1 should be pruned")
	}
	if _, err := os.Stat(filepath.Join(appDir, "secrets", gens[0])); !errors.Is(err, os.ErrNotExist) {
		t.Error("v1 secrets generation should be pruned")
	}
	if _, err := os.Stat(filepath.Join(appDir, "secrets", gens[1])); err != nil {
		t.Error("v2 secrets generation must be kept")
	}

	h.scripts = nil
	d := testDeploy(t, h, nil)
	if _, err := (Compose{}).Rollback(ctx, d, "v1"); err == nil {
		t.Error("rollback to a pruned release must fail")
	}
	var hooks []string
	d.Hook = func(_ context.Context, name string, env map[string]string) error {
		hooks = append(hooks, name+":"+env["YOHO_SERVICE_VERSION"]+":"+env["YOHO_LOCK"])
		return nil
	}
	rel, err := Compose{}.Rollback(ctx, d, "v2")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(hooks, ","), "pre-deploy:shop@v2:true,pre-app-boot:shop@v2:true,post-app-boot:shop@v2:true,post-deploy:shop@v2:true"; got != want {
		t.Errorf("rollback hooks\n got %s\nwant %s", got, want)
	}
	if rel.Version != "v2" || rel.Status != "deployed" {
		t.Errorf("rollback release %+v", rel)
	}
	all := h.all()
	if strings.Contains(all, "'run' '--rm'") {
		t.Error("rollback must not run release commands")
	}
	if !strings.Contains(all, filepath.Join(appDir, "releases", "v2", "compose.yaml")) || !strings.Contains(all, "kamal-proxy' 'deploy") {
		t.Errorf("rollback cutover:\n%s", all)
	}
	if cur, _ := os.Readlink(filepath.Join(appDir, "current")); cur != "releases/v2" {
		t.Errorf("current -> %s", cur)
	}
	rels, _ := Compose{}.Releases(ctx, d)
	if len(rels) != 2 || rels[0].Version != "v2" || rels[1].Version != "v3" || rels[1].Status != "rolled_back" {
		t.Errorf("releases after rollback: %+v", rels)
	}
}

func TestProxyHealthProbeSavedRollback(t *testing.T) {
	withRoot(t)

	h := &dockerHost{local: &remote.Local{}, respond: respond(nil)}
	d := testDeploy(t, h, nil)
	d.RetainReleases = 5
	ctx := context.Background()
	port, timeout := 9090, "750ms"
	d.Ext["web"].Proxy.HealthPort = &port
	d.Ext["web"].Proxy.HealthTimeout = &timeout
	d.Ext["web"].Proxy.DeployTimeout = 47
	d.Ext["web"].Proxy.DrainTimeout = 19
	if _, err := (Compose{}).Deploy(ctx, d); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"'--health-check-port' '9090'", "'--health-check-timeout' '750ms'", "'--deploy-timeout' '47s'", "'--drain-timeout' '19s'", "'--target' 'yoho-shop-production-web-3:3000'"} {
		if !strings.Contains(h.all(), s) {
			t.Fatalf("missing %s in %s", s, h.all())
		}
	}
	planPath := filepath.Join(release.Dir("shop", "production", "v1"), "plan.json")
	saved, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(saved, []byte(`"health_port": 9090`)) && !bytes.Contains(saved, []byte(`"health_port":9090`)) {
		t.Fatalf("saved plan %s", saved)
	}
	if !bytes.Contains(saved, []byte(`"health_timeout"`)) {
		t.Fatalf("saved timeout missing: %s", saved)
	}
	port2, timeout2 := 9191, "2s"
	d.Version = "v2"
	d.Ext["web"].Proxy.HealthPort = &port2
	d.Ext["web"].Proxy.HealthTimeout = &timeout2
	d.Ext["web"].Proxy.DeployTimeout = 55
	d.Ext["web"].Proxy.DrainTimeout = 21
	if _, err := (Compose{}).Deploy(ctx, d); err != nil {
		t.Fatal(err)
	}
	h.scripts = nil
	if _, err := (Compose{}).Rollback(ctx, d, "v1"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"'--health-check-port' '9090'", "'--health-check-timeout' '750ms'", "'--deploy-timeout' '47s'", "'--drain-timeout' '19s'"} {
		if !strings.Contains(h.all(), s) {
			t.Fatalf("rollback lost %s: %s", s, h.all())
		}
	}
	if strings.Contains(h.all(), "'9191'") || strings.Contains(h.all(), "'2s'") {
		t.Fatalf("rollback used today's probe settings: %s", h.all())
	}
	// Simulate a Release written before HTTP probe settings existed.
	var raw []map[string]any
	if err := json.Unmarshal(saved, &raw); err != nil {
		t.Fatal(err)
	}
	for _, svc := range raw {
		if p, ok := svc["proxy"].(map[string]any); ok {
			delete(p, "health_port")
			delete(p, "health_timeout")
		}
	}
	legacy, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(planPath, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	h.scripts = nil
	if _, err := (Compose{}).Rollback(ctx, d, "v1"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h.all(), "--health-check-port") || strings.Contains(h.all(), "--health-check-timeout") {
		t.Fatalf("legacy probe defaults overridden: %s", h.all())
	}
	for _, s := range []string{"'--deploy-timeout' '47s'", "'--drain-timeout' '19s'"} {
		if !strings.Contains(h.all(), s) {
			t.Fatalf("legacy lost %s", s)
		}
	}
}

func TestDeployRestartOnlyAffectedServices(t *testing.T) {
	withRoot(t)
	ctx := context.Background()
	h := &dockerHost{local: &remote.Local{}, respond: respond(nil)}
	var out bytes.Buffer
	d := testDeploy(t, h, &out)
	first, err := (Compose{}).Deploy(ctx, d)
	if err != nil {
		t.Fatalf("first deploy: %v\n%s", err, out.String())
	}
	rotated := "rotated-secret-value-ABC"
	d.ServiceSecrets["web"]["SECRET_KEY_BASE"] = rotated
	// secrets rotate refuses on any non-secret drift; a value change alone
	// must not look like one.
	changes, err := Compose{}.Diff(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range changes {
		for _, r := range ch.Reasons {
			if strings.HasPrefix(r, "config changed") || r == "proxy settings changed" {
				t.Fatalf("secret change shows as drift: %+v", ch)
			}
		}
	}
	d.Restart = []string{"web"}
	stale := *first
	stale.SecretsGeneration = "OLD"
	d.RestartFrom = &stale
	if _, err := (Compose{}).Deploy(ctx, d); err == nil || !strings.Contains(err.Error(), "changed since secrets were compared") {
		t.Fatalf("stale base: %v", err)
	}
	d.RestartFrom = first
	h.scripts = nil
	out.Reset()
	rel, err := Compose{}.Deploy(ctx, d)
	if err != nil {
		t.Fatalf("rotate deploy: %v\n%s\n%s", err, out.String(), h.all())
	}
	if rel.Status != "deployed" || rel.SecretsGeneration == "" {
		t.Fatalf("release %+v", rel)
	}
	second := h.all()
	if !strings.Contains(second, "'--scale' 'web=2' 'web'") {
		t.Fatalf("web not restarted:\n%s", second)
	}
	for _, leaked := range []string{
		"'up' '-d' '--no-deps' 'cloudflared' 'db'",
		"'up' '-d' '--no-recreate' 'db'",
		"db:migrate",
		"'up' '-d' '--no-deps' 'cloudflared'",
		"'up' '-d' '--no-deps' 'db'",
	} {
		if strings.Contains(second, leaked) {
			t.Fatalf("unaffected Service or release command ran (%s):\n%s", leaked, second)
		}
	}
	progress := out.String()
	if strings.Contains(progress, rotated) || strings.Contains(progress, webSecret) || strings.Contains(progress, tunnelSecret) {
		t.Fatalf("secret value in output:\n%s", progress)
	}
}

func TestProxyPathPrefixesSavedRollback(t *testing.T) {
	withRoot(t)

	h := &dockerHost{local: &remote.Local{}, respond: respond(nil)}
	d := testDeploy(t, h, nil)
	d.RetainReleases = 5
	ctx := context.Background()
	stripFalse := false
	d.Ext["web"].Proxy.PathPrefixes = []string{"/v1", "/healthz", "/mcp"}
	d.Ext["web"].Proxy.StripPathPrefix = &stripFalse
	if _, err := (Compose{}).Deploy(ctx, d); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"'--path-prefix' '/v1'", "'--path-prefix' '/healthz'", "'--path-prefix' '/mcp'", "'--strip-path-prefix=false'"} {
		if !strings.Contains(h.all(), s) {
			t.Fatalf("missing %s in %s", s, h.all())
		}
	}
	d.Version = "v2"
	d.Ext["web"].Proxy.PathPrefixes = []string{"/v2"}
	d.Ext["web"].Proxy.StripPathPrefix = nil
	if _, err := (Compose{}).Deploy(ctx, d); err != nil {
		t.Fatal(err)
	}
	h.scripts = nil
	if _, err := (Compose{}).Rollback(ctx, d, "v1"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"'--path-prefix' '/v1'", "'--path-prefix' '/healthz'", "'--path-prefix' '/mcp'", "'--strip-path-prefix=false'"} {
		if !strings.Contains(h.all(), s) {
			t.Fatalf("rollback lost %s: %s", s, h.all())
		}
	}
	if strings.Contains(h.all(), "'/v2'") {
		t.Fatalf("rollback used v2 path prefix: %s", h.all())
	}
}
