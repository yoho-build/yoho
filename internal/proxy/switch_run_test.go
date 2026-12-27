package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/proxy/spec"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

func TestSwitchDryRunCreatesNothing(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(),
		Want: KindCaddy, DryRun: true,
		Lookup: func(name string) (RouteSpec, error) {
			return RouteSpec{Name: name, Targets: []string{"web:80"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(release.Root, "proxy/switch")); !os.IsNotExist(err) {
		t.Fatal("dry-run created a switch directory")
	}
	if _, err := os.Stat(switchingPath()); !os.IsNotExist(err) {
		t.Fatal("dry-run created a fence")
	}
}

func putRegistry(t *testing.T, rt RouteSpec) {
	t.Helper()
	state := os.Getenv("DOCKER_STATE")
	if state == "" {
		t.Fatal("no docker state")
	}
	strip := true
	if rt.Options.StripPathPrefix != nil {
		strip = *rt.Options.StripPathPrefix
	}
	hosts := rt.Options.Hosts
	if len(hosts) == 0 {
		hosts = []string{}
	}
	paths := rt.Options.PathPrefixes
	if len(paths) == 0 {
		paths = []string{"/"}
	}
	row := map[string]any{
		"name": rt.Name,
		"options": map[string]any{
			"hosts": hosts, "path_prefixes": paths, "tls_enabled": rt.Options.TLS,
			"tls_certificate_path": "", "tls_private_key_path": "", "tls_on_demand_url": rt.Options.TLSOnDemandURL,
			"tls_redirect": true, "tls_policy": "tls12", "canonical_host": "", "acme_directory": "",
			"acme_cache_path": "", "error_page_path": "", "strip_prefix": strip, "writer_affinity_timeout": 0,
			"read_targets_accept_websockets": false, "exclude_metrics_paths": nil, "client_ip_header": "",
		},
		"target_options": map[string]any{
			"health_check_config": map[string]any{"path": "/up", "port": rt.Options.HealthPort, "interval": 0, "timeout": 0, "host": ""},
			"response_timeout":    0, "buffer_requests": false, "buffer_responses": false,
			"max_memory_buffer_size": 1048576, "max_request_body_size": 0, "max_response_body_size": 0,
			"log_request_headers": nil, "log_response_headers": nil, "forward_headers": true, "scope_cookie_paths": false,
		},
		"active_targets": rt.Targets, "active_readers": []string{}, "rollout_targets": []string{}, "rollout_readers": []string{},
		"rollout_controller": nil, "pause_controller": map[string]any{"state": 0, "stop_message": "", "fail_after": 0},
	}
	body, err := json.Marshal([]any{row})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "kamal-proxy.state"), body, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeRetained(t *testing.T, routes []RouteSpec) {
	t.Helper()
	state := os.Getenv("DOCKER_STATE")
	var rows []any
	for _, rt := range routes {
		strip := true
		if rt.Options.StripPathPrefix != nil {
			strip = *rt.Options.StripPathPrefix
		}
		hosts := rt.Options.Hosts
		if hosts == nil {
			hosts = []string{}
		}
		paths := rt.Options.PathPrefixes
		if len(paths) == 0 {
			paths = []string{"/"}
		}
		rows = append(rows, map[string]any{
			"name": rt.Name,
			"options": map[string]any{
				"hosts": hosts, "path_prefixes": paths, "tls_enabled": rt.Options.TLS,
				"tls_certificate_path": "", "tls_private_key_path": "", "tls_on_demand_url": rt.Options.TLSOnDemandURL,
				"tls_redirect": true, "tls_policy": "tls12", "canonical_host": "", "acme_directory": "",
				"acme_cache_path": "", "error_page_path": "", "strip_prefix": strip, "writer_affinity_timeout": 0,
				"read_targets_accept_websockets": false, "exclude_metrics_paths": nil, "client_ip_header": "",
			},
			"target_options": map[string]any{
				"health_check_config": map[string]any{"path": "/up", "port": rt.Options.HealthPort, "interval": 0, "timeout": 0, "host": ""},
				"response_timeout":    0, "buffer_requests": false, "buffer_responses": false,
				"max_memory_buffer_size": 1048576, "max_request_body_size": 0, "max_response_body_size": 0,
				"log_request_headers": nil, "log_response_headers": nil, "forward_headers": true, "scope_cookie_paths": false,
			},
			"active_targets": rt.Targets, "active_readers": []string{}, "rollout_targets": []string{}, "rollout_readers": []string{},
			"rollout_controller": nil, "pause_controller": map[string]any{"state": 0, "stop_message": "", "fail_after": 0},
		})
	}
	body, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "kamal-proxy.state"), body, 0o644); err != nil {
		t.Fatal(err)
	}
}
func TestSwitchReplaysKamalRoutes(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRoute(t, state, "web", "a.test", "web:80")
	putRegistry(t, RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}, PathPrefixes: []string{"/API"}}})
	var hooks []string
	err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(),
		Want: KindCaddy, Config: config.ProxyConfig{Kind: "caddy"},
		Lookup: func(name string) (RouteSpec, error) {
			return RouteSpec{Name: name, Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}, PathPrefixes: []string{"/API"}}}, nil
		},
		OnReboot: func(_ context.Context, hook string) error {
			hooks = append(hooks, hook)
			return nil
		},
	})
	if err != nil {
		t.Fatal(switchDebug(err))
	}
	if len(hooks) != 2 || hooks[0] != "pre-proxy-reboot" || hooks[1] != "post-proxy-reboot" {
		t.Fatalf("hooks %v", hooks)
	}
	if _, err := os.Stat(switchingPath()); !os.IsNotExist(err) {
		t.Fatal("fence left behind")
	}
	body, err := os.ReadFile(filepath.Join(release.Root, "proxy/caddy/current/state.json"))
	if err != nil || !strings.Contains(string(body), "/API") || !strings.Contains(string(body), "a.test") {
		t.Fatalf("caddy state %q %v", body, err)
	}
	kind, err := os.ReadFile(filepath.Join(state, "c", ContainerName, "kind"))
	sw, err2 := os.ReadFile(filepath.Join(state, "c", ContainerName, "switch"))
	if err != nil || strings.TrimSpace(string(kind)) != "caddy" || err2 != nil || strings.TrimSpace(string(sw)) == "" {
		t.Fatalf("kind %q switch %q %v %v", kind, sw, err, err2)
	}
	if _, err := os.Stat(filepath.Join(state, "c", ContainerName+"-old")); !os.IsNotExist(err) {
		t.Fatal("old container still present")
	}
}

