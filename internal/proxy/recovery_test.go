package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// TestRecoveryAfterFinalizeIsForwardOnly: once finalize began, the recorded
// Proxy may be gone, so recovery only goes forward. A stopped replacement is
// started and checked, never removed.
func TestRecoveryAfterFinalizeIsForwardOnly(t *testing.T) {
	for _, c := range opCases {
		for _, point := range []string{"finalize:begin", "finalize:done"} {
			for _, mode := range []string{"resume", "abort"} {
				t.Run(c.name+"/"+point+"/"+mode, func(t *testing.T) {
					if isolated(t) {
						return
					}
					state, host := newScriptEnv(t)
					dir := c.plant(t, state, host)
					writeFile(t, filepath.Join(dir, "kill"), point)
					if _, err := runOp(t, dir); err == nil {
						t.Fatal("not killed")
					}
					replacement := containerField(t, state, ContainerName, "id")
					writeFile(t, filepath.Join(state, "c", ContainerName, "running"), "false")
					if err := recoverWith(t, host, mode); err != nil {
						t.Fatal(switchDebug(err))
					}
					assertSettled(t, state, c, true)
					if got := containerField(t, state, ContainerName, "id"); got != replacement {
						t.Fatalf("recovery replaced the replacement %s with %s", replacement, got)
					}
					if got := journalOf(t, dir).Result; got != resultDone {
						t.Fatalf("result %s", got)
					}
				})
			}
		}
	}
}

// TestRecoveryAfterFinalizeKeepsAForeignProxy: after finalize, a yoho-proxy
// this operation did not start is left alone: needs_human, fence kept.
func TestRecoveryAfterFinalizeKeepsAForeignProxy(t *testing.T) {
	for _, c := range opCases {
		t.Run(c.name, func(t *testing.T) {
			if isolated(t) {
				return
			}
			state, host := newScriptEnv(t)
			dir := c.plant(t, state, host)
			writeFile(t, filepath.Join(dir, "kill"), "finalize:done")
			if _, err := runOp(t, dir); err == nil {
				t.Fatal("not killed")
			}
			writeFile(t, filepath.Join(state, "c", ContainerName, "switch"), "other")
			writeFile(t, filepath.Join(state, "c", ContainerName, "running"), "false")
			before := captureState(t, state)
			if err := recoverWith(t, host, "abort"); err == nil {
				t.Fatal("recovery accepted a foreign Proxy")
			}
			if got := journalOf(t, dir).Result; got != resultNeedsHuman || !fencePresent(t) {
				t.Fatalf("result %s, fence %v", got, fencePresent(t))
			}
			if after := captureState(t, state); !after.equal(before) {
				t.Fatalf("recovery changed the Server:\n%+v\n%+v", before, after)
			}
		})
	}
}

// TestUndoNeverRemovesTheOnlyProxy: when the Proxy a rollback would restore
// is gone, recovery deletes nothing and ends needs_human.
func TestUndoNeverRemovesTheOnlyProxy(t *testing.T) {
	for _, c := range opCases {
		t.Run(c.name, func(t *testing.T) {
			if isolated(t) {
				return
			}
			state, host := newScriptEnv(t)
			dir := c.plant(t, state, host)
			writeFile(t, filepath.Join(dir, "kill"), "ready:begin")
			if _, err := runOp(t, dir); err == nil {
				t.Fatal("not killed")
			}
			if err := os.RemoveAll(filepath.Join(state, "c", ContainerName+"-old")); err != nil {
				t.Fatal(err)
			}
			before := captureState(t, state)
			if err := recoverWith(t, host, "abort"); err == nil {
				t.Fatal("recovery reported success without the recorded Proxy")
			}
			if got := journalOf(t, dir).Result; got != resultNeedsHuman || !fencePresent(t) {
				t.Fatalf("result %s, fence %v", got, fencePresent(t))
			}
			if after := captureState(t, state); !after.equal(before) {
				t.Fatalf("recovery changed the Server:\n%+v\n%+v", before, after)
			}
		})
	}
}

