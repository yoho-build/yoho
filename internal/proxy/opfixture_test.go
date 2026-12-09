package proxy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/proxy/spec"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// webSpec is the one route most operation tests carry.
var webSpec = RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func setContainerID(t *testing.T, state, name, id string) {
	t.Helper()
	writeFile(t, filepath.Join(state, "c", name, "id"), id)
}

// plantK2C uploads a kamal-proxy -> Caddy switch with id abcabc and returns its
// directory. The live kamal-proxy has id old-id and serves web.
func plantK2C(t *testing.T, state string, host *remote.Local) string {
	t.Helper()
	putContainer(t, state, ContainerName, "")
	setContainerID(t, state, ContainerName, "old-id")
	writeRoute(t, state, "web", "a.test", "web:80")
	return plantSwitch(t, host, KindCaddy, func(string) (RouteSpec, error) { return webSpec, nil })
}

// plantC2K uploads a Caddy -> kamal-proxy switch with id abcabc. The live Caddy
// has id old-id and serves web from generation 1.
func plantC2K(t *testing.T, state string, host *remote.Local) string {
	t.Helper()
	putRunningCaddy(t, state, []RouteSpec{webSpec})
	setContainerID(t, state, ContainerName, "old-id")
	return plantSwitch(t, host, KindKamal, nil)
}