func TestProbeCompareScriptMatchesGo(t *testing.T) {
	cases := []struct {
		name string
		tls  bool
		b, a int
		ok   bool
	}{
		{"zero-to-502", false, 0, 502, false},
		{"ok", false, 200, 200, true},
		{"zero-to-200", false, 0, 200, true},
		{"tls-308", true, 200, 308, false},
	}
	var before, after, probes strings.Builder
	for _, c := range cases {
		fmt.Fprintf(&before, "%s %d\n", c.name, c.b)
		fmt.Fprintf(&after, "%s %d\n", c.name, c.a)
		tls := 0
		if c.tls {
			tls = 1
		}
		fmt.Fprintf(&probes, "%s %s http://127.0.0.1/up h.test %d - host -\n", c.name, c.name, tls)
	}
	dir := t.TempDir()
	for name, body := range map[string]string{"before": before.String(), "after": after.String(), "probes": probes.String()} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "-c", compareScript()+" \"$1\" \"$2\" \"$3\"", "sh", filepath.Join(dir, "before"), filepath.Join(dir, "after"), filepath.Join(dir, "probes"))
	out, err := cmd.CombinedOutput()
	for _, c := range cases {
		tls := map[string]bool{c.name: c.tls}
		problems := switchProblems(map[string]int{c.name: c.b}, map[string]int{c.name: c.a}, tls)
		shBad := strings.Contains(string(out), "route "+c.name+" ")
		if c.ok != (len(problems) == 0) || c.ok == shBad {
			t.Fatalf("%s go %v sh %q err %v", c.name, problems, out, err)
		}
	}
}

func writeRoute(t *testing.T, state, name, host, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(state, "routes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "routes", name), []byte(host+"\n"+target+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	putRegistry(t, RouteSpec{Name: name, Targets: []string{target}, Options: spec.Options{Hosts: []string{host}}})
}

func TestSwitchToKamalKeepsRoutes(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	rt := RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"*", "shop.example"}, PathPrefixes: []string{"/API"}}}
	putRunningCaddy(t, state, []RouteSpec{rt})
	putRegistry(t, rt)
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(),
		Want: KindKamal,
		Lookup: func(name string) (RouteSpec, error) {
			return RouteSpec{Name: name, Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"*", "shop.example"}, PathPrefixes: []string{"/API"}}}, nil
		},
	})
	if err != nil {
		t.Fatal(switchDebug(err))
	}
	body, err := os.ReadFile(filepath.Join(state, "routes", "web"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"*", "shop.example", "/API", "web:80"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("missing %s in %q", want, body)
		}
	}
	execs, err := os.ReadFile(filepath.Join(state, "execs"))
	if err != nil {
		t.Fatal(err)
	}
	saw := false
	for _, line := range strings.Split(string(execs), "\n") {
		if !strings.Contains(line, "kamal-proxy deploy") && !strings.Contains(line, "kamal-proxy remove") {
			continue
		}
		saw = true
		if !strings.Contains(line, "exec yoho-proxy-switch-") {
			t.Fatalf("replay exec targeted the public proxy: %s", line)
		}
	}
	if !saw {
		t.Fatal("no replay exec")
	}
}