// TestBootKilledAfterItsResultKeepsTheFenceAndDir: a boot whose run.sh dies
// after writing done but before releasing the fence is not finished. The
// caller keeps its directory and asks for --resume; the next boot settles it
// and leaves the other operation's directory alone.
func TestBootKilledAfterItsResultKeepsTheFenceAndDir(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{webSpec})
	writeFile(t, filepath.Join(state, "kill-at"), "result:done")
	err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
	if err == nil || !strings.Contains(err.Error(), "--resume") {
		t.Fatalf("a boot that still holds its fence reported %v", err)
	}
	if !fencePresent(t) {
		t.Fatal("the fence is gone")
	}
	dirs, _ := filepath.Glob(filepath.Join(release.Root, "proxy/caddy/boot/*"))
	if len(dirs) != 1 {
		t.Fatalf("the operation directory was not kept: %v", dirs)
	}
	if _, err := os.Stat(filepath.Join(dirs[0], "recover.sh")); err != nil {
		t.Fatal(err)
	}
	if err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming()}); err != nil {
		t.Fatal(switchDebug(err))
	}
	if _, err := os.Stat(filepath.Join(dirs[0], "journal")); err != nil {
		t.Fatalf("another boot deleted the operation's directory: %v", err)
	}
	assertBooted(t, state, []string{"web"}, dirs...)
}

// TestStoppedProxyStartHonorsTheFence: starting a stopped, matching Proxy is
// a change like any other: under the lock, refused while a switch runs.
func TestStoppedProxyStartHonorsTheFence(t *testing.T) {
	for _, kind := range []Kind{KindKamal, KindCaddy} {
		t.Run(string(kind), func(t *testing.T) {
			if isolated(t) {
				return
			}
			state, host := newScriptEnv(t)
			cfg := config.ProxyConfig{Kind: string(kind)}
			if err := BootWith(context.Background(), host, cfg, io.Discard, BootOptions{Recreate: true, Timing: testTiming(), SkipNetwork: true}); err != nil {
				t.Fatal(switchDebug(err))
			}
			writeFile(t, filepath.Join(state, "c", ContainerName, "running"), "false")
			writeFile(t, switchingPath(), "id=abcabc\nkind=caddy\nlive=kamal-proxy\nop=switch\n")
			err := BootWith(context.Background(), host, cfg, io.Discard, BootOptions{Recreate: true, Timing: testTiming(), SkipNetwork: true})
			if !errors.Is(err, ErrProxySwitching) {
				t.Fatalf("err %v", err)
			}
			if containerField(t, state, ContainerName, "running") != "false" {
				t.Fatal("the Proxy was started during a switch")
			}
		})
	}
}

