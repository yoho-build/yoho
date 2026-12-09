package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/proxy/spec"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// TestPickGenerationNeedsProof: a missing current is relinked only to a
// proved generation, and never past a newer one, partial or complete.
func TestPickGenerationNeedsProof(t *testing.T) {
	state := []byte(`{"yoho":"caddy-state","generation":1,"routes":[]}`)
	g1 := genFiles{Gen: 1, Caddy: []byte("{\n  \"a\": 2\n}\n"), State: state}
	g2 := genFiles{Gen: 2, Caddy: []byte("{\n  \"a\": 1\n}\n"), State: state}
	partial := genFiles{Gen: 3, Caddy: []byte(`{"a":3}`)}
	run := func(gens ...genFiles) snapshot {
		return snapshot{Status: "running", Kind: KindCaddy, Gen: -1, Live: []byte(`{"a":1}`), Newer: gens}
	}
	stop := func(tmp string, gens ...genFiles) snapshot {
		return snapshot{Status: "stopped", Kind: KindCaddy, Gen: -1, Tmp: tmp, Newer: gens}
	}
	cases := []struct {
		name string
		snap snapshot
		want int // -2: error
	}{
		{"live matches", run(g1, g2), 2},
		{"live matches none", run(g1), -2},
		{"newer partial than the live match", run(g1, g2, partial), -2},
		{"list error", func() snapshot { s := run(g1, g2); s.ListErr = true; return s }(), -2},
		{"stopped current.tmp", stop("0000000001", g1), 1},
		{"stopped current.tmp, newer exists", stop("0000000001", g1, g2), -2},
		{"stopped no proof", stop("", g1, g2), -2},
		{"stopped only generation", stop("", g1), 1},
		{"stopped only generation partial", stop("", partial), -2},
		{"stopped sole complete beside a partial", stop("", g1, partial), -2},
		{"no generation", stop(""), -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pickGeneration(tc.snap)
			if tc.want == -2 {
				if err == nil {
					t.Fatalf("guessed %d", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %d %v, want %d", got, err, tc.want)
			}
		})
	}
}

func TestBootRefusesSwitchFence(t *testing.T) {
	h := &fenceHost{}
	err := bootCaddy(context.Background(), h, config.ProxyConfig{Kind: "caddy"}, nil, BootOptions{})
	if !errors.Is(err, ErrProxySwitching) {
		t.Fatal(err)
	}
	if err := refuseSwitchFence(context.Background(), h, "abc"); err != nil {
		t.Fatal(err)
	}
}

type fenceHost struct{ fakeHost }

func (f *fenceHost) ReadFile(_ context.Context, path string, _ bool) ([]byte, error) {
	if strings.Contains(path, "switching") {
		return []byte("id=abc\n"), nil
	}
	return nil, os.ErrNotExist
}

func TestConflictingTLSStaging(t *testing.T) {
	root := specRoute("root", "a.example.com", "a:80", true)
	child := specRoute("api", "a.example.com", "api:80", true)
	child.Options.PathPrefixes = []string{"/api"}
	child.Options.TLSStaging = true
	if err := CheckCaddy(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{root, child}); err == nil || !strings.Contains(err.Error(), "tls_staging") {
		t.Fatal(err)
	}
	root.Options.TLSStaging = true
	child.Options.TLS = false
	child.Options.TLSStaging = false
	if _, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{root, child}); err != nil {
		t.Fatal(err)
	}
}