func TestReplayReachesAScopedNetwork(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	rt := RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}
	putRunningCaddy(t, state, []RouteSpec{rt})
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "nets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "nets", "appnet"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "scoped-net"), []byte("appnet"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindKamal, Config: config.ProxyConfig{Kind: "kamal-proxy"}}); err != nil {
		t.Fatal(switchDebug(err))
	}
	execs, err := os.ReadFile(filepath.Join(state, "execs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(execs), "exec yoho-proxy-switch-") || strings.Contains(string(execs), "exec yoho-proxy kamal-proxy deploy") {
		t.Fatalf("execs:\n%s", execs)
	}
}

func TestConnectFailureRefusesBeforeTheSwap(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	rt := RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}
	putRunningCaddy(t, state, []RouteSpec{rt})
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "nets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "nets", "appnet"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "connect-fail"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindKamal, Config: config.ProxyConfig{Kind: "kamal-proxy"}})
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatal(err)
	}
	kind, rerr := os.ReadFile(filepath.Join(state, "c", ContainerName, "kind"))
	running, _ := os.ReadFile(filepath.Join(state, "c", ContainerName, "running"))
	if rerr != nil || strings.TrimSpace(string(kind)) != "caddy" || strings.TrimSpace(string(running)) != "true" {
		t.Fatalf("caddy %q running %q %v", kind, running, rerr)
	}
}

func TestHTTPSPortHookFailureLeavesTheLiveConfig(t *testing.T) {
	if isolated(t) {
		return
	}
	_, host := newScriptEnv(t)
	rt := RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}, TLS: true}}
	putRunningCaddy(t, os.Getenv("DOCKER_STATE"), []RouteSpec{rt})
	live := filepath.Join(release.Root, "proxy/caddy/current/caddy.json")
	before, err := os.ReadFile(live)
	if err != nil {
		t.Fatal(err)
	}
	port := 8443
	err = BootWith(context.Background(), host, config.ProxyConfig{Kind: "caddy", HTTPSPort: &port}, nil, BootOptions{Recreate: true, Timing: testTiming(),
		OnReboot: func(context.Context, string) error { return fmt.Errorf("hook failed") },
	})
	if err == nil {
		t.Fatal("hook failure was ignored")
	}
	after, rerr := os.ReadFile(live)
	if rerr != nil || string(after) != string(before) {
		t.Fatalf("live config changed: %v\n%s", rerr, after)
	}
}

func TestSwitchNeedsFlockAndSetsid(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	bin := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
	os.Remove(filepath.Join(bin, "flock"))
	os.Remove(filepath.Join(bin, "setsid"))
	// On Linux, /usr/bin provides real flock and setsid; filter them out of a
	// shadow PATH so requireSwitchTools observes their absence on every OS.
	nobin := t.TempDir()
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" || dir == bin {
			continue
		}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.Name() == "flock" || e.Name() == "setsid" {
				continue
			}
			dst := filepath.Join(nobin, e.Name())
			if _, err := os.Lstat(dst); err == nil {
				continue
			}
			_ = os.Symlink(filepath.Join(dir, e.Name()), dst)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+nobin)
	err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(),
		Want: KindCaddy,
		Lookup: func(name string) (RouteSpec, error) {
			return RouteSpec{Name: name, Targets: []string{"web:80"}}, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "flock") || !strings.Contains(err.Error(), "setsid") {
		t.Fatalf("%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(release.Root, "proxy/switch")); !os.IsNotExist(statErr) {
		t.Fatal("uploaded without flock and setsid")
	}
}

type wrappedMissing struct{ remote.Host }

func (w wrappedMissing) ReadFile(ctx context.Context, path string, sudo bool) ([]byte, error) {
	b, err := w.Host.ReadFile(ctx, path, sudo)
	if err != nil {
		return nil, fmt.Errorf("read %s on box: %w", path, fs.ErrNotExist)
	}
	return b, nil
}

func TestWrappedNotExistIsAbsence(t *testing.T) {
	if isolated(t) {
		return
	}
	_, host := newScriptEnv(t)
	id, err := fenceSwitchID(context.Background(), wrappedMissing{host})
	if err != nil || id != "" || strings.Contains(fmt.Sprintf("%v", err), "no such file") {
		t.Fatalf("id %q err %v", id, err)
	}
}

func TestSwitchDeadlineIsAtLeastTenMinutes(t *testing.T) {
	if switchDeadline(0, 0, 0) < 10*time.Minute || switchDeadline(1, time.Second, 0) != time.Second {
		t.Fatal(switchDeadline(0, 0, 0), switchDeadline(1, time.Second, 0))
	}
}

