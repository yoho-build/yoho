package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/composefile"
	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/remote"
)

// A stopped Proxy cannot list routes; status still prints its summary
// instead of failing on `docker exec`.
func TestPrintProxyStatusStoppedProxy(t *testing.T) {
	bin := t.TempDir()
	docker := `#!/bin/sh
case "$1 $2" in
"ps -a") printf 'yoho-proxy\tExited (0) 1 minute ago\t\n' ;;
"ps -q"*|"ps --filter"*) ;;
"exec "*) echo "container yoho-proxy is not running" >&2; exit 1 ;;
"container inspect") echo 'abc|false|basecamp/kamal-proxy:v0.10.2' ;;
"container ls") echo 'cid|exited||abc' ;;
*) case "$*" in *"ps -q"*) ;; *) echo "unexpected docker $*" >&2; exit 2 ;; esac ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out, errOut bytes.Buffer
	if err := printProxyStatus(context.Background(), &remote.Local{}, config.ProxyConfig{}, &out, &errOut); err != nil {
		t.Fatalf("err=%v stderr=%s", err, errOut.String())
	}
	if errOut.Len() != 0 {
		t.Fatalf("stderr=%q", errOut.String())
	}
	if !strings.Contains(out.String(), "Exited") || !strings.Contains(out.String(), "proxy version: v0.10.2") {
		t.Fatalf("out=%q", out.String())
	}
}

func TestForceProxyCLIFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  func(*globals) interface{ ParseFlags([]string) error }
	}{
		{"deploy", func(g *globals) interface{ ParseFlags([]string) error } { return deployCmd(g) }},
		{"apply", func(g *globals) interface{ ParseFlags([]string) error } { return applyCmd(g) }},
		{"plan", func(g *globals) interface{ ParseFlags([]string) error } { return planCmd(g) }},
		{"rollback", func(g *globals) interface{ ParseFlags([]string) error } { return rollbackCmd(g) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cmd(&globals{}).ParseFlags([]string{"--force"}); err != nil {
				t.Fatalf("%s --force: %v", tc.name, err)
			}
		})
	}
	// apply rejects --plan with --force.
	c := applyCmd(&globals{})
	c.SetArgs([]string{"--plan", "p.plan", "--force"})
	if err := c.Execute(); err == nil || !strings.Contains(err.Error(), "force") {
		t.Fatalf("apply --plan --force: want mutual exclusion error, got %v", err)
	}
	// proxy boot accepts --force.
	pc := proxyCmd(&globals{})
	boot, _, err := pc.Find([]string{"boot"})
	if err != nil {
		t.Fatal(err)
	}
	if err := boot.ParseFlags([]string{"--force"}); err != nil {
		t.Fatalf("proxy boot --force: %v", err)
	}
}

type stubPortHost struct {
	out string
}

func (s stubPortHost) Name() string                                                       { return "s1" }
func (s stubPortHost) Run(context.Context, remote.Cmd) error                              { return nil }
func (s stubPortHost) Output(context.Context, remote.Cmd) (string, error)                 { return s.out, nil }
func (s stubPortHost) WriteFile(context.Context, string, []byte, os.FileMode, bool) error { return nil }
func (s stubPortHost) ReadFile(context.Context, string, bool) ([]byte, error) {
	return nil, os.ErrNotExist
}
func (s stubPortHost) Close() error { return nil }

func TestURLsUseRetainedProxyPort(t *testing.T) {
	wantPort := 8081
	a := &app{
		cfg: &config.Config{
			App:   "shop",
			Proxy: config.ProxyConfig{HTTPPort: &wantPort},
		},
		dest: config.Destination{},
	}
	r := &composefile.Result{
		Ext: map[string]config.ServiceExt{
			"web": {Proxy: &config.ServiceProxy{Port: 3000}},
		},
	}
	// Retained proxy runs on 8080 despite config asking for 8081.
	hosts := []plan.NamedHost{{Name: "s1", Server: config.Server{SSH: "root@203.0.113.10"}, Host: stubPortHost{out: "true|8080,\n"}}}
	if got := a.urlsWithContext(context.Background(), r, hosts); !strings.Contains(got, "http://203.0.113.10:8080") {
		t.Fatalf("want retained port 8080, got %q", got)
	}
	// Retained tunnel-only proxy (no published HTTP port).
	hosts[0].Host = stubPortHost{out: "true|\n"}
	if got := a.urlsWithContext(context.Background(), r, hosts); !strings.Contains(got, "Server-internal") {
		t.Fatalf("want Server-internal hint, got %q", got)
	}
}

func TestSavedPlanForceProxyAndSourceImageBinding(t *testing.T) {
	now := time.Now().UTC()
	p := &savedPlan{
		Format: 1, App: "shop", Destination: "production", Yoho: Version,
		Version: "v1", Config: "c", Inputs: "i", Secrets: "s",
		ForceProxy:  true,
		ProxyImages: map[string]string{"s1": "basecamp/kamal-proxy:v0.10.4"},
		Created:     now.Add(-time.Minute), Expires: now.Add(time.Hour),
	}
	q := *p
	q.ForceProxy = false
	if err := p.compare(&q); err == nil || !strings.Contains(err.Error(), "force_proxy changed") {
		t.Fatalf("savedPlan compare must detect ForceProxy mismatch, got %v", err)
	}
	q2 := *p
	q2.ProxyImages = map[string]string{"s1": "basecamp/kamal-proxy:v0.10.5"}
	if err := p.compare(&q2); err == nil || !strings.Contains(err.Error(), "proxy_images changed") {
		t.Fatalf("savedPlan compare must detect ProxyImages drift, got %v", err)
	}
}

func TestRouteMatchesDesiredCatchAllAndLiteralHosts(t *testing.T) {
	// DesiredRoute represents catch-all as []string{""}, while kamal-proxy list
	// displays it as []string{"*"}.
	want, err := proxy.DesiredRoute("shop-production-web", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	live := proxy.Route{Service: "shop-production-web", Hosts: []string{"*"}, PathPrefixes: []string{"/"}}
	if !routeMatchesDesired(live, want) {
		t.Fatalf("catch-all live=%+v want=%+v must match", live, want)
	}
	// Literal host comparison preserves case/whitespace differences.
	wantHost, _ := proxy.DesiredRoute("shop-production-web", []string{"app.example.com"}, nil)
	if routeMatchesDesired(proxy.Route{Service: "shop-production-web", Hosts: []string{" app.example.com"}, PathPrefixes: []string{"/"}}, wantHost) {
		t.Fatal("leading whitespace host must not match literally")
	}
	if routeMatchesDesired(proxy.Route{Service: "shop-production-web", Hosts: []string{"APP.EXAMPLE.COM"}, PathPrefixes: []string{"/"}}, wantHost) {
		t.Fatal("case-mismatched host must not match literally")
	}
	// Mismatched host or TLS must fail.
	other := proxy.Route{Service: "shop-production-web", Hosts: []string{"other.example.com"}, PathPrefixes: []string{"/"}}
	if routeMatchesDesired(other, want) {
		t.Fatal("mismatched host must not match")
	}
	tlsRoute := live
	tlsRoute.TLS = true
	if routeMatchesDesired(tlsRoute, want) {
		t.Fatal("mismatched TLS must not match")
	}
}
