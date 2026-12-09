package proxy

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/remote"
)

// fakeHost records scripts. A launched journaled operation (start.sh) is
// emulated as one that ran to done: its run.sh joins the recorded scripts.
type fakeHost struct {
	scripts   []string
	output    func(script string) string
	logDriver *string
	logErr    error
	files     map[string][]byte
}

var launchRE = regexp.MustCompile(`sh '([^']+)/start\.sh'`)

func (f *fakeHost) Name() string { return "s1" }
func (f *fakeHost) Run(_ context.Context, c remote.Cmd) error {
	f.scripts = append(f.scripts, c.Script)
	if m := launchRE.FindStringSubmatch(c.Script); m != nil && strings.Contains(c.Script, "setsid") {
		f.scripts = append(f.scripts, string(f.files[m[1]+"/run.sh"]))
		f.files[m[1]+"/journal"] = []byte("result=done\nexited=0\n")
	}
	return nil
}

// opFile returns the named file of the last uploaded operation.
func (f *fakeHost) opFile(t *testing.T, name string) string {
	t.Helper()
	var last string
	for path := range f.files {
		if strings.HasSuffix(path, "/"+name) && path > last {
			last = path
		}
	}
	if last == "" {
		t.Fatalf("no operation uploaded %s", name)
	}
	return string(f.files[last])
}

// lastWith is the last recorded script containing s.
func lastWith(t *testing.T, scripts []string, s string) string {
	t.Helper()
	for i := len(scripts) - 1; i >= 0; i-- {
		if strings.Contains(scripts[i], s) {
			return scripts[i]
		}
	}
	t.Fatalf("no script contains %q", s)
	return ""
}

func (f *fakeHost) Output(_ context.Context, c remote.Cmd) (string, error) {
	f.scripts = append(f.scripts, c.Script)
	if strings.Contains(c.Script, "command -v flock") {
		return "ok\n", nil
	}
	if strings.Contains(c.Script, "{{.LoggingDriver}}") {
		if f.logErr != nil {
			return "", f.logErr
		}
		if f.logDriver != nil {
			return *f.logDriver, nil
		}
		return "json-file", nil
	}
	if f.output != nil {
		return f.output(c.Script), nil
	}
	return "", nil
}
func (f *fakeHost) WriteFile(_ context.Context, path string, body []byte, _ os.FileMode, _ bool) error {
	if f.files == nil {
		f.files = map[string][]byte{}
	}
	f.files[path] = body
	return nil
}
func (f *fakeHost) ReadFile(_ context.Context, path string, _ bool) ([]byte, error) {
	if b, ok := f.files[path]; ok {
		return b, nil
	}
	return nil, os.ErrNotExist
}
func (f *fakeHost) Close() error { return nil }

func intp(i int) *int { return &i }

func TestRunArgsPorts(t *testing.T) {
	got := strings.Join(runArgs(config.ProxyConfig{}), " ")
	for _, want := range []string{"--publish 80:80", "--publish 443:443", "--network yoho", "--restart unless-stopped", "yoho-proxy-config:/home/kamal-proxy/.config/kamal-proxy", DefaultImage + " kamal-proxy run"} {
		if !strings.Contains(got, want) {
			t.Errorf("default args missing %q: %s", want, got)
		}
	}
	got = strings.Join(runArgs(config.ProxyConfig{HTTPPort: intp(8080), HTTPSPort: intp(0), Bind: "127.0.0.1", Image: "x/proxy:1"}), " ")
	if !strings.Contains(got, "--publish 127.0.0.1:8080:80") || strings.Contains(got, ":443") || !strings.Contains(got, "x/proxy:1 kamal-proxy run") {
		t.Errorf("custom args: %s", got)
	}
	got = strings.Join(runArgs(config.ProxyConfig{Bind: "::1"}), " ")
	if !strings.Contains(got, "--publish [::1]:80:80") {
		t.Errorf("ipv6 bind: %s", got)
	}
}