func TestTLSRedirectFailsDespiteEarlierHealthRow(t *testing.T) {
	dir := t.TempDir()
	probes := "r1 web http://web:80/up - 0 - health 10\nr2 web https://a.test/up a.test 1 a.test:443:127.0.0.1 host -\n"
	for name, body := range map[string]string{"before": "r2 200\n", "after": "r2 308\n", "probes": probes} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "-c", compareScript()+" \"$1\" \"$2\" \"$3\"", "sh", filepath.Join(dir, "before"), filepath.Join(dir, "after"), filepath.Join(dir, "probes"))
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "HTTP 308") {
		t.Fatalf("%v %s", err, out)
	}
}

func TestProbeLineUsesTheHostname(t *testing.T) {
	https := 443
	got := probeList(config.ProxyConfig{HTTPSPort: &https}, []RouteSpec{{
		Name: "web", Targets: []string{"web:80"},
		Options: spec.Options{Hosts: []string{"a.test"}, PathPrefixes: []string{"/API"}, TLS: true},
	}})
	if !strings.Contains(got, "https://a.test/API") || !strings.Contains(got, "a.test:443:127.0.0.1") || strings.Contains(got, "https://127.0.0.1") {
		t.Fatal(got)
	}
	plain := probeList(config.ProxyConfig{}, []RouteSpec{{
		Name: "web", Targets: []string{"web:80"},
		Options: spec.Options{Hosts: []string{"a.test"}, PathPrefixes: []string{"/"}, HealthPath: "/health"},
	}})
	if !strings.Contains(plain, "http://127.0.0.1:80/health") || !strings.Contains(plain, "a.test") {
		t.Fatal(plain)
	}
}

func TestBothDefault404FailsVerification(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"before": "web 404\n",
		"after":  "web 404\n",
		"probes": "web web http://127.0.0.1:80/API a.test 0 - host -\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "-c", compareScript()+" ", filepath.Join(dir, "before"), filepath.Join(dir, "after"), filepath.Join(dir, "probes"))
	cmd.Args = []string{"sh", "-c", compareScript() + " \"$1\" \"$2\" \"$3\"", "sh", filepath.Join(dir, "before"), filepath.Join(dir, "after"), filepath.Join(dir, "probes")}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "HTTP 404") {
		t.Fatalf("%v %s", err, out)
	}
}

func TestUnreadableCaddyRefuses(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}})
	if err := os.Remove(filepath.Join(release.Root, "proxy/caddy/current/state.json")); err != nil {
		t.Fatal(err)
	}
	err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindKamal, Lookup: func(string) (RouteSpec, error) {
		return RouteSpec{}, nil
	}})
	if err == nil {
		t.Fatal("migrated an unreadable caddy")
	}
	if _, statErr := os.Stat(switchingPath()); !os.IsNotExist(statErr) {
		t.Fatal("fence written")
	}
}

// TestDriftedCaddyFailsClosed: Caddy serves a config that matches no stored
// generation. Nothing proves what serves, so a dry run fails with the
// recovery hint and a repair changes nothing. After the documented manual
// recovery (reload current by hand) the dry run is clean.
func TestDriftedCaddyFailsClosed(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}})
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "admin"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	opts := SwitchOptions{Timing: testTiming(), Want: KindKamal, DryRun: true, Out: &out, Lookup: func(string) (RouteSpec, error) {
		return RouteSpec{}, nil
	}}
	if err := Switch(context.Background(), host, opts); !errors.Is(err, ErrProxyGenerationUnknown) || !strings.Contains(err.Error(), "yoho proxy boot") {
		t.Fatalf("a dry run read a drifted caddy: %v", err)
	}
	if err := RepairCurrent(context.Background(), host); !errors.Is(err, ErrProxyGenerationUnknown) {
		t.Fatalf("repaired an unproved generation: %v", err)
	}
	if containerField(t, state, ContainerName, "admin") != "{}" {
		t.Fatal("the Proxy was changed")
	}
	cur := readFile(t, filepath.Join(release.Root, "proxy/caddy/current/caddy.json"))
	writeFile(t, filepath.Join(state, "c", ContainerName, "admin"), cur)
	out.Reset()
	if err := Switch(context.Background(), host, opts); err != nil || strings.Contains(out.String(), "repair") {
		t.Fatalf("after recovery: %v %q", err, out.String())
	}
}

func TestSwitchHashMatchesBoot(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRoute(t, state, "web", "a.test", "web:80")
	cfg := config.ProxyConfig{Kind: "caddy"}
	if err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindCaddy, Config: cfg, Lookup: func(string) (RouteSpec, error) {
		return RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}, nil
	}}); err != nil {
		t.Fatal(switchDebug(err))
	}
	args, err := caddyDesiredArgs(context.Background(), host, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	hash, err := os.ReadFile(filepath.Join(state, "c", ContainerName, "hash"))
	if err != nil || strings.TrimSpace(string(hash)) != configHash(args) {
		t.Fatalf("hash %q want %s (%v)", hash, configHash(args), err)
	}
}