// TestKamalRecreateRollsBackAFailedAttach: a recreated kamal-proxy that cannot
// join a scoped network is rolled back to the recorded one, and a retry does
// not report success while the network is missing.
func TestKamalRecreateRollsBackAFailedAttach(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	boot := func(cfg config.ProxyConfig) error {
		return BootWith(context.Background(), host, cfg, io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
	}
	if err := boot(config.ProxyConfig{}); err != nil {
		t.Fatal(switchDebug(err))
	}
	oldID := containerField(t, state, ContainerName, "id")
	oldHash := containerField(t, state, ContainerName, "hash")
	writeFile(t, filepath.Join(state, "nets", "appnet"), "1")
	writeFile(t, filepath.Join(state, "connect-fail"), "1")
	metrics := config.ProxyConfig{Metrics: true}
	if err := boot(metrics); err == nil {
		t.Fatal("a recreate without its scoped network succeeded")
	}
	if containerField(t, state, ContainerName, "id") != oldID || containerField(t, state, ContainerName, "hash") != oldHash ||
		containerField(t, state, ContainerName, "running") != "true" || fencePresent(t) {
		t.Fatal("the recorded kamal-proxy was not restored")
	}
	if got := containers(t, state); !slices.Equal(got, []string{ContainerName}) {
		t.Fatalf("containers %v", got)
	}
	if err := boot(metrics); err == nil {
		t.Fatal("a retry succeeded while the scoped network is still missing")
	}
	if err := os.Remove(filepath.Join(state, "connect-fail")); err != nil {
		t.Fatal(err)
	}
	if err := boot(metrics); err != nil {
		t.Fatal(switchDebug(err))
	}
	if nets := containerField(t, state, ContainerName, "nets"); !strings.Contains(nets, "appnet") {
		t.Fatalf("nets %q", nets)
	}
	if containerField(t, state, ContainerName, "hash") == oldHash {
		t.Fatal("not recreated")
	}
}

// TestMatchingProxyJoinsMissingNetworks: a Proxy whose configuration matches
// is only left alone once it is on every scoped network; joining one that
// fails is an error, not success.
func TestMatchingProxyJoinsMissingNetworks(t *testing.T) {
	for _, kind := range []Kind{KindKamal, KindCaddy} {
		t.Run(string(kind), func(t *testing.T) {
			if isolated(t) {
				return
			}
			state, host := newScriptEnv(t)
			cfg := config.ProxyConfig{Kind: string(kind)}
			boot := func() error {
				return BootWith(context.Background(), host, cfg, io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
			}
			if err := boot(); err != nil {
				t.Fatal(switchDebug(err))
			}
			id := containerField(t, state, ContainerName, "id")
			writeFile(t, filepath.Join(state, "nets", "appnet"), "1")
			writeFile(t, filepath.Join(state, "connect-fail"), "1")
			if err := boot(); err == nil {
				t.Fatal("success while the Proxy is off a scoped network")
			}
			if err := os.Remove(filepath.Join(state, "connect-fail")); err != nil {
				t.Fatal(err)
			}
			if err := boot(); err != nil {
				t.Fatal(switchDebug(err))
			}
			if nets := containerField(t, state, ContainerName, "nets"); !strings.Contains(nets, "appnet") {
				t.Fatalf("nets %q", nets)
			}
			if containerField(t, state, ContainerName, "id") != id {
				t.Fatal("a matching Proxy was recreated")
			}
			if err := boot(); err != nil {
				t.Fatalf("an already attached Proxy failed: %v", err)
			}
		})
	}
}

// TestBootKeepsALiveUncommittedGeneration: a deploy that reloaded the next
// generation into Caddy during the pre-proxy-reboot Hook, and died before it
// moved current, is serving traffic. The boot must not delete it: it refuses,
// reconciles and renders on top of it.
func TestBootKeepsALiveUncommittedGeneration(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{webSpec})
	api := RouteSpec{Name: "api", Targets: []string{"api:80"}, Options: webSpec.Options}
	api.Options.Hosts = []string{"api.test"}
	hook := func(_ context.Context, name string) error {
		if name != "pre-proxy-reboot" {
			return nil
		}
		settings := Settings{HTTPPort: 80, HTTPSPort: 443}
		routes := []RouteSpec{api, webSpec}
		body, err := Render(settings, routes)
		if err != nil {
			return err
		}
		st, err := jsonMarshal(caddyState{Generation: 2, Settings: settings, Routes: routes})
		if err != nil {
			return err
		}
		gen := filepath.Join(release.Root, "proxy/caddy/gen/0000000002")
		writeFile(t, filepath.Join(gen, "caddy.json"), string(body))
		writeFile(t, filepath.Join(gen, "state.json"), string(st))
		writeFile(t, filepath.Join(state, "c", ContainerName, "admin"), string(body))
		return nil
	}
	if err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming(), OnReboot: hook}); err != nil {
		t.Fatal(switchDebug(err))
	}
	assertBooted(t, state, []string{"api", "web"})
}

// TestTerminalResultWithTheFenceHeldProvesTheReplacement: run.sh died after
// writing done and before releasing the fence, and the replacement then
// stopped. Recovery starts it and checks it answers before it releases the
// fence; a replacement that is not this operation's keeps the fence.
func TestTerminalResultWithTheFenceHeldProvesTheReplacement(t *testing.T) {
	for _, c := range opCases {
		for _, foreign := range []bool{false, true} {
			t.Run(c.name+map[bool]string{false: "/own", true: "/foreign"}[foreign], func(t *testing.T) {
				if isolated(t) {
					return
				}
				state, host := newScriptEnv(t)
				dir := c.plant(t, state, host)
				writeFile(t, filepath.Join(dir, "kill"), "result:done")
				if _, err := runOp(t, dir); err == nil {
					t.Fatal("not killed")
				}
				writeFile(t, filepath.Join(state, "c", ContainerName, "running"), "false")
				if foreign {
					writeFile(t, filepath.Join(state, "c", ContainerName, "switch"), "other")
					if err := recoverWith(t, host, "resume"); err == nil || !fencePresent(t) {
						t.Fatalf("a foreign replacement released the fence: %v", err)
					}
					if containerField(t, state, ContainerName, "running") != "false" {
						t.Fatal("recovery started a container it does not own")
					}
					return
				}
				if err := recoverWith(t, host, "resume"); err != nil {
					t.Fatal(switchDebug(err))
				}
				assertSettled(t, state, c, true)
			})
		}
	}
}