func TestRunArgsMetrics(t *testing.T) {
	off := runArgs(config.ProxyConfig{})
	on := runArgs(config.ProxyConfig{Metrics: true, Bind: "0.0.0.0"})
	got := strings.Join(on, " ")
	// Loopback only whatever Bind says; the flag goes to kamal-proxy run.
	if !strings.Contains(got, "--publish 127.0.0.1:9188:9188") || !strings.HasSuffix(got, DefaultImage+" kamal-proxy run --metrics-port 9188") {
		t.Errorf("metrics args: %s", got)
	}
	if strings.Contains(strings.Join(off, " "), "metrics") || configHash(off) == configHash(on) {
		t.Errorf("metrics off must keep the old fingerprint and differ from on: %s", off)
	}
}

func TestBootCreatesWhenMissing(t *testing.T) {
	h := &fakeHost{}
	var out bytes.Buffer
	if err := Boot(context.Background(), h, config.ProxyConfig{}, &out); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(h.scripts, "\n")
	if !strings.Contains(all, "docker network create yoho") {
		t.Error("network not ensured")
	}
	if !strings.Contains(all, "docker run -d --pull=never --label 'yoho.proxy.config=") || strings.Contains(out.String(), "recreating") {
		t.Errorf("unexpected boot script:\n%s", all)
	}
}

func TestBootIdempotentAndRecreate(t *testing.T) {
	want := configHash(runArgs(config.ProxyConfig{}))
	h := &fakeHost{output: func(string) string { return want + "|true" }}
	if err := Boot(context.Background(), h, config.ProxyConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(h.scripts, "\n"); strings.Contains(all, "docker run") || strings.Contains(all, "docker stop") {
		t.Errorf("matching proxy should be left alone:\n%s", all)
	}
	// Keeping it is locked, honors the fence and checks it is the same one.
	keep := lastWith(t, h.scripts, "yoho-proxy changed since it was read")
	if !strings.Contains(keep, "flock -w 120 9") || !strings.Contains(keep, "exit 78") || !strings.Contains(keep, "kamal-proxy list") {
		t.Errorf("keep is not locked, fenced and checked:\n%s", keep)
	}

	h = &fakeHost{output: func(string) string { return want + "|false" }}
	_ = Boot(context.Background(), h, config.ProxyConfig{}, nil)
	if all := strings.Join(h.scripts, "\n"); !strings.Contains(all, "docker start \"$cid\"") {
		t.Errorf("stopped proxy should be started:\n%s", all)
	}

	h = &fakeHost{output: func(string) string { return "old|true" }}
	var out bytes.Buffer
	_ = Boot(context.Background(), h, config.ProxyConfig{}, &out)
	run, settle := h.opFile(t, "run.sh"), h.opFile(t, "settle.sh")
	if !strings.Contains(run, "docker rename \"$old\" yoho-proxy-old") || !strings.Contains(run, "docker run -d") || !strings.Contains(settle, "docker rename \"$old\" yoho-proxy\n") {
		t.Errorf("changed proxy should be recreated:\n%s\n%s", run, settle)
	}
	if !strings.Contains(out.String(), "downtime") {
		t.Errorf("missing downtime warning: %q", out.String())
	}
}

func TestBootOnRebootOnlyWhenRecreating(t *testing.T) {
	want := configHash(runArgs(config.ProxyConfig{}))
	for _, tc := range []struct{ state, calls string }{
		{"", ""},              // first boot
		{want + "|true", ""},  // unchanged
		{want + "|false", ""}, // plain start
		{"old|true", "pre-proxy-reboot,run,post-proxy-reboot"}, // recreate
	} {
		var calls []string
		h := &fakeHost{output: func(string) string { return tc.state }}
		opts := BootOptions{OnReboot: func(_ context.Context, name string) error {
			if name == "post-proxy-reboot" && strings.Contains(strings.Join(h.scripts, "\n"), "docker run -d") {
				calls = append(calls, "run")
			}
			calls = append(calls, name)
			return nil
		}}
		if err := BootWith(context.Background(), h, config.ProxyConfig{}, nil, opts); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(calls, ","); got != tc.calls {
			t.Errorf("state %q: calls %q, want %q", tc.state, got, tc.calls)
		}
	}

	// A failing pre-proxy-reboot leaves the Proxy alone.
	h := &fakeHost{output: func(string) string { return "old|true" }}
	err := BootWith(context.Background(), h, config.ProxyConfig{}, nil, BootOptions{OnReboot: func(context.Context, string) error {
		return errors.New("hook pre-proxy-reboot failed (exit 1), aborting")
	}})
	if err == nil || !strings.Contains(err.Error(), "pre-proxy-reboot") || strings.Contains(strings.Join(h.scripts, "\n"), "docker run") {
		t.Fatalf("err = %v\n%s", err, strings.Join(h.scripts, "\n"))
	}
}

func TestBootLoggingDriverCompatibility(t *testing.T) {
	for _, driver := range []string{"json-file", "local", "fluentd", "syslog", "journald", "awslogs", "none", "custom/plugin:latest"} {
		t.Run(driver, func(t *testing.T) {
			h := &fakeHost{logDriver: &driver}
			if err := Boot(context.Background(), h, config.ProxyConfig{}, nil); err != nil {
				t.Fatal(err)
			}
			script := lastWith(t, h.scripts, "docker run")
			rotates := driver == "json-file" || driver == "local"
			if strings.Contains(script, "'--log-opt' 'max-size=10m'") != rotates {
				t.Fatalf("rotation options incompatible with %s:\n%s", driver, script)
			}
			if strings.Contains(script, "--log-driver") {
				t.Fatal("Proxy must inherit the daemon default logging driver")
			}
			want := configHash(runArgsForDriver(config.ProxyConfig{}, driver))
			if !strings.Contains(script, "'yoho.proxy.config="+want+"'") {
				t.Fatal("config fingerprint does not match effective run arguments")
			}
			if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
				t.Fatalf("invalid POSIX script: %v %s", err, out)
			}
		})
	}
}