func TestKamalListFailureRollsBack(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}})
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "list-fail"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindKamal, Lookup: func(string) (RouteSpec, error) {
		return RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}, nil
	}})
	if err == nil {
		t.Fatal("list failure was ignored")
	}
	id, _ := os.ReadFile(filepath.Join(state, "c", ContainerName, "id"))
	if strings.TrimSpace(string(id)) != "old-id" {
		t.Fatalf("left %q", id)
	}
}

func TestReadinessRetries(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRoute(t, state, "web", "a.test", "web:80")
	if err := os.WriteFile(filepath.Join(state, "ready-fails"), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindCaddy, Lookup: func(string) (RouteSpec, error) {
		return RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}, nil
	}}); err != nil {
		t.Fatal(switchDebug(err))
	}
}

func TestTimeoutDoesNotRunThePostHook(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	writeRoute(t, state, "web", "a.test", "web:80")
	if err := os.WriteFile(filepath.Join(state, "ready-fails"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "block"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	var hooks []string
	tm := testTiming()
	tm.ReadySleep = 1
	err := Switch(context.Background(), host, SwitchOptions{Timing: tm,
		Want: KindCaddy, Deadline: 200 * time.Millisecond,
		Lookup: func(string) (RouteSpec, error) {
			return RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}, nil
		},
		OnReboot: func(_ context.Context, hook string) error {
			hooks = append(hooks, hook)
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "still running") || len(hooks) != 1 || hooks[0] != "pre-proxy-reboot" {
		t.Fatalf("%v %v", err, hooks)
	}
}

func TestCompactCaddyMatchesIndented(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}})
	body, err := os.ReadFile(filepath.Join(release.Root, "proxy/caddy/current/caddy.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	compact, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "admin"), compact, 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := readSwitchSnapshot(context.Background(), host)
	if err != nil || len(snap.routes) != 1 || snap.liveSHA == "" {
		t.Fatalf("%v %+v", err, snap.routes)
	}
}

func TestProbeBracketsIPv6(t *testing.T) {
	got := probeList(config.ProxyConfig{Bind: "::1"}, []RouteSpec{{
		Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}},
	}})
	if !strings.Contains(got, "http://[::1]:80/up") {
		t.Fatal(got)
	}
}

func TestStripPrefixHealthPath(t *testing.T) {
	strip := false
	if got := switchProbePath(RouteSpec{Options: spec.Options{PathPrefixes: []string{"/api"}, HealthPath: "/up"}}); got != "/api/up" {
		t.Fatal(got)
	}
	if got := switchProbePath(RouteSpec{Options: spec.Options{PathPrefixes: []string{"/api"}, HealthPath: "/up", StripPathPrefix: &strip}}); got != "" {
		t.Fatal(got)
	}
}

func TestBothUnreachableFails(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"before": "web 000\n", "after": "web 000\n", "probes": "web web http://127.0.0.1/up a.test 0 - host -\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "-c", compareScript()+" \"$1\" \"$2\" \"$3\"", "sh", filepath.Join(dir, "before"), filepath.Join(dir, "after"), filepath.Join(dir, "probes"))
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "HTTP 0") {
		t.Fatalf("%v %s", err, out)
	}
}

func TestPullFailureMutatesNothing(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRoute(t, state, "web", "a.test", "web:80")
	if err := os.WriteFile(filepath.Join(state, "pull-fail"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindCaddy, Lookup: func(string) (RouteSpec, error) {
		return RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}, nil
	}})
	if err == nil || !strings.Contains(err.Error(), "pull") {
		t.Fatal(err)
	}
	id, _ := os.ReadFile(filepath.Join(state, "c", ContainerName, "id"))
	if strings.TrimSpace(string(id)) != "old-id" {
		t.Fatalf("container %q", id)
	}
	if _, statErr := os.Stat(switchingPath()); !os.IsNotExist(statErr) {
		t.Fatal("fence written")
	}
}

