package swarm

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

func TestDiffFirstDeploy(t *testing.T) {
	withRoot(t)
	h := newFake(newSim())
	d := testDeploy(t, h, nil)
	changes, err := Runtime{}.Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if stringsContainDocker(h, "stack deploy") {
		t.Fatal("diff must not deploy")
	}
	got := changeKeys(changes)
	want := []string{
		"proxy yoho-proxy create proxy container yoho-proxy is missing",
		"service cloudflared create",
		"service db create will be generated",
		"service web create will be generated",
		"service worker create",
		"route shop-production-web create",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestDiffComparesCurrent(t *testing.T) {
	withRoot(t)
	sim := newSim()
	h := newFake(sim)
	d := testDeploy(t, h, nil)
	key := bytesKey()
	writeHMAC(t, key)
	const generated = "generated-db-password"
	writeGenerated(t, "POSTGRES_PASSWORD", generated)
	svc, pending, err := mergeSecrets(d, map[string]string{"POSTGRES_PASSWORD": generated})
	if err != nil || len(pending) != 0 {
		t.Fatalf("merge %v %v", pending, err)
	}
	c, err := compile(d, compileInput{
		PinHost: "node-1", GenerationDir: release.SecretsDir(d.App, d.Destination, "20260101T000000Z-v1"),
		SvcSecrets: svc, HMACKey: key,
	})
	if err != nil {
		t.Fatal(err)
	}
	putCurrent(t, c.YAML)
	liveAll(sim)

	ctx := context.Background()
	changes, err := Runtime{}.Diff(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range changes {
		if ch.Action != plan.ActionNoop {
			t.Fatalf("expected noop, got %+v\nall %v", ch, changeKeys(changes))
		}
	}
	if routeChanges(changes) != 0 {
		t.Fatalf("unexpected routes %v", changeKeys(changes))
	}

	db := d.Project.Services["db"]
	db.Image = "postgres:18"
	d.Project.Services["db"] = db
	worker := d.Project.Services["worker"]
	worker.Image = "shop-worker:v1"
	d.Project.Services["worker"] = worker
	d.ServiceSecrets["web"]["SECRET_KEY_BASE"] = "rotated-secret-value"
	delete(d.Project.Services, "cloudflared")
	delete(d.Ext, "cloudflared")

	changes, err = Runtime{}.Diff(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]plan.Change{}
	for _, ch := range changes {
		by[ch.Kind+"/"+ch.Name] = ch
	}
	if by["service/db"].Action != plan.ActionReplace || !by["service/db"].Downtime || !reflect.DeepEqual(by["service/db"].Reasons, []string{"image postgres:17 → postgres:18"}) {
		t.Errorf("db %+v", by["service/db"])
	}
	if by["service/worker"].Action != plan.ActionUpdate || !reflect.DeepEqual(by["service/worker"].Reasons, []string{"image shop-web:v1 → shop-worker:v1"}) {
		t.Errorf("worker %+v", by["service/worker"])
	}
	if by["service/web"].Action != plan.ActionUpdate || !reflect.DeepEqual(by["service/web"].Reasons, []string{"secrets changed"}) {
		t.Errorf("web %+v", by["service/web"])
	}
	if by["service/cloudflared"].Action != plan.ActionDelete {
		t.Errorf("cloudflared %+v", by["service/cloudflared"])
	}
	if by["service/worker"].Downtime {
		t.Error("worker update has no downtime")
	}

	d.Ext["web"] = config.ServiceExt{
		Secrets: d.Ext["web"].Secrets, ReleaseCommand: d.Ext["web"].ReleaseCommand,
	}
	changes, err = Runtime{}.Diff(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	var deleted bool
	for _, ch := range changes {
		if ch.Kind == "route" && ch.Name == "shop-production-web" && ch.Action == plan.ActionDelete {
			deleted = true
		}
	}
	if !deleted {
		t.Fatalf("route not removed: %v", changeKeys(changes))
	}

	os.Remove(filepath.Join(release.AppDir("shop", "production"), "generated", "POSTGRES_PASSWORD"))
	changes, err = Runtime{}.Diff(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	by = map[string]plan.Change{}
	for _, ch := range changes {
		by[ch.Kind+"/"+ch.Name] = ch
	}
	if by["service/db"].Action != plan.ActionReplace || !contains(by["service/db"].Reasons, "will be generated") {
		t.Errorf("pending db %+v", by["service/db"])
	}
}

func TestRegistryAuth(t *testing.T) {
	local := stackPlan{Services: []servicePlan{{Image: "shop-web:v1"}, {Image: "cloudflare/cloudflared:latest"}}}
	if registryAuth(&plan.Deploy{}, local) {
		t.Fatal("local images")
	}
	if !registryAuth(&plan.Deploy{Registry: &config.Registry{Server: "ghcr.io", Username: "me"}}, local) {
		t.Fatal("configured registry")
	}
	local.Services[0].Image = "ghcr.io/acme/shop:v1"
	if !registryAuth(&plan.Deploy{}, local) {
		t.Fatal("registry-looking image")
	}
}

func bytesKey() []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = 0x2a
	}
	return k
}

func writeHMAC(t *testing.T, key []byte) {
	t.Helper()
	dir := release.AppDir("shop", "production")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hmac.key"), []byte(hex.EncodeToString(key)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeGenerated(t *testing.T, name, value string) {
	t.Helper()
	dir := filepath.Join(release.AppDir("shop", "production"), "generated")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func putCurrent(t *testing.T, yaml []byte) {
	t.Helper()
	dir := release.Dir("shop", "production", "v1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), yaml, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(release.AppDir("shop", "production"), "current")
	_ = os.Remove(link)
	if err := os.Symlink("releases/v1", link); err != nil {
		t.Fatal(err)
	}
}

func changeKeys(cs []plan.Change) []string {
	var out []string
	for _, c := range cs {
		s := c.Kind + " " + c.Name + " " + string(c.Action)
		if len(c.Reasons) > 0 {
			s += " " + c.Reasons[0]
		}
		out = append(out, s)
	}
	return out
}

func routeChanges(cs []plan.Change) int {
	n := 0
	for _, c := range cs {
		if c.Kind == "route" {
			n++
		}
	}
	return n
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func stringsContainDocker(h *fakeHost, sub string) bool {
	return indexOf(h, sub) >= 0
}

func TestSwarmDiffProxyDriftAndForce(t *testing.T) {
	d, sim := currentFixture(t)
	liveAll(sim)
	sim.mu.Lock()
	sim.proxyState = "olderhash|true|basecamp/kamal-proxy:v0.10.2"
	sim.mu.Unlock()

	cs, err := Runtime{}.Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	var pc *plan.Change
	for i := range cs {
		if cs[i].Kind == "proxy" {
			pc = &cs[i]
		}
	}
	if pc == nil || pc.Action != plan.ActionNoop || pc.Downtime || len(pc.Reasons) == 0 {
		t.Fatalf("without ForceProxy want proxy noop drift, got %+v", pc)
	}

	d.ForceProxy = true
	cs, err = Runtime{}.Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	pc = nil
	for i := range cs {
		if cs[i].Kind == "proxy" {
			pc = &cs[i]
		}
	}
	if pc == nil || pc.Action != plan.ActionReplace || !pc.Downtime {
		t.Fatalf("with ForceProxy want proxy replace with downtime, got %+v", pc)
	}
}

func TestSwarmDiffStaleBridgeAndZeroReplicaProxy(t *testing.T) {
	d, sim := currentFixture(t)
	liveAll(sim)

	// Scale proxied web to 0: swarmNeedsProxy still matches stackPlan.needsProxy.
	zero := 0
	web := d.Project.Services["web"]
	web.Deploy = &types.DeployConfig{Replicas: &zero}
	d.Project.Services["web"] = web
	sim.mu.Lock()
	sim.proxyState = "olderhash|true|basecamp/kamal-proxy:v0.10.2"
	sim.mu.Unlock()
	d.ForceProxy = true
	cs, err := Runtime{}.Diff(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	foundReplace := false
	for _, c := range cs {
		if c.Kind == "proxy" && c.Action == plan.ActionReplace && c.Downtime {
			foundReplace = true
		}
	}
	if !foundReplace {
		t.Fatalf("zero-replica proxied App with --force must plan proxy replace, got %+v", cs)
	}

	// Manager non-overlay network is rejected even with --force (matching bootProxy).
	dMgr, simMgr := currentFixture(t)
	liveAll(simMgr)
	prevMgr := dMgr.Servers[0].Host.(*fakeHost).respond
	dMgr.Servers[0].Host.(*fakeHost).respond = func(s string) (string, error) {
		if strings.Contains(s, "{{.Driver}}|{{.Scope}}|{{.Attachable}}") {
			return "bridge|local|false", &remote.ExitError{Code: 3}
		}
		return prevMgr(s)
	}
	dMgr.ForceProxy = true
	if _, err := (Runtime{}).Diff(context.Background(), dMgr); err == nil || !strings.Contains(err.Error(), "not an attachable overlay") {
		t.Fatalf("manager non-overlay network must fail planning even with --force, got %v", err)
	}

	// Worker stale node-local bridge with attached proxy: refused without
	// --force, planned as replace with downtime when --force is set.
	d2, sim2 := currentFixture(t)
	liveAll(sim2)
	worker := newFake(sim2)
	worker.name = "worker-1"
	prevWorker := worker.respond
	worker.respond = func(s string) (string, error) {
		if strings.Contains(s, "docker network inspect") && strings.Contains(s, "{{.Driver}}|{{.Scope}}") && !strings.Contains(s, "{{.Attachable}}") {
			return "bridge|local", &remote.ExitError{Code: 4}
		}
		return prevWorker(s)
	}
	d2.Servers = append(d2.Servers, plan.NamedHost{Name: "worker-1", Host: worker})
	if _, err := (Runtime{}).Diff(context.Background(), d2); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("worker stale bridge without --force must fail planning with --force hint, got %v", err)
	}
	d2.ForceProxy = true
	cs, err = Runtime{}.Diff(context.Background(), d2)
	if err != nil {
		t.Fatalf("worker stale bridge with --force: %v", err)
	}
	foundStale := false
	for _, c := range cs {
		if c.Kind == "proxy" && c.Server == "worker-1" && c.Action == plan.ActionReplace && c.Downtime && strings.Contains(strings.Join(c.Reasons, "; "), "node-local docker network") {
			foundStale = true
		}
	}
	if !foundStale {
		t.Fatalf("worker stale bridge with --force must plan proxy replace, got %+v", cs)
	}
}