// TestClassifyCurrentIsTotal: every branch of the classifier, and that an
// input which does not prove what Caddy serves is Unknown, never Ok.
func TestClassifyCurrentIsTotal(t *testing.T) {
	settings := Settings{HTTPPort: 80, HTTPSPort: 443}
	st := caddyState{Yoho: stateFrame, Generation: 1, Settings: settings, Routes: []RouteSpec{webSpec}}
	api := RouteSpec{Name: "api", Targets: []string{"api:80"}, Options: webSpec.Options}
	api.Options.Hosts = []string{"api.test"}
	nextSt := caddyState{Yoho: stateFrame, Generation: 2, Settings: settings, Routes: []RouteSpec{api, webSpec}}
	cur, err := Render(settings, st.Routes)
	if err != nil {
		t.Fatal(err)
	}
	next, err := Render(settings, nextSt.Routes)
	if err != nil {
		t.Fatal(err)
	}
	nextJSON, _ := jsonMarshal(nextSt)
	other := []byte(`{"apps":{"other":{}}}`)
	newer := genFiles{Gen: 2, Caddy: next, State: nextJSON}
	sum := sha256.Sum256(next)
	pending := []byte("2\n" + hex.EncodeToString(sum[:]) + "\n")
	run := func(mod func(*snapshot)) snapshot {
		s := snapshot{Status: "running", Kind: KindCaddy, Gen: 1, State: st, Caddy: cur, Live: cur}
		mod(&s)
		return s
	}
	cases := []struct {
		name string
		snap snapshot
		want reconcileAction
	}{
		{"absent", snapshot{Status: "absent", Kind: KindKamal, Gen: -1}, reconcileOk},
		{"kamal", snapshot{Status: "running", Kind: KindKamal, Gen: -1}, reconcileOk},
		{"odd status", run(func(s *snapshot) { s.Status = "restarting" }), reconcileUnknown},
		{"gen -1", run(func(s *snapshot) { s.Gen = -1 }), reconcileUnknown},
		{"stopped gen -1", run(func(s *snapshot) { s.Gen = -1; s.Status = "stopped" }), reconcileUnknown},
		{"ok", run(func(*snapshot) {}), reconcileOk},
		{"admin fails", run(func(s *snapshot) { s.Live, s.LiveErr = nil, "unavailable" }), reconcileUnknown},
		{"admin garbage", run(func(s *snapshot) { s.Live = []byte("{") }), reconcileUnknown},
		{"state unreadable", run(func(s *snapshot) { s.State, s.StateErr = caddyState{}, "empty" }), reconcileUnknown},
		{"promote", run(func(s *snapshot) { s.Live, s.Newer = next, []genFiles{newer} }), reconcilePromote},
		// Caddy serves N+1 and a later writer left a partial N+2: the live
		// N+1 is still promoted, not refused as unknown.
		{"promote under a partial newer", run(func(s *snapshot) {
			s.Live, s.Newer = next, []genFiles{newer, {Gen: 3, Caddy: []byte(`{"apps":`)}}
		}), reconcilePromote},
		{"promote unreadable state", run(func(s *snapshot) { s.Live, s.Newer = next, []genFiles{{Gen: 2, Caddy: next}} }), reconcileUnknown},
		{"rerender", run(func(s *snapshot) { s.Caddy = cur[:len(cur)/2] }), reconcileRerender},
		{"invalid, live other", run(func(s *snapshot) { s.Caddy, s.Live = nil, other }), reconcileUnknown},
		{"invalid, state unreadable", run(func(s *snapshot) { s.Caddy, s.StateErr = nil, "empty" }), reconcileUnknown},
		{"reload", run(func(s *snapshot) {
			s.Live = other
			s.Old = []genFiles{{Gen: 0, Caddy: other, State: []byte(`{"yoho":"caddy-state","generation":0,"routes":[]}`)}}
		}), reconcileReload},
		{"drift", run(func(s *snapshot) { s.Live = other }), reconcileUnknown},
		{"stopped ok", run(func(s *snapshot) { s.Status, s.Live = "stopped", nil }), reconcileOk},
		{"stopped invalid", run(func(s *snapshot) { s.Status, s.Live, s.Caddy = "stopped", nil, []byte("null") }), reconcileRerender},
		{"stopped newer", run(func(s *snapshot) { s.Status, s.Live, s.Newer = "stopped", nil, []genFiles{newer} }), reconcileRefuseNewerKept},
		{"stopped invalid newer", run(func(s *snapshot) { s.Status, s.Live, s.Caddy, s.Newer = "stopped", nil, nil, []genFiles{newer} }), reconcileRefuseNewerKept},
		{"stopped partial newer", run(func(s *snapshot) { s.Status, s.Live, s.Newer = "stopped", nil, []genFiles{{Gen: 2, Caddy: next}} }), reconcileRefuseNewerKept},
		{"list error", run(func(s *snapshot) { s.ListErr = true }), reconcileUnknown},
		{"stopped list error", run(func(s *snapshot) { s.Status, s.Live, s.ListErr = "stopped", nil, true }), reconcileUnknown},
		{"invalid, live an older generation", run(func(s *snapshot) {
			s.Caddy, s.Live = nil, other
			s.Old = []genFiles{{Gen: 0, Caddy: other, State: []byte(`{"yoho":"caddy-state","generation":0,"routes":[]}`)}}
		}), reconcileRerender},
		{"stopped pending newer", run(func(s *snapshot) { s.Status, s.Live, s.Newer, s.Pending = "stopped", nil, []genFiles{newer}, pending }), reconcilePromote},
		{"stopped state unreadable", run(func(s *snapshot) { s.Status, s.Live, s.StateErr = "stopped", nil, "empty" }), reconcileUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := classifyCurrent(tc.snap)
			if c.Action != tc.want {
				t.Fatalf("got %v (%s), want %v", c.Action, c.Reason, tc.want)
			}
			if c.proven() == (c.Reason != "") {
				t.Fatalf("a proved action carries a reason, or an unproved one none: %+v", c)
			}
			if c.Action == reconcilePromote && c.Target != 2 {
				t.Fatalf("promote targets generation %d, want the live 2", c.Target)
			}
		})
	}
}

func TestParseListAbsentAndStopped(t *testing.T) {
	routes, _, err := parseListOutput("null\n")
	if err != nil || routes != nil {
		t.Fatalf("absent: %v %v", routes, err)
	}
	if _, _, err := parseListOutput("kind=caddy\nstopped\n"); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("stopped: %v", err)
	}
}

