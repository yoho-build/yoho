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

func TestRunArgsClientTimeouts(t *testing.T) {
	strp := func(s string) *string { return &s }
	off := runArgs(config.ProxyConfig{})
	if s := strings.Join(off, " "); strings.Contains(s, "timeout") {
		t.Fatalf("omitted timeouts must not emit flags: %s", s)
	}
	on := runArgs(config.ProxyConfig{
		Metrics:            true,
		ReadHeaderTimeout:  strp("15s"),
		IdleTimeout:        strp("120s"),
		RequestBodyTimeout: strp("0"),
	})
	got := strings.Join(on, " ")
	wantSuffix := DefaultImage + " kamal-proxy run --metrics-port 9188 --read-header-timeout 15s --idle-timeout 2m0s --request-body-timeout 0s"
	if !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("timeout args = %q, want suffix %q", got, wantSuffix)
	}
	// Equivalent spellings ("120s" vs "2m", "0" vs "0s") must share the fingerprint.
	same := runArgs(config.ProxyConfig{
		Metrics:            true,
		ReadHeaderTimeout:  strp("15s"),
		IdleTimeout:        strp("2m"),
		RequestBodyTimeout: strp("0s"),
	})
	if configHash(on) != configHash(same) {
		t.Fatalf("equivalent timeout durations should share config hash")
	}
	if configHash(off) == configHash(on) {
		t.Fatalf("timeouts must participate in config hash")
	}
}

func TestSecurityAdvisorySurfacedWithoutBlocking(t *testing.T) {
	ctx := context.Background()
	// Running a vulnerable image even when pinned (label == want) must warn in
	// BootWith and report Drift in PlanBoot without blocking or forcing recreate.
	vulnCfg := config.ProxyConfig{Image: "basecamp/kamal-proxy:v0.10.0"}
	h := &fakeHost{output: func(string) string {
		return configHash(runArgs(vulnCfg)) + "|true|basecamp/kamal-proxy:v0.10.0|80/tcp=0.0.0.0,443/tcp=0.0.0.0,|running"
	}}
	bp, err := PlanBoot(ctx, h, vulnCfg, BootOptions{})
	if err != nil {
		t.Fatalf("PlanBoot must not block deploy: %v", err)
	}
	if bp.Need || bp.Recreate {
		t.Fatalf("PlanBoot must not force recreate: %+v", bp)
	}
	if !strings.Contains(bp.Drift, "SECURITY:") || !strings.Contains(bp.Drift, "GHSA-g5gj-723m-2f9x") || !strings.Contains(bp.Drift, "GHSA-g8jf-9mcc-x4f2") {
		t.Fatalf("PlanBoot missing security drift: %+v", bp)
	}
	var out bytes.Buffer
	if err := BootWith(ctx, h, vulnCfg, &out, BootOptions{}); err != nil {
		t.Fatalf("BootWith must not block deploy: %v", err)
	}
	if !strings.Contains(out.String(), "SECURITY:") || !strings.Contains(out.String(), "GHSA-g8jf-9mcc-x4f2") {
		t.Fatalf("BootWith missing security warning: %q", out.String())
	}
	// Drifted vulnerable image includes SECURITY in driftNotice.
	if got := driftNotice("basecamp/kamal-proxy:v0.10.4", DefaultImage, config.ProxyConfig{}); !strings.Contains(got, "SECURITY:") || !strings.Contains(got, "GO-2026-7037..7052") {
		t.Fatalf("driftNotice(v0.10.4) = %q", got)
	}
	// Safe image produces no SECURITY prefix.
	if got := driftNotice("basecamp/kamal-proxy:v0.10.5", "basecamp/kamal-proxy:v0.10.6", config.ProxyConfig{}); strings.Contains(got, "SECURITY:") {
		t.Fatalf("driftNotice(v0.10.5) unexpectedly flagged security: %q", got)
	}
	// Creating a missing Proxy with an unsafe image warns in PlanBoot and BootWith.
	unsafeCfg := config.ProxyConfig{Image: "basecamp/kamal-proxy:v0.10.4"}
	hMissing := &fakeHost{}
	bpMissing, err := PlanBoot(ctx, hMissing, unsafeCfg, BootOptions{})
	if err != nil || !bpMissing.Create || !strings.Contains(bpMissing.Reason, "SECURITY:") {
		t.Fatalf("PlanBoot create unsafe = %+v err=%v", bpMissing, err)
	}
	out.Reset()
	if err := BootWith(ctx, hMissing, unsafeCfg, &out, BootOptions{}); err != nil {
		t.Fatalf("BootWith create unsafe: %v", err)
	}
	if !strings.Contains(out.String(), "SECURITY:") {
		t.Fatalf("BootWith create unsafe missing warning: %q", out.String())
	}
	// Forced downgrade to an unsafe image warns in PlanBoot and BootWith.
	hSafe := &fakeHost{output: func(string) string {
		return configHash(runArgs(config.ProxyConfig{})) + "|true|" + DefaultImage + "|80/tcp=0.0.0.0,443/tcp=0.0.0.0,|running"
	}}
	bpDown, err := PlanBoot(ctx, hSafe, unsafeCfg, BootOptions{Recreate: true, AllowDowngrade: true})
	if err != nil || !bpDown.Recreate || !strings.Contains(bpDown.Reason, "SECURITY:") {
		t.Fatalf("PlanBoot forced downgrade unsafe = %+v err=%v", bpDown, err)
	}
	out.Reset()
	if err := BootWith(ctx, hSafe, unsafeCfg, &out, BootOptions{Recreate: true, AllowDowngrade: true}); err != nil {
		t.Fatalf("BootWith forced downgrade unsafe: %v", err)
	}
	if !strings.Contains(out.String(), "SECURITY:") {
		t.Fatalf("BootWith forced downgrade unsafe missing warning: %q", out.String())
	}
}

