package proxy

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/proxy/spec"
)

func specRoute(name, host, target string, tls bool) RouteSpec {
	var hosts []string
	if host != "" {
		hosts = []string{host}
	}
	return RouteSpec{Name: name, Targets: []string{target}, Options: spec.Options{Hosts: hosts, TLS: tls}}
}

func TestRenderTLSHost(t *testing.T) {
	b, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{specRoute("web", "A.Example.COM", "app:3000", true)})
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{"a.example.com", "308", "404", "disable_redirects", "192.168.0.0/16", "30000000000"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s", want)
		}
	}
	again, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{specRoute("web", "A.Example.COM", "app:3000", true)})
	if err != nil || !bytes.Equal(b, again) {
		t.Fatal("render is not deterministic")
	}
}

func TestCaddyGenIDMatchesUnmarkedConfig(t *testing.T) {
	body, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{specRoute("web", "a.example.com", "app:3000", true)})
	if err != nil {
		t.Fatal(err)
	}
	id, err := CaddyMarker(body)
	if err != nil || !strings.HasPrefix(id, "yoho-gen-") || len(id) != len("yoho-gen-")+16 {
		t.Fatalf("%q %v", id, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc["apps"].(map[string]any)["http"].(map[string]any)["servers"].(map[string]any)["http"].(map[string]any), "@id")
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if CaddyGenID(append(raw, '\n')) != id {
		t.Fatal(CaddyGenID(append(raw, '\n')))
	}
}

func TestCheckCaddyRefusesStarPrefix(t *testing.T) {
	rt := specRoute("web", "a.example.com", "app:80", false)
	rt.Options.PathPrefixes = []string{"/files/*"}
	err := CheckCaddy(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{rt})
	if err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatal(err)
	}
}

func TestRedirectUsesPublishedHTTPSPort(t *testing.T) {
	body, err := Render(Settings{HTTPPort: 8080, HTTPSPort: 8443}, []RouteSpec{specRoute("web", "a.example.com", "app:80", true)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "https://{http.request.host}:8443{http.request.uri}") {
		t.Fatal(string(body))
	}
	plain, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{specRoute("web", "a.example.com", "app:80", true)})
	if err != nil || strings.Contains(string(plain), ":443{http.request.uri}") {
		t.Fatal(err, string(plain))
	}
}

func TestRenderTunnelHasNoRedirect(t *testing.T) {
	b, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{specRoute("web", "app.example.com", "app:3000", false)})
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Contains(s, "308") || !strings.Contains(s, "192.168.0.0/16") || !strings.Contains(s, `":80"`) {
		t.Fatalf("tunnel route:\n%s", s)
	}
}

func TestRenderRefusals(t *testing.T) {
	wild := specRoute("web", "*.example.com", "app:3000", true)
	if _, err := Render(Settings{HTTPSPort: 443}, []RouteSpec{wild}); err == nil {
		t.Fatal("wildcard TLS must be refused")
	}
	body := int64(10)
	limited := specRoute("web", "a.example.com", "app:3000", false)
	limited.Options.MaxResponseBody = &body
	if _, err := Render(Settings{HTTPSPort: 443}, []RouteSpec{limited}); err == nil || !strings.Contains(err.Error(), "max_response_body") {
		t.Fatal(err)
	}
	a := specRoute("a", "a.example.com", "a:1", true)
	a.Options.TLSOnDemandURL = "/allow"
	a.Options.Hosts = nil
	b := specRoute("b", "", "b:1", true)
	b.Options.TLSOnDemandURL = "https://other/allow"
	b.Options.Hosts = nil
	if _, err := Render(Settings{HTTPSPort: 443}, []RouteSpec{a, b}); err == nil {
		t.Fatal("on-demand conflict")
	}
	dup := []RouteSpec{specRoute("a", "A.example.com", "a:1", false), specRoute("b", "a.example.com", "b:1", false)}
	if _, err := Render(Settings{HTTPSPort: 443}, []RouteSpec{dup[0], dup[1]}); err == nil {
		t.Fatal("duplicate host")
	}
	if _, err := Render(Settings{HTTPSPort: 0}, []RouteSpec{specRoute("web", "a.example.com", "app:80", true)}); err == nil {
		t.Fatal("https_port 0")
	}
}

func TestRenderGraceNeverZero(t *testing.T) {
	rt := specRoute("web", "a.example.com", "app:80", false)
	rt.Options.DrainTimeout = 0
	b, err := Render(Settings{HTTPSPort: 443}, []RouteSpec{rt})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"grace_period": 30000000000`) {
		t.Fatalf("grace:\n%s", b)
	}
	rt.Options.ResponseTimeout = 0
	if !strings.Contains(string(b), `"response_header_timeout": 30000000000`) {
		t.Fatal("default response timeout")
	}
	_ = time.Second
}

func TestRenderSwarmDynamicAndMetrics(t *testing.T) {
	rt := specRoute("web", "a.example.com", "tasks.stack_web:3000", false)
	on := Settings{HTTPSPort: 443, Metrics: true}
	b, err := Render(on, []RouteSpec{rt})
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, `"source": "a"`) || !strings.Contains(s, `"handler": "metrics"`) || !strings.Contains(s, `"per_host": true`) {
		t.Fatalf("dynamic/metrics:\n%s", s)
	}
	off, err := Render(Settings{HTTPSPort: 443}, []RouteSpec{rt})
	if err != nil || strings.Contains(string(off), "metrics") {
		t.Fatal("metrics should be off")
	}
}