func TestLoggingDriverPlanAndBootAgree(t *testing.T) {
	driver := "fluentd"
	cfg := config.ProxyConfig{}
	want := configHash(runArgsForDriver(cfg, driver))
	h := &fakeHost{logDriver: &driver, output: func(string) string { return want + "|true" }}
	need, _, err := NeedsBoot(context.Background(), h, cfg)
	if err != nil || need {
		t.Fatalf("matching effective configuration: need=%v err=%v", need, err)
	}
	if err := Boot(context.Background(), h, cfg, nil); err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(h.scripts, "\n"); strings.Contains(all, "docker run") || strings.Contains(all, "docker stop") {
		t.Fatalf("matching Proxy was recreated: %s", all)
	}
}

func TestLegacyLoggingFingerprintDoesNotRecreateProxy(t *testing.T) {
	want := configHash(runArgs(config.ProxyConfig{}))
	h := &fakeHost{logErr: errors.New("logging inspection unavailable"), output: func(string) string { return want + "|true" }}
	need, _, err := NeedsBoot(context.Background(), h, config.ProxyConfig{})
	if err != nil || need {
		t.Fatalf("existing matching Proxy: need=%v err=%v", need, err)
	}
	if err := Boot(context.Background(), h, config.ProxyConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(h.scripts, "\n"); strings.Contains(all, "LoggingDriver") || strings.Contains(all, "docker run") {
		t.Fatalf("existing matching Proxy should remain unchanged: %s", all)
	}
}

func TestNonRotatingProxySurvivesDaemonDriverChange(t *testing.T) {
	cfg := config.ProxyConfig{}
	want := configHash(runArgsForDriver(cfg, "fluentd"))
	for _, next := range []string{"json-file", "local"} {
		t.Run(next, func(t *testing.T) {
			h := &fakeHost{logDriver: &next, output: func(string) string { return want + "|true" }}
			need, _, err := NeedsBoot(context.Background(), h, cfg)
			if err != nil || need {
				t.Fatalf("daemon default change would recreate existing Proxy: need=%v err=%v", need, err)
			}
			if err := Boot(context.Background(), h, cfg, nil); err != nil {
				t.Fatal(err)
			}
			if all := strings.Join(h.scripts, "\n"); strings.Contains(all, "LoggingDriver") || strings.Contains(all, "docker run") || strings.Contains(all, "docker stop") {
				t.Fatalf("matching non-rotating Proxy was changed: %s", all)
			}
		})
	}
}

func TestLoggingInspectionFailsBeforeProxyMutation(t *testing.T) {
	cause := errors.New("logging inspection failed")
	for _, empty := range []bool{false, true} {
		h := &fakeHost{logErr: cause}
		if empty {
			driver := ""
			h.logDriver, h.logErr = &driver, nil
		}
		err := Boot(context.Background(), h, config.ProxyConfig{}, nil)
		if err == nil || (!empty && !errors.Is(err, cause)) {
			t.Fatalf("logging error lost: %v", err)
		}
		if all := strings.Join(h.scripts, "\n"); strings.Contains(all, "docker run") || strings.Contains(all, "docker stop") || strings.Contains(all, "docker rename") {
			t.Fatalf("Proxy changed before logging inspection succeeded: %s", all)
		}
		if _, _, err := NeedsBoot(context.Background(), h, config.ProxyConfig{}); err == nil {
			t.Fatal("plan silently ignored failed logging inspection")
		}
	}
}

func TestDeployArgs(t *testing.T) {
	h := &fakeHost{}
	err := Deploy(context.Background(), h, "shop-production-web", "yoho-shop-production-web-2:3000", DeployOptions{
		Hosts: []string{"a.example.com", "b.example.com"}, HealthPath: "/up", TLS: true,
		DeployTimeout: 30 * time.Second, DrainTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "'docker' 'exec' 'yoho-proxy' 'kamal-proxy' 'deploy' 'shop-production-web' '--target' 'yoho-shop-production-web-2:3000' '--host' 'a.example.com' '--host' 'b.example.com' '--health-check-path' '/up' '--tls' '--deploy-timeout' '30s' '--drain-timeout' '10s'"
	if !strings.Contains(h.scripts[0], want) || !strings.Contains(h.scripts[0], "flock -s -w 120 9") || !strings.Contains(h.scripts[0], "yoho.proxy.kind") {
		t.Errorf("deploy script lost the argv or the shared lock:\n%s", h.scripts[0])
	}
	if err := Deploy(context.Background(), h, "x", "y:1", DeployOptions{TLS: true}); err == nil {
		t.Error("tls without hosts should fail")
	}
	if err := Deploy(context.Background(), h, "x", "y:1", DeployOptions{TLSOnDemandURL: "/allow"}); err == nil {
		t.Error("tls-on-demand-url without tls should fail")
	}
	if err := Deploy(context.Background(), h, "x", "y:1", DeployOptions{TLS: true, Hosts: []string{"a.example.com"}, TLSOnDemandURL: "/allow"}); err == nil {
		t.Error("tls-on-demand-url with hosts should fail")
	}
	if err := Remove(context.Background(), h, "x"); err != nil || !strings.Contains(h.scripts[len(h.scripts)-1], "'remove' 'x'") {
		t.Errorf("remove: %v %v", err, h.scripts)
	}
}

func TestParseRoutesAndList(t *testing.T) {
	out := `{"b-web":{"hosts":["*"],"targets":["c-1:3000","c-2:3000"],"state":"running","tls":true},"a-web":{"hosts":["a.example.com"],"targets":["c-3:80"],"state":"stopped"}}`
	rs, err := ParseRoutes(out)
	if err != nil || len(rs) != 2 {
		t.Fatalf("%v %v", rs, err)
	}
	if rs[0].Service != "a-web" || rs[0].State != "stopped" || rs[1].Target != "c-1:3000,c-2:3000" || !rs[1].TLS {
		t.Errorf("%+v", rs)
	}
	if rs, err := ParseRoutes("  \n"); err != nil || rs != nil {
		t.Errorf("empty: %v %v", rs, err)
	}
	if _, err := ParseRoutes("not json"); err == nil {
		t.Error("want parse error")
	}
	h := &fakeHost{output: func(string) string { return out }}
	rs, err = List(context.Background(), h)
	if err != nil || len(rs) != 2 || !strings.Contains(h.scripts[0], "docker exec yoho-proxy kamal-proxy list --json") {
		t.Errorf("%v %v %v", rs, err, h.scripts)
	}
}

func TestListMissingProxy(t *testing.T) {
	// Successful container listing confirms absence without swallowing errors.
	h := &fakeHost{output: func(string) string { return "null" }}
	rs, err := List(context.Background(), h)
	if err != nil || rs != nil {
		t.Errorf("missing proxy: %v %v", rs, err)
	}
	if !strings.Contains(h.scripts[0], "docker container ls -a --filter 'name=^/yoho-proxy$'") || strings.Contains(h.scripts[0], "|| exit 0") {
		t.Errorf("no existence guard: %q", h.scripts[0])
	}
}

func TestNeedsBoot(t *testing.T) {
	ctx := context.Background()
	cfg := config.ProxyConfig{}
	want := configHash(runArgs(cfg))
	for _, tc := range []struct {
		state string
		need  bool
		why   string
	}{
		{"", true, "missing"},
		{"deadbeef|true", true, "configuration changed"},
		{want + "|false", true, "stopped"},
		{want + "|true", false, ""},
	} {
		h := &fakeHost{output: func(string) string { return tc.state }}
		need, why, err := NeedsBoot(ctx, h, cfg)
		if err != nil || need != tc.need || !strings.Contains(why, tc.why) {
			t.Errorf("%q: %v %q %v", tc.state, need, why, err)
		}
		for _, s := range h.scripts {
			if strings.Contains(s, "docker run") || strings.Contains(s, "docker rm") {
				t.Errorf("NeedsBoot must be read-only: %s", s)
			}
		}
	}
}

func TestBootWithSkipNetwork(t *testing.T) {
	h := &fakeHost{}
	if err := BootWith(context.Background(), h, config.ProxyConfig{}, nil, BootOptions{SkipNetwork: true}); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(h.scripts, "\n")
	// No network is created or listed; the plan names only yoho, which the
	// container is started on, so nothing is connected either.
	if strings.Contains(all, "docker network create") || strings.Contains(all, "docker network ls") {
		t.Errorf("network must be left alone:\n%s", all)
	}
	if !strings.Contains(all, "docker run -d") {
		t.Errorf("proxy not booted:\n%s", all)
	}
}

func TestBootRecreateRestoresOldProxyOnFailure(t *testing.T) {
	h := &fakeHost{output: func(string) string { return "old|true" }}
	if err := Boot(context.Background(), h, config.ProxyConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	run, settle := h.opFile(t, "run.sh"), h.opFile(t, "settle.sh")
	stop := strings.Index(run, "docker stop \"$old\"")
	ren := strings.Index(run, "docker rename \"$old\" yoho-proxy-old")
	start := strings.Index(run, "docker run -d")
	rm := strings.Index(run, "docker rm -f \"$old\"")
	verify := strings.Index(run, "begin verify")
	if !(stop >= 0 && stop < ren && ren < start && start < verify && verify < rm) {
		t.Fatalf("bad recreate order; the old proxy must stay until the new one is verified:\n%s", run)
	}
	// A failed run (trap) rolls back: the replacement goes, the recorded
	// Proxy gets its name back and starts.
	for _, want := range []string{"undo_run_new", "docker rename \"$old\" yoho-proxy\n", "docker start \"$old\"", "trap on_exit EXIT"} {
		if !strings.Contains(settle+run, want) {
			t.Errorf("no rollback (%s):\n%s", want, settle)
		}
	}
	for _, s := range []string{run, settle} {
		if out, err := exec.Command("sh", "-n", "-c", s).CombinedOutput(); err != nil {
			t.Errorf("sh -n: %v %s", err, out)
		}
	}
}

func TestBootRecreateIsLockedAndRechecked(t *testing.T) {
	h := &fakeHost{output: func(string) string { return "old|true" }}
	if err := Boot(context.Background(), h, config.ProxyConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	start, run := h.opFile(t, "start.sh"), h.opFile(t, "run.sh")
	if !strings.Contains(start, "flock -w 120 ") {
		t.Fatalf("the boot does not hold the proxy lock:\n%s", start)
	}
	fence := strings.Index(run, "begin fence")
	recheck := strings.Index(run, "if [ \"$l\" != 'old' ]; then conflict")
	clear := strings.Index(run, "begin clear_old")
	stop := strings.Index(run, "docker stop")
	if !(fence >= 0 && fence < recheck && recheck < clear && clear < stop) {
		t.Fatalf("bad fence/recheck order:\n%s", run)
	}
	if out, err := exec.Command("sh", "-n", "-c", run).CombinedOutput(); err != nil {
		t.Errorf("sh -n: %v %s", err, out)
	}
}

// runLockSnippet runs the generated lock snippet followed by body in sh, with
// PATH optionally restricted so flock is hidden (forcing the mkdir fallback).
func runLockSnippet(t *testing.T, base, body string, hideFlock bool) (string, error) {
	t.Helper()
	script := "set -eu\n" + proxyLockScript(base) + body
	if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v %s", err, out)
	}
	cmd := exec.Command("sh", "-c", script)
	if hideFlock {
		cmd.Env = noFlockEnv(t)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// noFlockEnv returns an environment whose PATH is a shim dir with only the
// tools the lock snippet needs, so flock is hidden.
func noFlockEnv(t *testing.T) []string {
	t.Helper()
	bin := t.TempDir()
	for _, n := range []string{"mkdir", "rmdir", "dirname", "sleep", "sh"} {
		p, err := exec.LookPath(n)
		if err != nil {
			t.Skipf("no %s", n)
		}
		if err := os.Symlink(p, bin+"/"+n); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"PATH=" + bin}
}

func TestProxyLockMkdirFallback(t *testing.T) {
	base := t.TempDir() + "/sub/proxy"
	out, err := runLockSnippet(t, base, "echo held\n", true)
	if err != nil || !strings.Contains(out, "held") {
		t.Fatalf("lock run: %v %s", err, out)
	}
	if _, err := os.Stat(base + ".lock.d"); err == nil {
		t.Error("lock dir not removed on exit")
	}
	// A lock dir left behind (even by a dead holder) is never reclaimed.
	if err := os.Mkdir(base+".lock.d", 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := "waited=119\n"
	script := "set -eu\n" + strings.Replace(proxyLockScript(base), "waited=0\n", cmd, 1) + "echo acquired\n"
	stale := exec.Command("sh", "-c", script)
	stale.Env = noFlockEnv(t)
	got, err := stale.CombinedOutput()
	if err == nil || strings.Contains(string(got), "acquired") || !strings.Contains(string(got), "rmdir") {
		t.Fatalf("stale lock must fail with guidance, got err=%v %s", err, got)
	}
	if _, err := os.Stat(base + ".lock.d"); err != nil {
		t.Error("foreign lock dir must not be removed")
	}
}

func TestProxyLockFlock(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock")
	}
	base := t.TempDir() + "/proxy"
	out, err := runLockSnippet(t, base, "echo held\n", false)
	if err != nil || !strings.Contains(out, "held") {
		t.Fatalf("flock run: %v %s", err, out)
	}
}

func TestServiceDeployOptionsHealthProbe(t *testing.T) {
	port, timeout := 9090, "750ms"
	p := config.ServiceProxy{Port: 3000, HealthPath: "/ready", HealthPort: &port, HealthTimeout: &timeout, DeployTimeout: 47, DrainTimeout: 19}
	o, err := ServiceDeployOptions(p)
	if err != nil {
		t.Fatal(err)
	}
	if o.HealthPort != 9090 || o.HealthTimeout != 750*time.Millisecond || o.DeployTimeout != 47*time.Second || o.DrainTimeout != 19*time.Second {
		t.Fatalf("mapped options %+v", o)
	}
	h := &fakeHost{}
	if err = Deploy(context.Background(), h, "shop-production-web", "a:3000,b:3000", o); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"'--target' 'a:3000,b:3000'", "'--health-check-port' '9090'", "'--health-check-timeout' '750ms'", "'--deploy-timeout' '47s'", "'--drain-timeout' '19s'"} {
		if !strings.Contains(h.scripts[0], s) {
			t.Errorf("missing %s in %s", s, h.scripts[0])
		}
	}
	o, err = ServiceDeployOptions(config.ServiceProxy{Port: 3000, DeployTimeout: 47, DrainTimeout: 19})
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(DeployArgs("web", "a:3000", o), " ")
	if strings.Contains(args, "--health-check-port") || strings.Contains(args, "--health-check-timeout") {
		t.Fatalf("legacy defaults overridden: %s", args)
	}
	port = 0
	if _, err = ServiceDeployOptions(p); err == nil {
		t.Fatal("invalid port accepted")
	}
	port = 9090
	timeout = "0s"
	if _, err = ServiceDeployOptions(p); err == nil {
		t.Fatal("invalid timeout accepted")
	}
}

func TestServiceDeployOptionsCustomDomains(t *testing.T) {
	p := config.ServiceProxy{Port: 3000, TLS: true, CustomDomains: &config.CustomDomains{Allow: "/custom-domains/allow"}}
	o, err := ServiceDeployOptions(p)
	if err != nil {
		t.Fatal(err)
	}
	if o.TLSOnDemandURL != "/custom-domains/allow" || len(o.Hosts) != 0 || !o.TLS {
		t.Fatalf("mapped options %+v", o)
	}
	h := &fakeHost{}
	if err = Deploy(context.Background(), h, "shop-production-web", "a:3000", o); err != nil {
		t.Fatal(err)
	}
	want := "'--tls' '--tls-on-demand-url' '/custom-domains/allow'"
	if !strings.Contains(h.scripts[0], want) || strings.Contains(h.scripts[0], "--host") {
		t.Fatalf("args %s", h.scripts[0])
	}
	if _, err = ServiceDeployOptions(config.ServiceProxy{TLS: true, Hosts: []string{"a.example.com"}, CustomDomains: &config.CustomDomains{Allow: "/allow"}}); err == nil {
		t.Fatal("hosts + custom_domains accepted")
	}
}

// A recreated Proxy rejoins the scoped Apps' own networks.
func TestBootReattachesAppNetworks(t *testing.T) {
	h := &fakeHost{}
	if err := Boot(context.Background(), h, config.ProxyConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(h.scripts, "\n")
	for _, want := range []string{
		"docker network ls --filter label=" + LabelAttach + "=1",
		"docker network connect \"$net\" " + ContainerName,
		"proxy is not on network $net",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("no verified reattach (%s):\n%s", want, all)
		}
	}
}

func TestTLSStaging(t *testing.T) {
	for _, staging := range []bool{false, true} {
		o, err := ServiceDeployOptions(config.ServiceProxy{TLS: true, TLSStaging: staging, Hosts: []string{"example.com"}})
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Join(DeployArgs("app", "web:80", o), " ")
		if strings.Contains(args, "--tls-staging") != staging {
			t.Fatal(args)
		}
	}
	if err := Deploy(context.Background(), &fakeHost{}, "app", "web:80", DeployOptions{TLSStaging: true}); err == nil {
		t.Fatal("staging without TLS accepted")
	}
}

func TestServiceDeployOptionsPathPrefixes(t *testing.T) {
	// Default/omitted emits neither --path-prefix nor --strip-path-prefix.
	o, err := ServiceDeployOptions(config.ServiceProxy{Hosts: []string{"app.example.com"}, Port: 8080})
	if err != nil {
		t.Fatal(err)
	}
	args := DeployArgs("api", "a:8080", o)
	if joined := strings.Join(args, " "); strings.Contains(joined, "--path-prefix") || strings.Contains(joined, "--strip-path-prefix") {
		t.Fatalf("unexpected flags on default proxy: %s", joined)
	}

	// Explicit path_prefixes with strip_path_prefix: false emits repeatable --path-prefix and single-token --strip-path-prefix=false.
	stripFalse := false
	o, err = ServiceDeployOptions(config.ServiceProxy{
		Hosts:           []string{"app.example.com"},
		PathPrefixes:    []string{"/v1/", "/healthz", "/mcp"},
		StripPathPrefix: &stripFalse,
		Port:            8080,
	})
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{}
	if err := Deploy(context.Background(), h, "shop-production-api", "a:8080", o); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"'--host' 'app.example.com'",
		"'--path-prefix' '/v1'",
		"'--path-prefix' '/healthz'",
		"'--path-prefix' '/mcp'",
		"'--strip-path-prefix=false'",
	} {
		if !strings.Contains(h.scripts[0], want) {
			t.Errorf("missing %s in %s", want, h.scripts[0])
		}
	}

	// Explicit strip_path_prefix: true matches kamal-proxy default and omits flag.
	stripTrue := true
	o, err = ServiceDeployOptions(config.ServiceProxy{
		Hosts:           []string{"app.example.com"},
		PathPrefixes:    []string{"/v1"},
		StripPathPrefix: &stripTrue,
	})
	if err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(DeployArgs("api", "a:8080", o), " "); strings.Contains(joined, "--strip-path-prefix") {
		t.Fatalf("unexpected --strip-path-prefix for true: %s", joined)
	}

	// Direct Deploy refuses TLS on non-root path prefixes.
	if err := Deploy(context.Background(), &fakeHost{}, "api", "a:8080", DeployOptions{
		Hosts:        []string{"app.example.com"},
		PathPrefixes: []string{"/v1"},
		TLS:          true,
	}); err == nil {
		t.Fatal("Deploy accepted TLS without root path")
	}
}

func TestServiceDeployOptionsTraffic(t *testing.T) {
	timeout, on, off := 120, true, false
	var maxReq, maxResp, mem int64 = 10 << 20, 0, 2 << 20
	p := config.ServiceProxy{Port: 8080, ResponseTimeout: &timeout, Buffering: &config.ProxyBuffering{
		Requests: &on, Responses: &off, MaxRequestBody: &maxReq, MaxResponseBody: &maxResp, Memory: &mem,
	}}
	o, err := ServiceDeployOptions(p)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(DeployArgs("web", "a:8080", o), " ")
	for _, s := range []string{"--target-timeout 2m0s", "--buffer-requests=true", "--buffer-responses=false", "--max-request-body 10485760", "--max-response-body 0", "--buffer-memory 2097152"} {
		if !strings.Contains(args, s) {
			t.Errorf("missing %q in %s", s, args)
		}
	}
	on = false // options must not alias the config
	if *o.BufferRequests != true {
		t.Fatal("BufferRequests aliases config")
	}

	o, err = ServiceDeployOptions(config.ServiceProxy{Port: 8080})
	if err != nil {
		t.Fatal(err)
	}
	args = strings.Join(DeployArgs("web", "a:8080", o), " ")
	for _, s := range []string{"--target-timeout", "--buffer-", "--max-request-body", "--max-response-body"} {
		if strings.Contains(args, s) {
			t.Errorf("omitted settings must keep kamal-proxy defaults, got %q in %s", s, args)
		}
	}

	bad := []config.ServiceProxy{
		{ResponseTimeout: new(0)},
		{Buffering: &config.ProxyBuffering{MaxRequestBody: new(int64(-1))}},
		{Buffering: &config.ProxyBuffering{MaxResponseBody: new(int64(-1))}},
		{Buffering: &config.ProxyBuffering{Memory: new(int64(0))}},
		{ResponseTimeout: new(10_000_000_000)},
		{Buffering: &config.ProxyBuffering{MaxRequestBody: new(int64(1))}},
		{Buffering: &config.ProxyBuffering{Requests: new(false), MaxRequestBody: new(int64(1))}},
		{Buffering: &config.ProxyBuffering{MaxResponseBody: new(int64(1))}},
	}
	for i, b := range bad {
		if _, err := ServiceDeployOptions(b); err == nil {
			t.Errorf("case %d: invalid traffic setting accepted", i)
		}
	}
}