func TestKamalListFixtureIsDeterministic(t *testing.T) {
	body, err := os.ReadFile("testdata/kamal-list-v0.10.4.json")
	if err != nil {
		t.Fatal(err)
	}
	var first, second map[string]json.RawMessage
	if err := json.Unmarshal(body, &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &second); err != nil {
		t.Fatal(err)
	}
	one, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	two, err := json.Marshal(second)
	if err != nil || string(one) != string(two) {
		t.Fatal(err)
	}
	var keys []string
	for k := range first {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "api,my-web.app" {
		t.Fatalf("keys %v", keys)
	}
	routes, err := ParseRoutes(string(body))
	if err != nil || len(routes) != 2 || routes[0].Service != "api" || routes[0].Target != "172.21.0.3:80" || routes[1].Service != "my-web.app" || routes[1].Target != "172.21.0.3:80" {
		t.Fatalf("%v %+v", err, routes)
	}
}

func TestPublicProbeSkipsHealthPortAndOnDemand(t *testing.T) {
	port := 9090
	concrete := RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}
	if !publicProbe(concrete) {
		t.Fatal("concrete host")
	}
	concrete.Options.HealthPort = port
	if publicProbe(concrete) {
		t.Fatal("health port")
	}
	onDemand := RouteSpec{Name: "custom", Targets: []string{"web:80"}, Options: spec.Options{TLSOnDemandURL: "/allow"}}
	if publicProbe(onDemand) {
		t.Fatal("on demand")
	}
	catchAll := RouteSpec{Name: "all", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"*"}}}
	wild := RouteSpec{Name: "wild", Options: spec.Options{Hosts: []string{"*.example.com"}}}
	mixed := RouteSpec{Name: "mix", Options: spec.Options{Hosts: []string{"*.example.com", "a.example.com"}}}
	if publicProbe(catchAll) || publicProbe(wild) || !publicProbe(mixed) {
		t.Fatal("wildcard probe selection")
	}
}

func TestDryRunDoesNotPull(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	writeRoute(t, state, "web", "a.test", "web:80")
	if err := os.WriteFile(filepath.Join(state, "pull-fail"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(),
		Want: KindCaddy, DryRun: true, Out: &out,
		Config: config.ProxyConfig{Image: "basecamp/kamal-proxy:pinned"},
		Lookup: func(string) (RouteSpec, error) {
			return RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}, nil
		},
	})
	if err != nil || !strings.Contains(out.String(), "would pull") || !strings.Contains(out.String(), DefaultCaddyImage) {
		t.Fatalf("%v %s", err, out.String())
	}
	if _, statErr := os.Stat(switchingPath()); !os.IsNotExist(statErr) {
		t.Fatal("dry-run wrote a fence")
	}
}

func TestSwitchConfigUsesTheTargetImage(t *testing.T) {
	got := SwitchConfig(config.ProxyConfig{Image: "basecamp/kamal-proxy:pinned", Kind: "kamal-proxy"}, KindCaddy)
	if Image(got) != DefaultCaddyImage {
		t.Fatal(Image(got))
	}
	same := SwitchConfig(got, KindCaddy)
	if Image(same) != Image(got) {
		t.Fatal(Image(same))
	}
}

func TestProbePathTable(t *testing.T) {
	strip := false
	cases := []struct {
		prefix, health string
		stripOff       bool
		want           string
	}{
		{"/api", "/up", false, "/api/up"},
		{"/api", "/api/ready", true, "/api/ready"},
		{"/api", "/up", true, ""},
		{"/", "/health", false, "/health"},
	}
	for _, c := range cases {
		sp := RouteSpec{Options: spec.Options{PathPrefixes: []string{c.prefix}, HealthPath: c.health}}
		if c.stripOff {
			sp.Options.StripPathPrefix = &strip
		}
		if got := switchProbePath(sp); got != c.want {
			t.Fatalf("%s %s stripOff=%v got %s", c.prefix, c.health, c.stripOff, got)
		}
	}
}

func TestProbeBindTable(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "127.0.0.1"},
		{"0.0.0.0", "127.0.0.1"},
		{"::", "::1"},
		{"::1", "[::1]"},
		{"2001:db8::1", "[2001:db8::1]"},
		{"10.1.2.3", "10.1.2.3"},
	}
	for _, c := range cases {
		if got := probeBind(c.in); got != c.want {
			t.Fatalf("bind %q got %s want %s", c.in, got, c.want)
		}
	}
}

func TestProbeSplitsCSVHosts(t *testing.T) {
	got := probeList(config.ProxyConfig{}, []RouteSpec{{
		Name: "web", Targets: []string{"web:80"},
		Options: spec.Options{Hosts: []string{" A.Example, b.example, *.skip.com, * "}},
	}})
	if strings.Count(got, "\n") != 2 || !strings.Contains(got, " a.example 0 - host ") || !strings.Contains(got, " b.example 0 - host ") {
		t.Fatal(got)
	}
	if strings.Contains(got, "skip") || strings.Contains(got, "A.Example") || strings.Contains(got, "*") {
		t.Fatal(got)
	}
}