// TestNetworkNamesAreNotPatterns: app.prod is a different network from
// app-prod; being on one must not count as being on the other.
func TestNetworkNamesAreNotPatterns(t *testing.T) {
	for _, kind := range []Kind{KindKamal, KindCaddy} {
		t.Run(string(kind), func(t *testing.T) {
			if isolated(t) {
				return
			}
			state, host := newScriptEnv(t)
			cfg := config.ProxyConfig{Kind: string(kind)}
			boot := func() error {
				return BootWith(context.Background(), host, cfg, io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
			}
			if err := boot(); err != nil {
				t.Fatal(switchDebug(err))
			}
			writeFile(t, filepath.Join(state, "c", ContainerName, "nets"), "yoho\napp-prod\n")
			writeFile(t, filepath.Join(state, "nets", "app.prod"), "1")
			if err := boot(); err != nil {
				t.Fatal(switchDebug(err))
			}
			nets := strings.Split(containerField(t, state, ContainerName, "nets"), "\n")
			if !slices.Contains(nets, "app.prod") {
				t.Fatalf("app.prod was not joined: %v", nets)
			}
		})
	}
}

// writeNextGen writes generation 2 with routes and makes Caddy serve it, as
// a deploy that reloaded and died before it moved current leaves things.
func writeNextGen(t *testing.T, state string, routes []RouteSpec) {
	t.Helper()
	settings := Settings{HTTPPort: 80, HTTPSPort: 443}
	body, err := Render(settings, routes)
	if err != nil {
		t.Fatal(err)
	}
	st, err := jsonMarshal(caddyState{Generation: 2, Settings: settings, Routes: routes})
	if err != nil {
		t.Fatal(err)
	}
	gen := filepath.Join(release.Root, "proxy/caddy/gen/0000000002")
	writeFile(t, filepath.Join(gen, "caddy.json"), string(body))
	writeFile(t, filepath.Join(gen, "state.json"), string(st))
	writeFile(t, filepath.Join(state, "c", ContainerName, "admin"), string(body))
}

// TestBootRefusesWhenTheLiveGenerationIsUnknown: the admin API of a running
// Caddy does not answer, so what it serves cannot be proved. After a bounded
// wait the boot fails closed, with or without a newer generation: it keeps
// every generation and does not touch the Proxy.
func TestBootRefusesWhenTheLiveGenerationIsUnknown(t *testing.T) {
	for _, newer := range []bool{true, false} {
		t.Run(map[bool]string{true: "newer", false: "none-newer"}[newer], func(t *testing.T) {
			if isolated(t) {
				return
			}
			state, host := newScriptEnv(t)
			putRunningCaddy(t, state, []RouteSpec{webSpec})
			setContainerID(t, state, ContainerName, "old-id")
			if newer {
				api := RouteSpec{Name: "api", Targets: []string{"api:80"}, Options: webSpec.Options}
				api.Options.Hosts = []string{"api.test"}
				writeNextGen(t, state, []RouteSpec{api, webSpec})
			}
			writeFile(t, filepath.Join(state, "admin-down"), "old-id")
			err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
			if !errors.Is(err, ErrProxyGenerationUnknown) || !strings.Contains(err.Error(), "yoho proxy boot") {
				t.Fatalf("a boot that cannot tell the live generation went ahead: %v", err)
			}
			if newer {
				if _, serr := os.Stat(filepath.Join(release.Root, "proxy/caddy/gen/0000000002/caddy.json")); serr != nil {
					t.Fatalf("a possibly live generation was deleted: %v", serr)
				}
			}
			if currentGen(t) != "0000000001" {
				t.Fatal("the refused boot moved current")
			}
			if containerField(t, state, ContainerName, "id") != "old-id" || fencePresent(t) {
				t.Fatal("the refused boot changed the Proxy")
			}
		})
	}
}

// TestMalformedCurrentIsRerendered: current/caddy.json is broken but
// state.json is good and Caddy serves its render. The classifier renders the
// stored state again instead of reloading the broken file, and a next
// generation that matches live wins over the parse error.
func TestMalformedCurrentIsRerendered(t *testing.T) {
	st := caddyState{Settings: Settings{HTTPPort: 80, HTTPSPort: 443}, Routes: []RouteSpec{webSpec}}
	live, err := Render(st.Settings, st.Routes)
	if err != nil {
		t.Fatal(err)
	}
	nextState, _ := jsonMarshal(caddyState{Generation: 2, Settings: st.Settings})
	if got := classifyCurrent(snapshot{Status: "running", Kind: KindCaddy, Gen: 1, State: st, Live: live, Caddy: []byte("not json"), Newer: []genFiles{{Gen: 2, Caddy: live, State: nextState}}}); got.Action != reconcilePromote {
		t.Fatalf("live equals the next generation: %v, want promote", got.Action)
	}
	if got := classifyCurrent(snapshot{Status: "running", Kind: KindCaddy, Gen: 1, State: st, Live: live, Caddy: []byte("not json")}); got.Action != reconcileRerender {
		t.Fatalf("malformed current: %v, want rerender", got.Action)
	}
}

func TestBootRepairsAMalformedCurrent(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{webSpec})
	writeFile(t, filepath.Join(release.Root, "proxy/caddy/gen/0000000001/caddy.json"), "not json\n")
	if err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming()}); err != nil {
		t.Fatal(switchDebug(err))
	}
	assertBooted(t, state, []string{"web"})
}

