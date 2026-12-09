package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/proxy/spec"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// mutatingScript matches shell that changes the Proxy, its routing or its
// files. Pulling an image is not routing and preflight may do it; a
// `docker run --rm` with a read-only volume only reads; removing a mktemp
// file is cleanup. The Server-state comparison catches any other write.
// A `command -v <tool>` presence check line only looks a tool up; it is
// removed before matching.
var toolCheck = regexp.MustCompile(`(?m)^command -v .*$`)

// mutatingScript matches writes. A shared lock (flock -s) is a read: the
// snapshot readers take it, so only exclusive flock forms count.
var mutatingScript = regexp.MustCompile(`docker (start|stop|rm|run -d|rename|kill|restart|network (connect|create|disconnect))\b|caddy reload|ln -sfn|\bmv |rm -rf|\bflock (-w [0-9]+ [^8]|-x|'|[0-9]+$)|kamal-proxy (deploy|remove)|setsid`)

// recordingLocal is remote.Local that records every script and every file
// write, so a test can prove a path only reads.
type recordingLocal struct {
	*remote.Local
	mu      sync.Mutex
	scripts []string
	writes  []string
}

func (r *recordingLocal) Run(ctx context.Context, c remote.Cmd) error {
	r.mu.Lock()
	r.scripts = append(r.scripts, c.Script)
	r.mu.Unlock()
	return r.Local.Run(ctx, c)
}

func (r *recordingLocal) Output(ctx context.Context, c remote.Cmd) (string, error) {
	r.mu.Lock()
	r.scripts = append(r.scripts, c.Script)
	r.mu.Unlock()
	return r.Local.Output(ctx, c)
}

func (r *recordingLocal) WriteFile(ctx context.Context, p string, b []byte, m os.FileMode, sudo bool) error {
	r.mu.Lock()
	r.writes = append(r.writes, p)
	r.mu.Unlock()
	return r.Local.WriteFile(ctx, p, b, m, sudo)
}

// caddyTree captures the generation directory, current and what Caddy serves.
func caddyTree(t *testing.T, state string) string {
	t.Helper()
	var b strings.Builder
	root := filepath.Join(release.Root, "proxy/caddy")
	target, _ := os.Readlink(filepath.Join(root, "current"))
	b.WriteString("current=" + target + "\n")
	_ = filepath.Walk(filepath.Join(root, "gen"), func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			body, _ := os.ReadFile(p)
			b.WriteString(p + "\n" + string(body) + "\n")
		}
		return nil
	})
	for _, f := range []string{"admin", "running", "id"} {
		b.WriteString(f + "=" + containerField(t, state, ContainerName, f) + "\n")
	}
	return b.String()
}

// classifierInput is one point of the classifier's input space: what
// current holds, what the admin API answers, whether Caddy runs, and
// whether a complete newer generation (N+1, api and web) exists.
type classifierInput struct {
	current string // valid, empty, malformed, missing, gen-1
	live    string // current, next, neither, down
	running bool
	newer   bool
	// special adds one hazard: partial-newer (gen 2 holds only caddy.json,
	// the N+1 render), list-fail (gen/ cannot be listed), flip (current
	// moves to gen 2 while a reader is mid-read), reuse (gen 2 was
	// allocated and rolled back: gen/.next is 3), absent-pending (no
	// container; gen 2, api and web, is proved by gen/.pending), or stale
	// (current is missing; gen 2 appears after the pre-lock read, so the
	// decision made from that read is stale).
	special string
}

func (in classifierInput) name() string {
	name := in.current + "_" + in.live + "_" + map[bool]string{true: "running", false: "stopped"}[in.running] + "_" + map[bool]string{true: "newer", false: "no-newer"}[in.newer]
	if in.special != "" {
		name += "_" + in.special
	}
	return name
}