func TestPublicProbeUsesHealthTimeout(t *testing.T) {
	// Own temp dir and PATH (cmd.Env): no shared state, so it runs alongside
	// the rest; it measures a real 6s curl timeout.
	t.Parallel()
	got := probeList(config.ProxyConfig{}, []RouteSpec{{
		Name: "web", Targets: []string{"web:80"},
		Options: spec.Options{Hosts: []string{"a.test"}, HealthTimeout: 10 * time.Second},
	}})
	if !strings.Contains(got, " host 10\n") {
		t.Fatal(got)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	curl := "#!/bin/sh\nm=5\nwhile [ $# -gt 0 ]; do\n  case \"$1\" in\n    -m) m=$2; shift 2;;\n    *) shift;;\n  esac\ndone\ncase \"$m\" in *.*) m=${m%%.*};; esac\nif [ \"$m\" -lt 6 ]; then printf '000'; exit 0; fi\nsleep 6\nprintf '200'\n"
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(curl), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "probes"), []byte(got), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "after")
	cmd := exec.Command("sh", "-c", probeScript(15, 2), "sh", out, "public")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	start := time.Now()
	combined, err := cmd.CombinedOutput()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("%v %s elapsed %s", err, combined, elapsed)
	}
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "200") || elapsed < 6*time.Second || elapsed > 14*time.Second {
		t.Fatalf("%q elapsed %s", body, elapsed)
	}
}

func TestRedirectProbeChecksPublishedPort(t *testing.T) {
	https := 8443
	got := probeList(config.ProxyConfig{HTTPSPort: &https}, []RouteSpec{{
		Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}, TLS: true},
	}})
	if !strings.Contains(got, "http://127.0.0.1:80/up a.test 0 8443 redir") {
		t.Fatal(got)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	curl := "#!/bin/sh\nwhile [ $# -gt 0 ]; do case \"$1\" in -w) printf '200'; exit 0;; *) shift;; esac; done\nprintf 'HTTP/1.1 308\\r\\nLocation: https://a.test:8443/up\\r\\n\\r\\n'\n"
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(curl), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "probes"), []byte(got), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "after")
	cmd := exec.Command("sh", "-c", probeScript(5, 2), "sh", out, "all")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, combined)
	}
	body, err := os.ReadFile(out)
	if err != nil || !strings.Contains(string(body), "200") {
		t.Fatalf("%s %v", body, err)
	}
}

func TestRemoveDeletesTheRegistryEntry(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	putRegistry(t, RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}})
	if err := Remove(context.Background(), host, "web"); err != nil {
		t.Fatal(err)
	}
}

func TestKamalStateDigestMatchesTheShell(t *testing.T) {
	if isolated(t) {
		return
	}
	state, _ := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	body := []byte("[]")
	if err := os.WriteFile(filepath.Join(state, "kamal-proxy.state"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	want := KamalStateDigest(body)
	script := "tmp=$(mktemp)\ncat " + filepath.Join(state, "kamal-proxy.state") + " > \"$tmp\"\n" + hashShellScript("\"$tmp\"", "sum") + "printf '%s\\n' \"$sum\"\n"
	out, err := exec.Command("sh", "-c", script).Output()
	if err != nil || strings.TrimSpace(string(out)) != want {
		t.Fatalf("%v %q want %s", err, out, want)
	}
}

func TestFixtureSurvivesTrimmedOutput(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	raw, err := os.ReadFile("testdata/kamal-proxy-v0.10.4.state")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "kamal-proxy.state"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := readSwitchSnapshot(context.Background(), host)
	if err != nil || len(snap.specs) != 3 || snap.stateSHA != KamalStateDigest(raw) {
		t.Fatalf("%v %d %s", err, len(snap.specs), snap.stateSHA)
	}
}

func TestStaleRetainedRoutesAreRemovedBeforeReplay(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	web := RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}
	api := RouteSpec{Name: "api", Targets: []string{"api:80"}, Options: spec.Options{Hosts: []string{"b.test"}}}
	putRunningCaddy(t, state, []RouteSpec{web, api})
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRetained(t, []RouteSpec{
		{Name: "old", Targets: []string{"old:80"}, Options: spec.Options{Hosts: []string{"old.test"}}},
		{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"b.test"}}},
		{Name: "api", Targets: []string{"api:80"}, Options: spec.Options{Hosts: []string{"a.test"}}},
	})
	if err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindKamal, Config: config.ProxyConfig{Kind: "kamal-proxy"}}); err != nil {
		t.Fatal(switchDebug(err))
	}
	order, err := os.ReadFile(filepath.Join(state, "order"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(order)
	priv := strings.Index(got, "run yoho-proxy-switch-")
	pub := strings.LastIndex(got, "run yoho-proxy\n")
	dep := strings.Index(got, "deploy web")
	if priv < 0 || dep < 0 || pub < 0 || priv > dep || dep > pub {
		t.Fatalf("public container was not last:\n%s", got)
	}
	matches, _ := filepath.Glob(filepath.Join(state, "kamal-proxy.state.yoho-switch-*"))
	if len(matches) != 0 {
		t.Fatalf("yoho moved the state file: %v", matches)
	}
}

func TestDryRunIssuesNoRunPullOrVolumeCreate(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, nil)
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "pull-fail"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindKamal, DryRun: true, Out: &out, Config: config.ProxyConfig{Kind: "kamal-proxy"}})
	if err != nil || !strings.Contains(out.String(), "would pull") {
		t.Fatalf("%v %s", err, out.String())
	}
	log, _ := os.ReadFile(filepath.Join(state, "calls"))
	text := string(log)
	if strings.Contains(text, "\nrun\n") || strings.HasPrefix(text, "run\n") || strings.Contains(text, "pull") || strings.Contains(text, "volume create") {
		t.Fatalf("dry-run docker:\n%s", text)
	}
}