// plantKamalFirstBoot uploads a first kamal-proxy boot: nothing is live.
func plantKamalFirstBoot(t *testing.T, state string, host *remote.Local) string {
	t.Helper()
	writeRoute(t, state, "web", "a.test", "web:80")
	args := runArgs(config.ProxyConfig{})
	r := newBootRun(KindKamal, os.Stderr, BootOptions{Recreate: true, Timing: testTiming()})
	p, err := r.kamalPlan(liveProxy{Kind: KindKamal}, args, configHash(args), Image(config.ProxyConfig{}))
	if err != nil {
		t.Fatal(err)
	}
	if err := uploadOp(context.Background(), host, p.dir, p.files); err != nil {
		t.Fatal(err)
	}
	return p.dir
}

func journalDirections(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(readFile(t, filepath.Join(dir, "journal")), "\n") {
		if v, ok := strings.CutPrefix(line, "direction="); ok {
			out = append(out, v)
		}
	}
	return out
}

// TestRecoveryDirectionIsSticky: for every kill point, recovery runs with
// the restart failing once, then again with the fault cleared (and the other
// mode). The direction decided first never changes, and exactly the Proxy
// that direction promises remains.
func TestRecoveryDirectionIsSticky(t *testing.T) {
	cases := append(slices.Clone(opCases), opCase{name: "kamal-first-boot", plant: plantKamalFirstBoot, from: KindKamal, to: KindKamal, fromGen: "none", toGen: "none"})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			steps := plannedSteps(t, c.plant)
			var points []string
			for _, s := range steps {
				points = append(points, s+":begin", s+":done")
			}
			points = append(points, "result:done")
			for _, point := range points {
				t.Run(point, func(t *testing.T) {
					if isolated(t) {
						return
					}
					state, host := newScriptEnv(t)
					dir := c.plant(t, state, host)
					firstBoot := !slices.Contains(steps, "stop_old")
					writeFile(t, filepath.Join(dir, "kill"), point)
					if _, err := runOp(t, dir); err == nil {
						t.Fatal("not killed")
					}
					if !fencePresent(t) {
						return // killed before it owned anything
					}
					if slices.Contains(containers(t, state), ContainerName) {
						writeFile(t, filepath.Join(state, "c", ContainerName, "running"), "false")
					}
					writeFile(t, filepath.Join(state, "start-fail"), "1")
					_ = recoverWith(t, host, "resume")
					first := journalDirections(t, dir)
					if err := os.Remove(filepath.Join(state, "start-fail")); err != nil {
						t.Fatal(err)
					}
					if fencePresent(t) {
						if err := recoverWith(t, host, "abort"); err != nil {
							t.Fatal(switchDebug(err))
						}
					}
					all := journalDirections(t, dir)
					if len(first) == 0 || len(all) == 0 {
						t.Fatalf("no direction recorded:\n%s", readFile(t, filepath.Join(dir, "journal")))
					}
					for _, d := range all {
						if d != all[0] {
							t.Fatalf("direction changed %v:\n%s", all, readFile(t, filepath.Join(dir, "journal")))
						}
					}
					if fencePresent(t) {
						t.Fatal("fence stayed")
					}
					got := containers(t, state)
					if all[0] == "backward" && firstBoot {
						if len(got) != 0 {
							t.Fatalf("a rolled-back first boot left %v", got)
						}
						return
					}
					if !slices.Equal(got, []string{ContainerName}) {
						t.Fatalf("containers %v, want only %s", got, ContainerName)
					}
					if all[0] == "forward" && containerField(t, state, ContainerName, "running") != "true" {
						t.Fatal("the replacement is not running")
					}
				})
			}
		})
	}
}