func classifierInputs() []classifierInput {
	var out []classifierInput
	for _, cur := range []string{"valid", "empty", "malformed", "missing", "gen-1"} {
		for _, live := range []string{"current", "next", "neither", "down"} {
			for _, running := range []bool{true, false} {
				for _, newer := range []bool{true, false} {
					out = append(out, classifierInput{current: cur, live: live, running: running, newer: newer})
				}
			}
		}
	}
	for _, cur := range []string{"valid", "malformed"} {
		for _, running := range []bool{true, false} {
			for _, live := range []string{"current", "next"} {
				out = append(out, classifierInput{current: cur, live: live, running: running, special: "partial-newer"})
			}
			out = append(out, classifierInput{current: cur, live: "current", running: running, special: "list-fail"})
		}
	}
	return append(out,
		classifierInput{current: "valid", live: "next", running: true, newer: true, special: "flip"},
		classifierInput{current: "valid", live: "current", running: true, special: "reuse"},
		classifierInput{current: "valid", live: "current", special: "absent-pending"},
		classifierInput{current: "gen-1", live: "current", running: true, special: "stale"},
	)
}

var apiSpec = func() RouteSpec {
	api := RouteSpec{Name: "api", Targets: []string{"api:80"}, Options: webSpec.Options}
	api.Options.Hosts = []string{"api.test"}
	return api
}()

// setupInput builds in on a fresh fake Server. Generation 1 (current)
// routes web; Caddy's container id is cid.
func setupInput(t *testing.T, in classifierInput) (string, *remote.Local) {
	t.Helper()
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{webSpec})
	setContainerID(t, state, ContainerName, "cid")
	writeFile(t, filepath.Join(state, "c", ContainerName, "hash"), configHash(caddyRunArgs(config.ProxyConfig{Kind: "caddy"})))
	writeFile(t, filepath.Join(state, "c", ContainerName, "nets"), "yoho\n")
	gen1 := filepath.Join(release.Root, "proxy/caddy/gen/0000000001/caddy.json")
	cur := readFile(t, gen1)
	next, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{apiSpec, webSpec})
	if err != nil {
		t.Fatal(err)
	}
	if in.newer {
		writeNextGen(t, state, []RouteSpec{apiSpec, webSpec})
	}
	admin := filepath.Join(state, "c", ContainerName, "admin")
	switch in.live {
	case "current":
		writeFile(t, admin, cur)
	case "next":
		writeFile(t, admin, string(next))
	case "neither":
		writeFile(t, admin, `{"apps":{"other":{}}}`)
	case "down":
		writeFile(t, admin, cur)
		writeFile(t, filepath.Join(state, "admin-down"), "cid")
	}
	switch in.current {
	case "empty":
		writeFile(t, gen1, "")
	case "malformed":
		writeFile(t, gen1, cur[:len(cur)/2])
	case "missing":
		if err := os.Remove(gen1); err != nil {
			t.Fatal(err)
		}
	case "gen-1":
		if err := os.Remove(filepath.Join(release.Root, "proxy/caddy/current")); err != nil {
			t.Fatal(err)
		}
	}
	if !in.running {
		writeFile(t, filepath.Join(state, "c", ContainerName, "running"), "false")
	}
	switch in.special {
	case "partial-newer":
		writeFile(t, filepath.Join(release.Root, "proxy/caddy/gen/0000000002/caddy.json"), string(next))
	case "list-fail":
		gen := filepath.Join(release.Root, "proxy/caddy/gen")
		if err := os.Chmod(gen, 0o300); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(gen, 0o755) })
	case "flip":
		// The first read of a state.json moves current to gen 2, as a
		// writer that skipped the lock would between two lookups.
		catHook(t, state, "*/state.json", "ln -sfn gen/0000000002 "+remote.Quote(filepath.Join(release.Root, "proxy/caddy/current")))
	case "reuse":
		writeFile(t, filepath.Join(release.Root, "proxy/caddy/gen/.next"), "3\n")
	case "absent-pending":
		writeNextGen(t, state, []RouteSpec{apiSpec, webSpec})
		sum := sha256.Sum256([]byte(readFile(t, filepath.Join(release.Root, "proxy/caddy/gen/0000000002/caddy.json"))))
		writeFile(t, filepath.Join(release.Root, "proxy/caddy/gen/.pending"), "2\n"+hex.EncodeToString(sum[:])+"\n")
		writeFile(t, filepath.Join(release.Root, "proxy/caddy/gen/.next"), "3\n")
		if err := os.RemoveAll(filepath.Join(state, "c", ContainerName)); err != nil {
			t.Fatal(err)
		}
	case "stale":
		// gen 2 (api and web, not live) appears right after the first read
		// of gen 1, so a writer acting on that read would link past it.
		spare := filepath.Join(state, "spare-gen2")
		st, _ := jsonMarshal(caddyState{Generation: 2, Settings: Settings{HTTPPort: 80, HTTPSPort: 443}, Routes: []RouteSpec{apiSpec, webSpec}})
		writeFile(t, filepath.Join(spare, "caddy.json"), string(next))
		writeFile(t, filepath.Join(spare, "state.json"), string(st))
		catHook(t, state, "*/gen/0000000001/caddy.json", "cp -R "+remote.Quote(spare)+" "+remote.Quote(filepath.Join(release.Root, "proxy/caddy/gen/0000000002")))
	}
	return state, host
}