func TestRejectUnsupportedTimeoutFlagsBeforeSwap(t *testing.T) {
	ctx := context.Background()
	strp := func(s string) *string { return &s }
	badCfg := config.ProxyConfig{
		Image:       "basecamp/kamal-proxy:v0.10.1",
		IdleTimeout: strp("120s"),
	}
	h := &fakeHost{}
	if _, err := PlanBoot(ctx, h, badCfg, BootOptions{Recreate: true}); err == nil || !strings.Contains(err.Error(), "v0.10.2") {
		t.Fatalf("PlanBoot must reject timeout on v0.10.1, got %v", err)
	}
	if err := BootWith(ctx, h, badCfg, nil, BootOptions{Recreate: true}); err == nil || !strings.Contains(err.Error(), "v0.10.2") {
		t.Fatalf("BootWith must reject timeout on v0.10.1, got %v", err)
	}
	if len(h.scripts) != 0 {
		t.Fatalf("rejected BootWith must not run any docker commands, ran: %v", h.scripts)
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
		opts := BootOptions{Recreate: true, OnReboot: func(_ context.Context, name string) error {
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
	err := BootWith(context.Background(), h, config.ProxyConfig{}, nil, BootOptions{Recreate: true, OnReboot: func(context.Context, string) error {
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

func TestBootWithKeepsExistingProxyWithoutRecreate(t *testing.T) {
	ctx := context.Background()
	older := config.ProxyConfig{Image: "basecamp/kamal-proxy:v0.10.2"}
	newer := config.ProxyConfig{Image: "basecamp/kamal-proxy:v0.10.4"}
	metrics := config.ProxyConfig{Metrics: true}

	for _, tc := range []struct {
		name    string
		state   string
		cfg     config.ProxyConfig
		wantOut string
		started bool
	}{
		{
			name:    "upgrade skipped while running",
			state:   configHash(runArgs(older)) + "|true|" + older.Image,
			cfg:     newer,
			wantOut: "upgrade v0.10.2 -> v0.10.4 available",
		},
		{
			name:    "downgrade skipped while running",
			state:   configHash(runArgs(newer)) + "|true|" + newer.Image,
			cfg:     older,
			wantOut: "downgrade v0.10.4 -> v0.10.2 skipped",
		},
		{
			name:    "config drift skipped while running",
			state:   configHash(runArgs(config.ProxyConfig{})) + "|true|" + DefaultImage,
			cfg:     metrics,
			wantOut: "proxy configuration differs",
		},
		{
			name:    "stopped drifted proxy started without recreate",
			state:   configHash(runArgs(newer)) + "|false|" + newer.Image,
			cfg:     older,
			wantOut: "downgrade v0.10.4 -> v0.10.2 skipped",
			started: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &fakeHost{output: func(string) string { return tc.state }}
			var out bytes.Buffer
			hookCalled := false
			err := BootWith(ctx, h, tc.cfg, &out, BootOptions{
				OnReboot: func(context.Context, string) error {
					hookCalled = true
					return nil
				},
			})
			if err != nil {
				t.Fatalf("BootWith: %v", err)
			}
			if hookCalled {
				t.Error("OnReboot must not run when Recreate is false")
			}
			all := strings.Join(h.scripts, "\n")
			for _, forbidden := range []string{"docker pull", "docker stop", "docker rename yoho-proxy yoho-proxy-old", "docker run -d"} {
				if strings.Contains(all, forbidden) {
					t.Errorf("unexpected %q without Recreate:\n%s", forbidden, all)
				}
			}
			if strings.Contains(all, "docker start yoho-proxy") != tc.started {
				t.Errorf("started=%v, scripts:\n%s", tc.started, all)
			}
			if !strings.Contains(out.String(), tc.wantOut) || !strings.Contains(out.String(), "--force") {
				t.Errorf("output %q missing %q or --force", out.String(), tc.wantOut)
			}
			if strings.Contains(tc.wantOut, "downgrade") && !strings.Contains(out.String(), "yoho upgrade") {
				t.Errorf("downgrade notice should suggest `yoho upgrade`: %q", out.String())
			}
		})
	}

	// Missing proxy without Recreate still boots, and its locked script keeps
	// any concurrently created proxy instead of stopping/renaming it.
	h := &fakeHost{}
	if err := BootWith(ctx, h, config.ProxyConfig{}, nil, BootOptions{}); err != nil {
		t.Fatalf("first boot without Recreate: %v", err)
	}
	script := h.scripts[len(h.scripts)-1]
	if !strings.Contains(script, "docker run -d") {
		t.Fatalf("first boot did not run container:\n%s", script)
	}
	if strings.Contains(script, "docker stop yoho-proxy") || strings.Contains(script, "docker rename yoho-proxy yoho-proxy-old") {
		t.Fatalf("non-Recreate lock script must not replace an existing container:\n%s", script)
	}
	if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("invalid POSIX script: %v %s", err, out)
	}
}

func TestBootRefusesDowngradeWithoutAllowDowngrade(t *testing.T) {
	ctx := context.Background()
	older := config.ProxyConfig{Image: "basecamp/kamal-proxy:v0.10.2"}
	newer := config.ProxyConfig{Image: "basecamp/kamal-proxy:v0.10.4"}
	state := configHash(runArgs(newer)) + "|true|" + newer.Image

	h := &fakeHost{output: func(string) string { return state }}
	hookCalled := false
	err := BootWith(ctx, h, older, nil, BootOptions{
		Recreate: true,
		OnReboot: func(context.Context, string) error {
			hookCalled = true
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "newer than the configured") || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("want downgrade refusal, got %v", err)
	}
	if hookCalled {
		t.Fatal("OnReboot ran on refused downgrade")
	}
	all := strings.Join(h.scripts, "\n")
	if strings.Contains(all, "docker pull") || strings.Contains(all, "docker stop") || strings.Contains(all, "docker run") {
		t.Fatalf("refused downgrade touched container or pulled image:\n%s", all)
	}

	// AllowDowngrade permits recreating.
	h2 := &fakeHost{output: func(string) string { return state }}
	if err := BootWith(ctx, h2, older, nil, BootOptions{Recreate: true, AllowDowngrade: true}); err != nil {
		t.Fatalf("AllowDowngrade: %v", err)
	}
	if !strings.Contains(strings.Join(h2.scripts, "\n"), "docker run -d") {
		t.Fatalf("AllowDowngrade did not recreate:\n%s", strings.Join(h2.scripts, "\n"))
	}
}

func TestPlanBootWithoutRecreate(t *testing.T) {
	ctx := context.Background()
	older := config.ProxyConfig{Image: "basecamp/kamal-proxy:v0.10.2"}
	newer := config.ProxyConfig{Image: "basecamp/kamal-proxy:v0.10.4"}

	// Running older proxy: no recreate without Recreate; drift reported.
	h := &fakeHost{output: func(string) string { return configHash(runArgs(older)) + "|true|" + older.Image }}
	bp, err := PlanBoot(ctx, h, newer, BootOptions{})
	if err != nil || bp.Need || bp.Recreate || !strings.Contains(bp.Drift, "upgrade v0.10.2 -> v0.10.4 available") {
		t.Fatalf("running drift without Recreate: %+v err=%v", bp, err)
	}
	bp, err = PlanBoot(ctx, h, newer, BootOptions{Recreate: true, AllowDowngrade: true})
	if err != nil || !bp.Need || !bp.Recreate || bp.Drift != "" || !strings.HasPrefix(bp.Reason, "upgrade v0.10.2 -> v0.10.4") {
		t.Fatalf("running drift with Recreate: %+v err=%v", bp, err)
	}

	// Stopped newer proxy: starts without recreating when Recreate is false.
	h = &fakeHost{output: func(string) string { return configHash(runArgs(newer)) + "|false|" + newer.Image }}
	bp, err = PlanBoot(ctx, h, older, BootOptions{})
	if err != nil || !bp.Need || bp.Recreate || !strings.Contains(bp.Reason, "stopped") || !strings.Contains(bp.Drift, "downgrade v0.10.4 -> v0.10.2 skipped") {
		t.Fatalf("stopped drift without Recreate: %+v err=%v", bp, err)
	}
}

func TestLockedDowngradeRevalidationAndStartErrorPropagation(t *testing.T) {
	ctx := context.Background()
	older := config.ProxyConfig{Image: "basecamp/kamal-proxy:v0.10.2"}
	newer := config.ProxyConfig{Image: "basecamp/kamal-proxy:v0.10.4"}

	// Recreate without AllowDowngrade must revalidate the live image under the
	// Server-wide lock before replacing.
	h := &fakeHost{output: func(string) string { return configHash(runArgs(older)) + "|true|" + older.Image }}
	if err := BootWith(ctx, h, newer, nil, BootOptions{Recreate: true}); err != nil {
		t.Fatal(err)
	}
	script := h.opFile(t, "run.sh")
	if !strings.Contains(script, `cur_img=$(docker container inspect -f '{{.Config.Image}}' yoho-proxy`) ||
		!strings.Contains(script, `proxy image changed while waiting for lock`) {
		t.Fatalf("missing locked image revalidation:\n%s", script)
	}
	if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("invalid POSIX script: %v %s", err, out)
	}

	// Non-Recreate first-boot lock script must propagate docker start failures
	// rather than silencing them with || true.
	h2 := &fakeHost{}
	if err := BootWith(ctx, h2, newer, nil, BootOptions{}); err != nil {
		t.Fatal(err)
	}
	script2 := h2.scripts[len(h2.scripts)-1]
	if strings.Contains(script2, "docker start yoho-proxy >/dev/null 2>&1 || true") {
		t.Fatalf("locked recovery silenced docker start failure:\n%s", script2)
	}
	if !strings.Contains(script2, `st=$(docker container inspect -f '{{.State.Status}}' yoho-proxy)`) || !strings.Contains(script2, "exited|created) docker start yoho-proxy >/dev/null ;;") {
		t.Fatalf("missing status check / propagating start:\n%s", script2)
	}
	if out, err := exec.Command("sh", "-n", "-c", script2).CombinedOutput(); err != nil {
		t.Fatalf("invalid POSIX script: %v %s", err, out)
	}
}

func TestListStoppedProxyAndPublishedHTTPPort(t *testing.T) {
	ctx := context.Background()
	h := &fakeHost{output: func(string) string { return "STOPPED\n" }}
	if _, err := List(ctx, h); !errors.Is(err, ErrProxyStopped) {
		t.Fatalf("want ErrProxyStopped, got %v", err)
	}

	// PublishedHTTPPort: bound port, tunnel-only (0), and stopped/missing.
	for _, tc := range []struct {
		out  string
		port int
		ok   bool
	}{
		{"true|8080,\n", 8080, true},
		{"true|80,80,\n", 80, true},
		{"true|\n", 0, true},
		{"false|8080,\n", 0, false},
		{"", 0, false},
	} {
		hp := &fakeHost{output: func(string) string { return tc.out }}
		port, ok := PublishedHTTPPort(ctx, hp)
		if port != tc.port || ok != tc.ok {
			t.Errorf("PublishedHTTPPort(%q) = %d,%v want %d,%v", tc.out, port, ok, tc.port, tc.ok)
		}
	}
}

func TestTunnelOnlyRefusesPublicPortsWithoutForce(t *testing.T) {
	ctx := context.Background()
	zero := 0
	tunnelCfg := config.ProxyConfig{HTTPPort: &zero, HTTPSPort: &zero}
	pubState := configHash(runArgs(config.ProxyConfig{})) + "|true|" + DefaultImage + "|80/tcp=,443/tcp=,|running"

	h := &fakeHost{output: func(string) string { return pubState }}
	if _, err := PlanBoot(ctx, h, tunnelCfg, BootOptions{}); err == nil || !strings.Contains(err.Error(), "published ports") {
		t.Fatalf("PlanBoot must refuse keeping public ports for Tunnel-only config, got %v", err)
	}
	if err := BootWith(ctx, h, tunnelCfg, nil, BootOptions{}); err == nil || !strings.Contains(err.Error(), "published ports") {
		t.Fatalf("BootWith must refuse keeping public ports for Tunnel-only config, got %v", err)
	}
	// With Recreate: true (--force / proxy boot), reconfiguring a running Proxy is permitted.
	if bp, err := PlanBoot(ctx, h, tunnelCfg, BootOptions{Recreate: true, AllowDowngrade: true}); err != nil || !bp.Recreate {
		t.Fatalf("PlanBoot with Recreate: %+v err=%v", bp, err)
	}

	// Stopped Proxy with incompatible ports is rejected without Recreate,
	// while Recreate: true (`yoho proxy boot`, `yoho proxy upgrade`, `--force`)
	// allows recreating it directly.
	stoppedPub := configHash(runArgs(config.ProxyConfig{})) + "|false|" + DefaultImage + "|80/tcp=,443/tcp=,|exited"
	hs := &fakeHost{output: func(string) string { return stoppedPub }}
	if _, err := PlanBoot(ctx, hs, tunnelCfg, BootOptions{}); err == nil || !strings.Contains(err.Error(), "published ports") {
		t.Fatalf("PlanBoot without Recreate must reject stopped Proxy with disabled ports, got %v", err)
	}
	if need, _, err := NeedsBoot(ctx, hs, tunnelCfg); err != nil || !need {
		t.Fatalf("NeedsBoot (proxy upgrade) must allow recreating a stopped incompatible Proxy: need=%v err=%v", need, err)
	}

	// Tunnel-only running Proxy (empty 4th field) and single-protocol Proxy
	// (443 only) are refused when switching to direct ingress (80+443).
	tunnelOnlyRunning := configHash(runArgs(tunnelCfg)) + "|true|" + DefaultImage + "||running"
	ht := &fakeHost{output: func(string) string { return tunnelOnlyRunning }}
	if _, err := PlanBoot(ctx, ht, config.ProxyConfig{}, BootOptions{}); err == nil || !strings.Contains(err.Error(), "without required published ports") {
		t.Fatalf("switching from Tunnel-only to direct ingress must refuse without --force, got %v", err)
	}
	httpsOnlyRunning := "httpsonly|true|" + DefaultImage + "|443/tcp=,|running"
	h443 := &fakeHost{output: func(string) string { return httpsOnlyRunning }}
	if _, err := PlanBoot(ctx, h443, config.ProxyConfig{}, BootOptions{}); err == nil || !strings.Contains(err.Error(), "80/tcp") {
		t.Fatalf("443-only Proxy must refuse direct ingress requiring 80/tcp, got %v", err)
	}

	// Paused/restarting Proxy fails closed without Recreate, but Status keeps
	// working and Recreate (yoho proxy boot / upgrade) can repair it.
	pausedState := configHash(runArgs(config.ProxyConfig{})) + "|true|" + DefaultImage + "|80/tcp=,443/tcp=,|paused"
	hp := &fakeHost{output: func(string) string { return pausedState }}
	if st, err := Status(ctx, hp, config.ProxyConfig{}); err != nil || !st.Exists || st.Running {
		t.Fatalf("Status on paused Proxy must succeed with Running=false: %+v err=%v", st, err)
	}
	if _, err := PlanBoot(ctx, hp, config.ProxyConfig{}, BootOptions{}); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("paused Proxy without Recreate must fail closed, got %v", err)
	}
	if bp, err := PlanBoot(ctx, hp, config.ProxyConfig{}, BootOptions{Recreate: true}); err != nil || !bp.Recreate {
		t.Fatalf("paused Proxy with Recreate must plan recovery recreate: %+v err=%v", bp, err)
	}
	restartingState := configHash(runArgs(config.ProxyConfig{})) + "|true|" + DefaultImage + "|80/tcp=,443/tcp=,|restarting"
	hr := &fakeHost{output: func(string) string { return restartingState }}
	if err := BootWith(ctx, hr, config.ProxyConfig{}, nil, BootOptions{Recreate: true}); err != nil {
		t.Fatalf("BootWith Recreate must repair restarting Proxy: %v", err)
	}
	if !strings.Contains(strings.Join(hr.scripts, "\n"), "docker run -d") {
		t.Fatalf("BootWith Recreate did not recreate restarting Proxy:\n%s", strings.Join(hr.scripts, "\n"))
	}

	// First-boot non-Recreate lock script fails closed on port inspection
	// (no `|| true`), guards disabled ports, and reports RETAINED drift.
	hm := &fakeHost{}
	if err := BootWith(ctx, hm, tunnelCfg, nil, BootOptions{}); err != nil {
		t.Fatal(err)
	}
	lockScript := hm.scripts[len(hm.scripts)-1]
	if !strings.Contains(lockScript, "has incompatible port bindings") || !strings.Contains(lockScript, "RETAINED|") {
		t.Fatalf("missing under-lock port guard or RETAINED output:\n%s", lockScript)
	}
	if strings.Contains(lockScript, "PortBindings") && strings.Contains(lockScript, "yoho-proxy 2>/dev/null || true)\n  bad=") {
		t.Fatalf("locked port inspection must fail closed (no || true):\n%s", lockScript)
	}
	if out, err := exec.Command("sh", "-n", "-c", lockScript).CombinedOutput(); err != nil {
		t.Fatalf("invalid POSIX script: %v %s", err, out)
	}

	// Explicit restricted proxy.bind rejects retaining a public 0.0.0.0 Proxy.
	loopbackCfg := config.ProxyConfig{Bind: "127.0.0.1"}
	publicBound := configHash(runArgs(config.ProxyConfig{})) + "|true|" + DefaultImage + "|80/tcp=0.0.0.0,443/tcp=0.0.0.0,|running"
	hb := &fakeHost{output: func(string) string { return publicBound }}
	if _, err := PlanBoot(ctx, hb, loopbackCfg, BootOptions{}); err == nil || !strings.Contains(err.Error(), "proxy.bind 127.0.0.1") {
		t.Fatalf("PlanBoot must reject public binding when proxy.bind=127.0.0.1, got %v", err)
	}
	if err := BootWith(ctx, hb, loopbackCfg, nil, BootOptions{}); err == nil || !strings.Contains(err.Error(), "proxy.bind 127.0.0.1") {
		t.Fatalf("BootWith must reject public binding when proxy.bind=127.0.0.1, got %v", err)
	}
	// Matching 127.0.0.1 binding with different image is accepted as normal drift.
	localBound := "olderhash|true|basecamp/kamal-proxy:v0.10.2|80/tcp=127.0.0.1,443/tcp=127.0.0.1,|running"
	hl := &fakeHost{output: func(string) string { return localBound }}
	if bp, err := PlanBoot(ctx, hl, loopbackCfg, BootOptions{}); err != nil || bp.Drift == "" {
		t.Fatalf("matching bind with image drift should be kept: %+v err=%v", bp, err)
	}

	// Execute disabledPortsGuardSh with a real local sh + stub docker across
	// disabled ports, wildcard/empty bind, loopback, IPv6, and direct ingress.
	dir := t.TempDir()
	shim := "#!/bin/sh\nset -eu\nprintf '%s\\n' \"$PROXY_TEST_PUB\"\n"
	if err := os.WriteFile(dir+"/docker", []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct {
		name   string
		cfg    config.ProxyConfig
		pub    string
		wantOK bool
	}{
		{"tunnel-only rejects 80/tcp=", tunnelCfg, "80/tcp=,443/tcp=,", false},
		{"tunnel-only accepts empty", tunnelCfg, "", true},
		{"loopback rejects 0.0.0.0", loopbackCfg, "80/tcp=0.0.0.0,443/tcp=0.0.0.0,", false},
		{"loopback rejects empty hostip", loopbackCfg, "80/tcp=,443/tcp=,", false},
		{"loopback accepts 127.0.0.1", loopbackCfg, "80/tcp=127.0.0.1,443/tcp=127.0.0.1,", true},
		{"ipv6 bind accepts ::1", config.ProxyConfig{Bind: "[::1]"}, "80/tcp=::1,443/tcp=::1,", true},
		{"ipv6 bind rejects 127.0.0.1", config.ProxyConfig{Bind: "::1"}, "80/tcp=127.0.0.1,443/tcp=127.0.0.1,", false},
		{"direct ingress rejects empty pub", config.ProxyConfig{}, "", false},
		{"direct ingress rejects 443-only", config.ProxyConfig{}, "443/tcp=,", false},
		{"direct ingress accepts 80+443", config.ProxyConfig{}, "80/tcp=,443/tcp=,", true},
	} {
		t.Run("guard/"+tc.name, func(t *testing.T) {
			t.Setenv("PROXY_TEST_PUB", tc.pub)
			script := "set -eu\n" + disabledPortsGuardSh(tc.cfg)
			out, err := exec.Command("sh", "-c", script).CombinedOutput()
			if (err == nil) != tc.wantOK {
				t.Fatalf("wantOK=%v err=%v out=%q", tc.wantOK, err, out)
			}
		})
	}

	// CheckDirectIngress rejects loopback-only or wrong-port retained Proxies
	// before removing a managed Cloudflare Tunnel.
	for _, tc := range []struct {
		name   string
		cfg    config.ProxyConfig
		out    string
		wantOK bool
	}{
		{"public 80+443 ok", config.ProxyConfig{}, "running|80/tcp=0.0.0.0=80,443/tcp=0.0.0.0=443,\n", true},
		{"public ipv6 wildcard ok", config.ProxyConfig{}, "running|80/tcp=::=80,443/tcp=::=443,\n", true},
		{"explicit 0.0.0.0 rejects ipv6-only", config.ProxyConfig{Bind: "0.0.0.0"}, "running|80/tcp=::=80,443/tcp=::=443,\n", false},
		{"explicit :: rejects ipv4-only", config.ProxyConfig{Bind: "::"}, "running|80/tcp=0.0.0.0=80,443/tcp=0.0.0.0=443,\n", false},
		{"empty effective ip rejected for public bind", config.ProxyConfig{}, "running|80/tcp==80,443/tcp==443,\n", false},
		{"loopback rejected for public bind", config.ProxyConfig{}, "running|80/tcp=127.0.0.1=80,443/tcp=127.0.0.1=443,\n", false},
		{"wrong host port rejected", config.ProxyConfig{}, "running|80/tcp=0.0.0.0=8080,443/tcp=0.0.0.0=443,\n", false},
		{"matching custom bind ok", loopbackCfg, "running|80/tcp=127.0.0.1=80,443/tcp=127.0.0.1=443,\n", true},
		{"expanded ipv6 bind matches compressed docker ip", config.ProxyConfig{Bind: "0:0:0:0:0:0:0:1"}, "running|80/tcp=::1=80,443/tcp=::1=443,\n", true},
		{"stopped proxy rejected", config.ProxyConfig{}, "exited|80/tcp=0.0.0.0=80,443/tcp=0.0.0.0=443,\n", false},
	} {
		t.Run("direct-ingress/"+tc.name, func(t *testing.T) {
			hd := &fakeHost{output: func(string) string { return tc.out }}
			err := CheckDirectIngress(ctx, hd, tc.cfg)
			if (err == nil) != tc.wantOK {
				t.Fatalf("CheckDirectIngress wantOK=%v err=%v", tc.wantOK, err)
			}
		})
	}

	// Running fallback yoho-proxy-old must be reported as running=false so
	// BootWith restores its canonical name under the lock.
	hf := &fakeHost{output: func(string) string {
		return "FALLBACK|" + configHash(runArgs(config.ProxyConfig{})) + "|true|" + DefaultImage + "|80/tcp=0.0.0.0,443/tcp=0.0.0.0,|running"
	}}
	if err := BootWith(ctx, hf, config.ProxyConfig{}, nil, BootOptions{}); err != nil {
		t.Fatalf("BootWith running fallback: %v", err)
	}
	if !strings.Contains(strings.Join(hf.scripts, "\n"), "docker rename yoho-proxy-old yoho-proxy") {
		t.Fatalf("BootWith did not restore running fallback:\n%s", strings.Join(hf.scripts, "\n"))
	}

	// PlanBoot refuses unapproved downgrade when Recreate=true, AllowDowngrade=false.
	olderCfg := config.ProxyConfig{Image: "basecamp/kamal-proxy:v0.10.2"}
	hNew := &fakeHost{output: func(string) string {
		return configHash(runArgs(config.ProxyConfig{})) + "|true|" + DefaultImage + "|80/tcp=0.0.0.0,443/tcp=0.0.0.0,|running"
	}}
	if _, err := PlanBoot(ctx, hNew, olderCfg, BootOptions{Recreate: true, AllowDowngrade: false}); err == nil || !strings.Contains(err.Error(), "newer than the configured") {
		t.Fatalf("PlanBoot must reject unapproved downgrade, got %v", err)
	}
}