// invalidCurrents are current/caddy.json contents reconcile must treat as an
// invalid current config, exactly like each other.
func currentInputs(t *testing.T) map[string][]byte {
	t.Helper()
	valid, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{webSpec})
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{
		"empty":      {},
		"whitespace": []byte(" \n\t\n"),
		"trailing":   []byte("{}garbage"),
		"array":      []byte("[]"),
		"null":       []byte("null"),
		"truncated":  valid[:len(valid)/2],
		"valid":      valid,
	}
}

// TestClassifyOverCurrentInputs: a next generation that matches live is
// promoted whatever current holds; an invalid current whose state.json
// renders to the live config is re-rendered; any other live config is
// Unknown.
func TestClassifyOverCurrentInputs(t *testing.T) {
	st := caddyState{Settings: Settings{HTTPPort: 80, HTTPSPort: 443}, Routes: []RouteSpec{webSpec}}
	rendered, err := Render(st.Settings, st.Routes)
	if err != nil {
		t.Fatal(err)
	}
	live, err := Render(st.Settings, []RouteSpec{webSpec, {Name: "api", Targets: []string{"api:80"}}})
	if err != nil {
		t.Fatal(err)
	}
	nextState, _ := jsonMarshal(caddyState{Generation: 2, Settings: st.Settings})
	other := []byte(`{"apps":{"other":{}}}`)
	for name, cur := range currentInputs(t) {
		for _, liveIs := range []string{"next", "render", "other"} {
			l := map[string][]byte{"next": live, "render": rendered, "other": other}[liveIs]
			got := classifyCurrent(snapshot{Status: "running", Kind: KindCaddy, Gen: 1, State: st, Live: l, Caddy: cur, Newer: []genFiles{{Gen: 2, Caddy: live, State: nextState}}}).Action
			var want reconcileAction
			switch {
			case liveIs == "next":
				want = reconcilePromote
			case liveIs == "other":
				want = reconcileUnknown
			case name == "valid":
				want = reconcileOk
			default:
				want = reconcileRerender
			}
			if got != want {
				t.Errorf("current %s, live %s: %v, want %v", name, liveIs, got, want)
			}
		}
	}
	for _, bad := range []string{"", " ", "{}garbage", "[]", "null", `{"a":`, "{} {}"} {
		if _, err := canonicalJSON([]byte(bad)); err == nil {
			t.Errorf("canonicalJSON accepted %q", bad)
		}
	}
}

// assertServing checks current is a valid config with the named routes and
// that the running Caddy serves exactly it.
func assertServing(t *testing.T, state string, names []string) {
	t.Helper()
	if fencePresent(t) {
		t.Fatal("fence stayed")
	}
	cfg := readFile(t, filepath.Join(release.Root, "proxy/caddy/current/caddy.json"))
	if _, err := parseConfigObject([]byte(cfg)); err != nil {
		t.Fatalf("current is still invalid: %v", err)
	}
	if containerField(t, state, ContainerName, "running") != "true" || containerField(t, state, ContainerName, "admin") != strings.TrimSpace(cfg) {
		t.Fatal("caddy does not serve current")
	}
	st, err := decodeState([]byte(readFile(t, filepath.Join(release.Root, "proxy/caddy/current/state.json"))))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, rt := range st.Routes {
		got = append(got, rt.Name)
	}
	slices.Sort(got)
	if !slices.Equal(got, names) {
		t.Fatalf("routes %v, want %v", got, names)
	}
}