// catHook makes the fake Server's cat run action once, right after it
// first reads a file matching pattern: a writer that does not take the lock.
func catHook(t *testing.T, state, pattern, action string) {
	t.Helper()
	flag := filepath.Join(state, "cat-hook")
	writeFile(t, flag, "1")
	wrapper := "#!/bin/sh\n/bin/cat \"$@\"; rc=$?\ncase \"$1\" in " + pattern + ") if [ -f " + remote.Quote(flag) + " ]; then rm -f " + remote.Quote(flag) + "; " + action + "; fi;; esac\nexit $rc\n"
	bin := filepath.Join(filepath.Dir(state), "bin", "cat")
	writeFile(t, bin, wrapper)
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
}

// expectRead is the oracle for the read-only classification of in and the
// routes proved live.
func expectRead(in classifierInput) (reconcileAction, []string) {
	valid := in.current == "valid"
	switch in.special {
	case "list-fail", "stale":
		return reconcileUnknown, nil
	case "flip", "absent-pending":
		return reconcilePromote, []string{"api", "web"}
	case "reuse":
		return reconcileOk, []string{"web"}
	case "partial-newer":
		switch {
		case !in.running:
			return reconcileRefuseNewerKept, nil
		case in.live == "next":
			return reconcileUnknown, nil
		case valid:
			return reconcileOk, []string{"web"}
		}
		return reconcileRerender, []string{"web"}
	}
	switch {
	case in.current == "gen-1":
		return reconcileUnknown, nil
	case !in.running && in.newer:
		return reconcileRefuseNewerKept, nil
	case !in.running && valid:
		return reconcileOk, []string{"web"}
	case !in.running:
		return reconcileRerender, []string{"web"}
	case in.live == "down", in.live == "neither":
		return reconcileUnknown, nil
	case in.live == "next" && in.newer:
		return reconcilePromote, []string{"api", "web"}
	case in.live == "next":
		return reconcileUnknown, nil
	case valid:
		return reconcileOk, []string{"web"}
	}
	return reconcileRerender, []string{"web"}
}

// expectRepair is the oracle for a mutating caller: the routes current
// serves after the repair, or ok false when it must fail closed. A missing
// current is first relinked, only to the generation the live config (or,
// with Caddy stopped, the only generation) proves, and never past a newer
// generation.
func expectRepair(in classifierInput) ([]string, bool) {
	if in.special == "stale" {
		return nil, false
	}
	if in.current == "gen-1" {
		switch {
		case !in.running && !in.newer:
			return []string{"web"}, true
		case !in.running:
			return nil, false
		case in.live == "current" && !in.newer:
			return []string{"web"}, true
		case in.live == "next" && in.newer:
			return []string{"api", "web"}, true
		}
		return nil, false
	}
	action, routes := expectRead(in)
	if action == reconcileUnknown || action == reconcileRefuseNewerKept {
		return nil, false
	}
	return routes, true
}

func routeNames(routes []Route) []string {
	var out []string
	for _, rt := range routes {
		out = append(out, rt.Service)
	}
	slices.Sort(out)
	return out
}

