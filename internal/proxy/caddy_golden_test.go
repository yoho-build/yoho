package proxy

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/proxy/spec"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/caddy golden files")

func TestRenderGolden(t *testing.T) {
	dir := filepath.Join("testdata", "caddy")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	base := Settings{HTTPPort: 80, HTTPSPort: 443}
	for _, tc := range []struct {
		name     string
		settings Settings
		routes   []RouteSpec
	}{
		{"01_tls_host", base, []RouteSpec{specRoute("web", "a.example.com", "app:3000", true)}},
		{"02_tunnel", Settings{HTTPPort: 0, HTTPSPort: 0}, []RouteSpec{specRoute("web", "b.example.com", "app:3000", false)}},
		{"03_inherited_tls", base, []RouteSpec{
			specRoute("root", "app.example.com", "app:3000", true),
			func() RouteSpec {
				rt := specRoute("api", "app.example.com", "api:3000", false)
				rt.Options.PathPrefixes = []string{"/api"}
				return rt
			}(),
		}},
		{"04_interleaved_prefixes", base, []RouteSpec{
			func() RouteSpec {
				rt := specRoute("a", "app.example.com", "a:3000", false)
				rt.Options.PathPrefixes = []string{"/", "/api/admin"}
				return rt
			}(),
			func() RouteSpec {
				rt := specRoute("b", "app.example.com", "b:3000", false)
				rt.Options.PathPrefixes = []string{"/api"}
				return rt
			}(),
		}},
		{"05_multi_prefix_strip", base, []RouteSpec{func() RouteSpec {
			rt := specRoute("web", "a.example.com", "app:3000", false)
			rt.Options.PathPrefixes = []string{"/a", "/b"}
			return rt
		}()}},
		{"06_csv_uppercase", base, []RouteSpec{func() RouteSpec {
			rt := specRoute("web", "A.Example.COM, B.Example.COM", "app:3000", false)
			return rt
		}()}},
		{"07_wildcard_order", Settings{HTTPPort: 80, HTTPSPort: 0}, []RouteSpec{
			specRoute("wide", "*.b.c", "wide:80", false),
			specRoute("deep", "*.a.b.c", "deep:80", false),
		}},
		{"08_ondemand_relative", base, []RouteSpec{func() RouteSpec {
			rt := specRoute("custom", "", "app:3000", true)
			rt.Options.Hosts = nil
			rt.Options.TLSOnDemandURL = "/custom-domains/allow"
			return rt
		}()}},
		{"08_ondemand_absolute", base, []RouteSpec{func() RouteSpec {
			rt := specRoute("custom", "", "app:3000", true)
			rt.Options.Hosts = nil
			rt.Options.TLSOnDemandURL = "https://allow.example/check?token=1"
			return rt
		}()}},
		{"09_tls_policies", base, []RouteSpec{
			specRoute("prod", "a.example.com", "a:80", true),
			func() RouteSpec {
				rt := specRoute("stage", "b.example.com", "b:80", true)
				rt.Options.TLSStaging = true
				return rt
			}(),
			func() RouteSpec {
				rt := specRoute("custom", "", "c:80", true)
				rt.Options.Hosts = nil
				rt.Options.TLSOnDemandURL = "/allow"
				rt.Options.TLSStaging = true
				return rt
			}(),
		}},
		{"10_swarm_dynamic", Settings{HTTPPort: 80, HTTPSPort: 0}, []RouteSpec{specRoute("web", "a.example.com", "tasks.stack_web:3000", false)}},
		{"11_https_port_zero", Settings{HTTPPort: 80, HTTPSPort: 0}, []RouteSpec{specRoute("web", "a.example.com", "app:80", false)}},
		{"12_metrics_on", Settings{HTTPPort: 80, HTTPSPort: 443, Metrics: true}, []RouteSpec{specRoute("web", "a.example.com", "app:80", false)}},
		{"12_metrics_off", Settings{HTTPPort: 80, HTTPSPort: 443, Metrics: false}, []RouteSpec{specRoute("web", "a.example.com", "app:80", false)}},
		{"13_response_timeout_default", base, []RouteSpec{specRoute("web", "a.example.com", "app:80", false)}},
		{"14_buffering", base, []RouteSpec{func() RouteSpec {
			rt := specRoute("web", "a.example.com", "app:80", false)
			rt.Options.BufferRequests = new(true)
			rt.Options.BufferResponses = new(true)
			rt.Options.BufferMemory = new(int64(2 << 20))
			rt.Options.MaxRequestBody = new(int64(1000))
			return rt
		}()}},
		{"15_grace_period", base, []RouteSpec{func() RouteSpec {
			rt := specRoute("web", "a.example.com", "app:80", false)
			rt.Options.DrainTimeout = 45 * time.Second
			return rt
		}()}},
		{"16_fallback_404", base, []RouteSpec{specRoute("web", "a.example.com", "app:80", true)}},
		{"17_https_port", Settings{HTTPPort: 8080, HTTPSPort: 8443}, []RouteSpec{specRoute("web", "a.example.com", "app:80", true)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Render(tc.settings, tc.routes)
			if err != nil {
				t.Fatal(err)
			}
			again, err := Render(tc.settings, tc.routes)
			if err != nil || !bytes.Equal(got, again) {
				t.Fatal("not deterministic")
			}
			path := filepath.Join(dir, tc.name+".json")
			if *updateGolden {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("golden %s differs (go test -update)", tc.name)
			}
		})
	}
}

func TestRenderDeterministicOrder(t *testing.T) {
	_ = spec.Options{}
	a := specRoute("a", "app.example.com", "a:1", false)
	a.Options.PathPrefixes = []string{"/", "/api/admin"}
	b := specRoute("b", "app.example.com", "b:1", false)
	b.Options.PathPrefixes = []string{"/api"}
	got, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{b, a})
	if err != nil {
		t.Fatal(err)
	}
	admin := bytes.Index(got, []byte("/api/admin"))
	api := bytes.Index(got, []byte(`"/api"`))
	if admin < 0 || api < 0 || admin > api {
		t.Fatalf("prefix order admin=%d api=%d", admin, api)
	}
}