// TestBootOverCurrentInputs: for every current/caddy.json content, with and
// without a live next generation, every entry point that reads current
// (a recreating boot, a same-settings boot, List and upgrade) keeps the live
// generation's routes (promoting it) and repairs an invalid current before
// it reports success.
func TestBootOverCurrentInputs(t *testing.T) {
	sameCfg := config.ProxyConfig{Kind: "caddy"}
	entries := map[string]func(context.Context, remote.Host) error{
		"boot-recreate": func(ctx context.Context, host remote.Host) error {
			return BootWith(ctx, host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
		},
		"boot-same": func(ctx context.Context, host remote.Host) error {
			return BootWith(ctx, host, sameCfg, io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
		},
		// What a deploy step that changes routes runs: List only reads, so
		// the repair is explicit before it.
		"repair-list": func(ctx context.Context, host remote.Host) error {
			if err := RepairCurrent(ctx, host); err != nil {
				return err
			}
			_, err := List(ctx, host)
			return err
		},
		"upgrade": func(ctx context.Context, host remote.Host) error {
			_, err := Upgrade(ctx, host, sameCfg, io.Discard, UpgradeOptions{Interval: time.Millisecond, Timeout: time.Second, Timing: testTiming()})
			return err
		},
	}
	for entry, run := range entries {
		for name := range currentInputs(t) {
			for _, nextLive := range []bool{true, false} {
				t.Run(entry+"/"+name+map[bool]string{true: "/next-live", false: "/no-next"}[nextLive], func(t *testing.T) {
					if isolated(t) {
						return
					}
					state, host := newScriptEnv(t)
					putRunningCaddy(t, state, []RouteSpec{webSpec})
					label := configHash(caddyRunArgs(sameCfg))
					if entry == "upgrade" {
						label = "abc" // a different image: upgrade recreates
					}
					writeFile(t, filepath.Join(state, "c", ContainerName, "hash"), label)
					writeFile(t, filepath.Join(state, "c", ContainerName, "nets"), "yoho\n")
					want := []string{"web"}
					if nextLive {
						api := RouteSpec{Name: "api", Targets: []string{"api:80"}, Options: webSpec.Options}
						api.Options.Hosts = []string{"api.test"}
						writeNextGen(t, state, []RouteSpec{api, webSpec})
						want = []string{"api", "web"}
					}
					writeFile(t, filepath.Join(release.Root, "proxy/caddy/gen/0000000001/caddy.json"), string(currentInputs(t)[name]))
					if err := run(context.Background(), host); err != nil {
						t.Fatal(switchDebug(err))
					}
					if entry == "boot-recreate" {
						assertBooted(t, state, want)
						return
					}
					assertServing(t, state, want)
				})
			}
		}
	}
}

// TestInterruptedFirstBootRetries: a first boot killed while staging leaves
// only gen/0000000001.tmp. That is Yoho's own staging, not a generation, so
// the next boot removes it under the lock and installs gen 1.
func TestInterruptedFirstBootRetries(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	stage := filepath.Join(release.Root, "proxy/caddy/gen/0000000001.tmp")
	writeFile(t, filepath.Join(stage, "caddy.json"), "{\"apps\":")
	if err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming()}); err != nil {
		t.Fatal(switchDebug(err))
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("the staging directory was kept: %v", err)
	}
	if currentGen(t) != "0000000001" {
		t.Fatalf("current is %s", currentGen(t))
	}
	assertBooted(t, state, nil)
}

// TestRetriedFirstInstallNumbersItsState: a first install that was rolled
// back left gen/.next at 2 and no generation. The retry installs gen 2, and
// its state.json says 2: the number is fixed before the state is written.
func TestRetriedFirstInstallNumbersItsState(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	writeFile(t, filepath.Join(release.Root, "proxy/caddy/gen/.next"), "2\n")
	if err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming()}); err != nil {
		t.Fatal(switchDebug(err))
	}
	if currentGen(t) != "0000000002" {
		t.Fatalf("current is %s, want 0000000002", currentGen(t))
	}
	var st caddyState
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(release.Root, "proxy/caddy/gen/0000000002/state.json"))), &st); err != nil {
		t.Fatal(err)
	}
	if st.Generation != 2 {
		t.Fatalf("gen 2's state.json says generation %d", st.Generation)
	}
	assertBooted(t, state, nil)
}