// TestEveryCallerOverEveryClassifierInput runs every caller of the
// classifier over every input. Read-only callers (List, SourceSpecs,
// SwitchFinished, CheckSwitch, a switch dry run) never mutate, and on an
// input that proves nothing they fail: never Ok, never a route list from
// stored state. Mutating callers (repair, boot, a commit, upgrade, a real
// switch) either repair to the proved generation or fail closed with the
// Server unchanged.
func TestEveryCallerOverEveryClassifierInput(t *testing.T) {
	for _, in := range classifierInputs() {
		t.Run(in.name(), func(t *testing.T) {
			if isolated(t) {
				return
			}
			ctx := context.Background()
			action, want := expectRead(in)
			proven := action != reconcileUnknown && action != reconcileRefuseNewerKept
			t.Run("read-only", func(t *testing.T) {
				state, local := setupInput(t, in)
				before := caddyTree(t, state)
				host := &recordingLocal{Local: local}
				routes, lerr := List(ctx, host)
				if in.special == "absent-pending" || in.special == "stale" {
					// No container (List lists nothing), or a Server that a
					// lock-less writer changes: only the never-mutate rule.
					for _, s := range host.scripts {
						if m := mutatingScript.FindString(toolCheck.ReplaceAllString(s, "")); m != "" {
							t.Errorf("a read-only caller ran a mutating script (%q)", m)
						}
					}
					if in.special == "stale" && lerr == nil {
						t.Error("List succeeded with current missing")
					}
					return
				}
				if in.special == "flip" {
					// current moved mid-read: List must not mix gen 1's
					// state with gen 2's proof, and reports what serves.
					if lerr != nil || !slices.Equal(routeNames(routes), want) {
						t.Fatalf("List across a moving current = %v, %v; want %v", routeNames(routes), lerr, want)
					}
					for _, s := range host.scripts {
						if m := mutatingScript.FindString(toolCheck.ReplaceAllString(s, "")); m != "" {
							t.Errorf("List ran a mutating script (%q)", m)
						}
					}
					return
				}
				specs, serr := SourceSpecs(ctx, host)
				wantSpecs := []RouteSpec{webSpec}
				if len(want) == 2 {
					wantSpecs = []RouteSpec{apiSpec, webSpec}
				}
				finished, ferr := SwitchFinished(ctx, host, KindCaddy, wantSpecs)
				lookup := func(name string) (RouteSpec, error) {
					if name == "api" {
						return apiSpec, nil
					}
					return webSpec, nil
				}
				snap, _, cerr := CheckSwitch(ctx, host, SwitchOptions{Want: KindKamal, Lookup: lookup, Timing: testTiming()})
				_, _, derr := CheckSwitch(ctx, host, SwitchOptions{Want: KindKamal, Lookup: lookup, DryRun: true, Timing: testTiming()})
				var out bytes.Buffer
				rerr := Switch(ctx, host, SwitchOptions{Want: KindKamal, Lookup: lookup, DryRun: true, Out: &out, Timing: testTiming()})
				for _, s := range host.scripts {
					if strings.Contains(s, "docker pull") {
						continue
					}
					if m := mutatingScript.FindString(toolCheck.ReplaceAllString(s, "")); m != "" {
						t.Errorf("a read-only caller ran a mutating script (%q):\n%s", m, s)
					}
				}
				if len(host.writes) != 0 {
					t.Errorf("a read-only caller wrote files: %v", host.writes)
				}
				if after := caddyTree(t, state); after != before {
					t.Errorf("a read-only caller changed the Server:\n%s\n---\n%s", before, after)
				}
				if !in.running || !proven {
					// Nothing proved to serve: every reader fails (a stopped
					// Proxy only reports not finished).
					for name, err := range map[string]error{"List": lerr, "SourceSpecs": serr, "CheckSwitch": cerr, "CheckSwitch dry run": derr, "Switch dry run": rerr} {
						if err == nil {
							t.Errorf("%s succeeded (classification %v)", name, action)
						}
					}
					if len(routes) != 0 || len(specs) != 0 {
						t.Errorf("routes from stored state: %v %v", routes, specs)
					}
					if finished || (in.running && ferr == nil) {
						t.Errorf("SwitchFinished = %v, %v", finished, ferr)
					}
					if in.running && !errors.Is(lerr, ErrProxyGenerationUnknown) && action == reconcileUnknown {
						t.Errorf("List error does not name the unknown generation: %v", lerr)
					}
					return
				}
				if lerr != nil || !slices.Equal(routeNames(routes), want) {
					t.Errorf("List = %v, %v; want %v", routeNames(routes), lerr, want)
				}
				var specNames []string
				for _, sp := range specs {
					specNames = append(specNames, sp.Name)
				}
				slices.Sort(specNames)
				if serr != nil || !slices.Equal(specNames, want) {
					t.Errorf("SourceSpecs = %v, %v; want %v", specNames, serr, want)
				}
				if ferr != nil || finished != (action == reconcileOk) {
					t.Errorf("SwitchFinished = %v, %v with %v", finished, ferr, action)
				}
				if cerr != nil || derr != nil || rerr != nil {
					t.Errorf("preflight: %v / %v / %v", cerr, derr, rerr)
				}
				if (snap.Repair() != "") != (action != reconcileOk) || strings.Contains(out.String(), "repair") != (action != reconcileOk) {
					t.Errorf("repair not reported for %v: %q / %q", action, snap.Repair(), out.String())
				}
			})
			wantRoutes, repairs := expectRepair(in)
			mutating := map[string]func(context.Context, remote.Host) error{
				"repair": func(ctx context.Context, host remote.Host) error {
					_, err := repairCurrent(ctx, host, "", *testTiming())
					return err
				},
				"boot": func(ctx context.Context, host remote.Host) error {
					return BootWith(ctx, host, config.ProxyConfig{Kind: "caddy"}, io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
				},
			}
			if in.running {
				mutating["commit"] = func(ctx context.Context, host remote.Host) error {
					return commitCaddy(ctx, host, "", *testTiming(), func(st caddyState) (caddyState, error) {
						st.Routes = upsertRoute(st.Routes, RouteSpec{Name: "zz", Targets: []string{"zz:80"}, Options: spec.Options{Hosts: []string{"zz.test"}}})
						return st, nil
					})
				}
				// The no-change upgrade path: the image and config match,
				// so it returns early, but only after classifying.
				mutating["upgrade"] = func(ctx context.Context, host remote.Host) error {
					_, err := Upgrade(ctx, host, config.ProxyConfig{Kind: "caddy"}, io.Discard, UpgradeOptions{Interval: time.Millisecond, Timeout: time.Second, Timing: testTiming()})
					return err
				}
				mutating["switch"] = func(ctx context.Context, host remote.Host) error {
					return Switch(ctx, host, SwitchOptions{Want: KindKamal, Timing: testTiming(), Out: io.Discard})
				}
			}
			for name, run := range mutating {
				t.Run(name, func(t *testing.T) {
					state, host := setupInput(t, in)
					before := caddyTree(t, state)
					err := run(ctx, host)
					if name == "boot" && !in.running && in.live == "down" {
						// This Caddy never answers once started: the boot's
						// readiness check, not the classifier, refuses it.
						if err == nil {
							t.Fatal("booted a Caddy whose admin API never answers")
						}
						return
					}
					if !repairs {
						if err == nil {
							t.Fatalf("%s succeeded on an unproved generation", name)
						}
						if in.special == "stale" {
							// The tree changed under the reader on purpose;
							// the stale decision must not have linked gen 1.
							if currentGen(t) != "none" {
								t.Fatalf("%s acted on a stale decision: current is %s (%v)", name, currentGen(t), err)
							}
							return
						}
						if after := caddyTree(t, state); after != before {
							t.Fatalf("%s failed but changed the Server (%v):\n%s\n---\n%s", name, err, before, after)
						}
						if fencePresent(t) {
							t.Fatal("fence left")
						}
						return
					}
					if err != nil {
						t.Fatalf("%s: %s", name, switchDebug(err))
					}
					switch name {
					case "switch":
						if containerField(t, state, ContainerName, "kind") != "" {
							t.Fatal("not switched to kamal-proxy")
						}
					case "commit":
						assertServing(t, state, append(slices.Clone(wantRoutes), "zz"))
						if in.special == "reuse" {
							if currentGen(t) != "0000000003" {
								t.Fatalf("the commit reused a rolled-back number: current %s", currentGen(t))
							}
							if _, err := os.Stat(filepath.Join(release.Root, "proxy/caddy/gen/0000000002")); !os.IsNotExist(err) {
								t.Fatal("generation 2 was written again")
							}
						}
					case "repair":
						if !in.running {
							assertStored(t, wantRoutes)
							if in.special == "absent-pending" {
								if _, err := os.Stat(filepath.Join(state, "c", ContainerName)); !os.IsNotExist(err) {
									t.Fatal("repair created the Proxy")
								}
								return
							}
							if containerField(t, state, ContainerName, "running") != "false" {
								t.Fatal("repair started the Proxy")
							}
							return
						}
						assertServing(t, state, wantRoutes)
					default:
						assertServing(t, state, wantRoutes)
					}
				})
			}
		})
	}
}

// assertStored checks current is a valid generation with the named routes.
func assertStored(t *testing.T, names []string) {
	t.Helper()
	cfg := readFile(t, filepath.Join(release.Root, "proxy/caddy/current/caddy.json"))
	if _, err := parseConfigObject([]byte(cfg)); err != nil {
		t.Fatalf("current is still invalid: %v", err)
	}
	st, err := decodeState([]byte(readFile(t, filepath.Join(release.Root, "proxy/caddy/current/state.json"))))
	if err != nil {
		t.Fatal(err)
	}
	got := routeNames(routesFromState(st))
	if !slices.Equal(got, names) {
		t.Fatalf("current routes %v, want %v", got, names)
	}
}

// TestStoppedCaddyWithInvalidCurrent: a boot classifies a stopped Caddy
// offline before it starts it. Without a newer generation it renders
// state.json again, then starts; with one it refuses and keeps it.
func TestStoppedCaddyWithInvalidCurrent(t *testing.T) {
	for _, newer := range []bool{false, true} {
		t.Run(map[bool]string{false: "repair", true: "newer-refuses"}[newer], func(t *testing.T) {
			if isolated(t) {
				return
			}
			state, host := newScriptEnv(t)
			cfg := config.ProxyConfig{Kind: "caddy"}
			putRunningCaddy(t, state, []RouteSpec{webSpec})
			writeFile(t, filepath.Join(state, "c", ContainerName, "hash"), configHash(caddyRunArgs(cfg)))
			writeFile(t, filepath.Join(state, "c", ContainerName, "nets"), "yoho\n")
			if newer {
				api := RouteSpec{Name: "api", Targets: []string{"api:80"}, Options: webSpec.Options}
				api.Options.Hosts = []string{"api.test"}
				writeNextGen(t, state, []RouteSpec{api, webSpec})
			}
			writeFile(t, filepath.Join(state, "c", ContainerName, "running"), "false")
			p := filepath.Join(release.Root, "proxy/caddy/gen/0000000001/caddy.json")
			body := readFile(t, p)
			writeFile(t, p, body[:len(body)/2])
			err := BootWith(context.Background(), host, cfg, io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
			if newer {
				if err == nil || !strings.Contains(err.Error(), "newer") {
					t.Fatalf("a stopped Caddy with an invalid current and a newer generation booted: %v", err)
				}
				if _, serr := os.Stat(filepath.Join(release.Root, "proxy/caddy/gen/0000000002/caddy.json")); serr != nil {
					t.Fatal("the newer generation was removed")
				}
				if containerField(t, state, ContainerName, "running") != "false" {
					t.Fatal("the Proxy was started on a broken current")
				}
				return
			}
			if err != nil {
				t.Fatal(switchDebug(err))
			}
			assertServing(t, state, []string{"web"})
		})
	}
}