func TestParseSnapshotSurvivesTrimmedNewline(t *testing.T) {
	body := []byte("{\"yoho\":\"caddy-state\",\"generation\":1,\"routes\":[]}\n")
	out := "status=true\nkind=caddy\ngen=0000000001\n" + blob("state", body) + blob("caddy", body) + blob("live", body) + "gens ok\npending ABSENT\nhwm ABSENT\n.\n"
	snap, err := parseSnapshot(strings.TrimRight(out, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Gen != 1 || len(snap.Caddy) == 0 {
		t.Fatalf("%+v", snap)
	}
}

func TestDeployRefusesUnreadableState(t *testing.T) {
	if isolated(t) {
		return
	}
	for _, body := range []string{"", "{}", "{\"routes\":[]}"} {
		t.Run(body, func(t *testing.T) {
			state, host := newScriptEnv(t)
			putRunningCaddy(t, state, nil)
			path := filepath.Join(release.Root, "proxy/caddy/current/state.json")
			if body == "" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(filepath.Join(state, "c", ContainerName, "admin"))
			if err != nil {
				t.Fatal(err)
			}
			err = DeployRoute(context.Background(), host, config.ProxyConfig{Kind: "caddy"}, RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}})
			if err == nil || !strings.Contains(err.Error(), "not zero routes") {
				t.Fatal(err)
			}
			after, err := os.ReadFile(filepath.Join(state, "c", ContainerName, "admin"))
			if err != nil || string(after) != string(before) {
				t.Fatalf("reloaded %s: %v", after, err)
			}
		})
	}
}

// TestInterruptedOfflineGenerationRefuses: a stopped Caddy with a partial
// gen 2 that no pending record proves. Every gen/<n> counts, so the
// repair every boot runs first refuses and keeps it rather than reading it
// as never activated.
func TestInterruptedOfflineGenerationRefuses(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}})
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "running"), []byte("false"), 0o644); err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(release.Root, "proxy/caddy/gen/0000000002")
	writeFile(t, filepath.Join(partial, "caddy.json"), "{}\n")
	_, err := repairCurrent(context.Background(), host, "", *testTiming())
	if err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("installed over an unproved newer generation: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(partial, "caddy.json")); serr != nil || currentGen(t) != "0000000001" {
		t.Fatal("the refused install changed the generations")
	}
}

func TestPendingGenerationIsPromoted(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}})
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "running"), []byte("false"), 0o644); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(release.Root, "proxy/caddy/gen/0000000002")
	if err := os.MkdirAll(filepath.Join(next, "routes"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("{\"apps\":{}}\n")
	if err := os.WriteFile(filepath.Join(next, "caddy.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = RouteSpec{Name: "web"}
	if err := os.WriteFile(filepath.Join(next, "state.json"), []byte("{\"yoho\":\"caddy-state\",\"generation\":2,\"settings\":{\"http_port\":8080,\"https_port\":443},\"routes\":[{\"name\":\"web\",\"targets\":[\"web:80\"],\"options\":{\"hosts\":[\"kept.test\"]}}]}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if err := os.WriteFile(filepath.Join(release.Root, "proxy/caddy/gen/.pending"), []byte("2\n"+hex.EncodeToString(sum[:])+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := repairCurrent(context.Background(), host, "", *testTiming()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(release.Root, "proxy/caddy/current/state.json"))
	if err != nil || !strings.Contains(string(got), "kept.test") {
		t.Fatalf("%s %v", got, err)
	}
}

type drainHost struct {
	fakeHost
	fail int
	n    int
}

func (d *drainHost) Output(_ context.Context, c remote.Cmd) (string, error) {
	if !strings.Contains(c.Script, "upstreams") {
		return "", nil
	}
	d.n++
	if d.n <= d.fail {
		return "", errors.New("temporary")
	}
	return `[{"address":"a:80","num_requests":0},{"address":"b:80","num_requests":1}]`, nil
}

func TestParseUpstreamsAndDrain(t *testing.T) {
	m, err := parseUpstreams(`[{"address":"a:80","num_requests":0},{"dial":"b:80","num_requests":2}]`)
	if err != nil || m["a:80"] != 0 || m["b:80"] != 2 {
		t.Fatalf("%v %v", m, err)
	}
	rt := RouteSpec{Name: "web", Targets: []string{"a:80"}, Options: spec.Options{DrainTimeout: time.Millisecond}}
	err = drainTargets(context.Background(), &drainHost{fail: 1}, rt, []string{"a:80", "b:80"})
	var drained *DrainTimeout
	if !errors.As(err, &drained) || len(drained.Pending) != 1 || drained.Pending[0] != "b:80" {
		t.Fatalf("%v", err)
	}
}

func TestHealthAddrUsesHealthPort(t *testing.T) {
	if got := healthAddr("app:3000", 8080); got != "app:8080" {
		t.Fatal(got)
	}
	if got := healthAddr("app:3000", 0); got != "app:3000" {
		t.Fatal(got)
	}
}

func TestCommitReloadFailureRemovesGeneration(t *testing.T) {
	script := commitScript(1, 2, "digest", "/stage", "/live", "")
	if !strings.Contains(script, "rm -rf") || !strings.Contains(script, "exit 77") {
		t.Fatalf("reload failure must delete the generation:\n%s", script)
	}
}