func TestCustomCertRetainedRouteIsRemoved(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	web := RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}
	putRunningCaddy(t, state, []RouteSpec{web})
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRetained(t, []RouteSpec{web, {Name: "old", Targets: []string{"old:80"}, Options: spec.Options{Hosts: []string{"old.test"}}}})
	raw, err := os.ReadFile(filepath.Join(state, "kamal-proxy.state"))
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte(`"tls_certificate_path":""`), []byte(`"tls_certificate_path":"/certs/old.pem"`), 1)
	if err := os.WriteFile(filepath.Join(state, "kamal-proxy.state"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseKamalState(raw); err == nil {
		t.Fatal("strict parser accepted a certificate")
	}
	if err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindKamal, Config: config.ProxyConfig{Kind: "kamal-proxy"}}); err != nil {
		t.Fatal(switchDebug(err))
	}
	order, err := os.ReadFile(filepath.Join(state, "order"))
	if err != nil || !strings.Contains(string(order), "remove old") {
		t.Fatalf("%v %s", err, order)
	}
}

func TestRetainedFixtureSurvivesTrimmedOutput(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	raw, err := os.ReadFile("testdata/kamal-proxy-v0.10.4.state")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "kamal-proxy.state"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	got, absent, err := readRetainedKamal(context.Background(), host, DefaultImage)
	if err != nil || absent || string(got) != string(raw) {
		t.Fatalf("absent %v err %v len %d want %d", absent, err, len(got), len(raw))
	}
}

func TestEmptyCaddyReplayAcceptsAbsentKamalState(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, nil)
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindKamal, Config: config.ProxyConfig{Kind: "kamal-proxy"}}); err != nil {
		t.Fatal(switchDebug(err))
	}
	if _, err := os.Stat(filepath.Join(state, "kamal-proxy.state")); !os.IsNotExist(err) {
		t.Fatalf("empty replay left a state file: %v", err)
	}
}
func TestEmptyCaddyReplayAcceptsEmptyStateArray(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, nil)
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "empty-array"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindKamal, Config: config.ProxyConfig{Kind: "kamal-proxy"}}); err != nil {
		t.Fatal(switchDebug(err))
	}
}

func TestExistingKamalStateReadFailureRollsBack(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	rt := RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}
	putRunningCaddy(t, state, []RouteSpec{rt})
	putRegistry(t, rt)
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "id"), []byte("old-id"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "state-unreadable"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Want: KindKamal, Config: config.ProxyConfig{Kind: "kamal-proxy"}})
	if err == nil {
		t.Fatal("an unreadable kamal state file was accepted")
	}
	kind, rerr := os.ReadFile(filepath.Join(state, "c", ContainerName, "kind"))
	if rerr != nil || strings.TrimSpace(string(kind)) != "caddy" {
		t.Fatalf("rollback left kind %q %v (switch %v)", kind, rerr, err)
	}
}

func TestCheckSwitchRejectsStarPrefixBeforeUpload(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "")
	writeRoute(t, state, "web", "a.test", "web:80")
	putRegistry(t, RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}, PathPrefixes: []string{"/files/*"}}})
	_, _, err := CheckSwitch(context.Background(), host, SwitchOptions{Timing: testTiming(),
		Want: KindCaddy, DryRun: true,
		Lookup: func(string) (RouteSpec, error) {
			return RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}, PathPrefixes: []string{"/files/*"}}}, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(release.Root, "proxy/switch")); !os.IsNotExist(statErr) {
		t.Fatal("uploaded or switched")
	}
}

func TestSwitchUsesTheLiveCaddySpec(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	strip := false
	putRunningCaddy(t, state, []RouteSpec{{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}, StripPathPrefix: &strip}}})
	putRegistry(t, RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}, StripPathPrefix: &strip}})
	_, specs, err := CheckSwitch(context.Background(), host, SwitchOptions{Timing: testTiming(),
		Want: KindKamal,
		Lookup: func(string) (RouteSpec, error) {
			return RouteSpec{Name: "web", Options: spec.Options{Hosts: []string{"old.example"}}}, nil
		},
	})
	if err != nil || len(specs) != 1 || specs[0].Options.StripPathPrefix == nil || *specs[0].Options.StripPathPrefix || specs[0].Options.Hosts[0] != "a.test" {
		t.Fatalf("%v %+v", err, specs)
	}
}