func plantSwitch(t *testing.T, host *remote.Local, to Kind, lookup func(string) (RouteSpec, error)) string {
	t.Helper()
	ctx := context.Background()
	snap, err := readSwitchSnapshot(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	specs := snap.specs
	if lookup != nil {
		if specs, err = specsForSnapshot(snap.routes, lookup); err != nil {
			t.Fatal(err)
		}
	}
	cfg := SwitchConfig(config.ProxyConfig{}, to)
	if to == KindKamal {
		if err := loadRetained(ctx, host, Image(cfg), &snap, false); err != nil {
			t.Fatal(err)
		}
	}
	files, err := buildSwitchBundle(ctx, host, "abcabc", snap, specs, cfg, false, *testTiming())
	if err != nil {
		t.Fatal(err)
	}
	if err := uploadOp(ctx, host, switchDir("abcabc"), files); err != nil {
		t.Fatal(err)
	}
	return switchDir("abcabc")
}

// plantBoot uploads a Caddy boot that recreates the live Caddy (id old-id,
// generation 1, route web) with https_port 8443, and returns its directory.
func plantBoot(t *testing.T, state string, host *remote.Local) string {
	t.Helper()
	putRunningCaddy(t, state, []RouteSpec{webSpec})
	setContainerID(t, state, ContainerName, "old-id")
	return planBootOp(t, host)
}

// testTiming keeps every wait short. Readiness retries without sleeping, so a
// check that never passes still fails after ReadyTries attempts; probes keep
// a real window so a probe that fails is retried, as in production.
func testTiming() *OpTiming {
	return &OpTiming{
		LockWait:     30,
		ReadyTries:   30,
		ReadySleep:   0,
		Verify:       3 * time.Second,
		ProbeSleep:   1,
		Poll:         5 * time.Millisecond,
		BootDeadline: time.Minute,
		AdminWait:    time.Second,
		AdminPoll:    10 * time.Millisecond,
	}
}

func bootCfg() config.ProxyConfig {
	port := 8443
	return config.ProxyConfig{Kind: "caddy", HTTPSPort: &port}
}

// plantKamalBoot uploads a kamal-proxy boot that recreates the live
// kamal-proxy (id old-id, route web) with metrics on, and returns its
// directory.
func plantKamalBoot(t *testing.T, state string, host *remote.Local) string {
	t.Helper()
	putContainer(t, state, ContainerName, "")
	setContainerID(t, state, ContainerName, "old-id")
	writeRoute(t, state, "web", "a.test", "web:80")
	ctx := context.Background()
	live, err := readLiveProxy(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.ProxyConfig{Metrics: true}
	args := runArgs(cfg)
	r := newBootRun(KindKamal, os.Stderr, BootOptions{Timing: testTiming()})
	p, err := r.kamalPlan(live, args, configHash(args), Image(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if err := uploadOp(ctx, host, p.dir, p.files); err != nil {
		t.Fatal(err)
	}
	return p.dir
}

func planBootOp(t *testing.T, host *remote.Local) string {
	t.Helper()
	ctx := context.Background()
	cfg := bootCfg()
	args := caddyRunArgs(cfg)
	live, err := readLiveProxy(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := repairCurrent(ctx, host, "", *testTiming())
	if err != nil {
		t.Fatal(err)
	}
	b := &caddyBoot{bootRun: newBootRun(KindCaddy, os.Stderr, BootOptions{Timing: testTiming()}), cfg: cfg}
	p, err := b.plan(args, configHash(args), live.Label, live, snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := uploadOp(ctx, host, p.dir, p.files); err != nil {
		t.Fatal(err)
	}
	return p.dir
}

// runOp runs an operation's run.sh in the foreground, as start.sh would.
func runOp(t *testing.T, dir string) (string, error) {
	t.Helper()
	out, err := execSh(filepath.Join(dir, "run.sh"))
	return out, err
}

func journalOf(t *testing.T, dir string) opStatus {
	t.Helper()
	return parseJournal(readFile(t, filepath.Join(dir, "journal")))
}

func fencePresent(t *testing.T) bool {
	t.Helper()
	_, err := os.Stat(switchingPath())
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

// containers lists the fake docker's containers by name.
func containers(t *testing.T, state string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(state, "c"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func containerField(t *testing.T, state, name, field string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(state, "c", name, field))
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func currentGen(t *testing.T) string {
	t.Helper()
	target, err := os.Readlink(filepath.Join(release.Root, "proxy/caddy/current"))
	if err != nil {
		if os.IsNotExist(err) {
			return "none"
		}
		t.Fatal(err)
	}
	return filepath.Base(target)
}

func switchDebug(err error) string {
	var b strings.Builder
	b.WriteString(err.Error())
	for _, pattern := range []string{"proxy/switch/*", "proxy/caddy/boot/*"} {
		dirs, _ := filepath.Glob(filepath.Join(release.Root, pattern))
		for _, d := range dirs {
			journal, _ := os.ReadFile(filepath.Join(d, "journal"))
			log, _ := os.ReadFile(filepath.Join(d, "log"))
			b.WriteString("\n== " + d + "\n")
			b.Write(journal)
			b.WriteString("-- log\n")
			b.Write(log)
		}
	}
	return b.String()
}

func execSh(args ...string) (string, error) {
	out, err := exec.Command("sh", args...).CombinedOutput()
	return string(out), err
}

// generatedScripts returns every script a journaled operation uploads, for
// the three operations, plus the other Proxy scripts that touch state.
func generatedScripts(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{
		"lock":       proxyLockScript("/tmp/yoho data/proxy"),
		"digest-k":   sourceDigestCheck(KindKamal, "abc"),
		"digest-c":   sourceDigestCheck(KindCaddy, "abc"),
		"retained":   retainedDigestCheck(DefaultImage, "abc"),
		"list":       readonlyListScript(),
		"probe":      probeScript(5, 2),
		"compare":    compareScript(),
		"repair":     repairScript(snapshot{Gen: 1}, classification{Action: reconcilePromote, Target: 2}, "/tmp/live", ""),
		"attach":     attachAndVerifyScript(ContainerName, "/tmp/plan"),
		"network":    networkPlanScript("/tmp/plan", false),
		"bootcheck":  bootCheckStep("abc", "digest", "l", "img").Run,
		"bootcheck0": bootCheckStep("none", "digest", "l", "img").Run,
		"keep": (&bootRun{kind: KindCaddy, timing: *testTiming()}).keepScript(liveProxy{ID: "abc"}, "l", keepLocked{
			Cleanup: "rm -rf /tmp/stage; ",
			Body:    snapshotCAS(snapshotBody(), "digest", "rm -rf /tmp/stage; ") + keepInstallScript("/tmp/stage", 2, "rm -rf /tmp/stage; "),
			Ready:   caddyReadyCond(ContainerName, "m"),
			Verify:  "docker exec yoho-proxy curl -fsS localhost:2019/id/m >/dev/null\n",
		}),
	}
	for name, plant := range map[string]func(*testing.T, string, *remote.Local) string{
		"k2c":  plantK2C,
		"c2k":  plantC2K,
		"boot": plantBoot,
	} {
		state, host := newScriptEnv(t)
		dir := plant(t, state, host)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".sh") {
				out[name+"/"+e.Name()] = readFile(t, filepath.Join(dir, e.Name()))
			}
		}
	}
	return out
}
