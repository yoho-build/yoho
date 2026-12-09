package proxy

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestParseKamalStateFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/kamal-proxy-v0.10.4.state")
	if err != nil {
		t.Fatal(err)
	}
	routes, err := ParseKamalState(raw)
	if err != nil {
		t.Fatal(err)
	}
	if KamalStateDigest(raw) != KamalStateDigest(append([]byte(nil), raw...)) {
		t.Fatal("digest changed")
	}
	want := map[string]struct {
		hosts, paths, targets string
		tls, strip            bool
		health                string
	}{
		"root": {hosts: "c.test", paths: "/", targets: "172.21.0.3:80", tls: true, strip: true, health: "/up"},
		"api":  {hosts: "c.test", paths: "/api", targets: "172.21.0.3:80", tls: false, strip: false, health: "/up"},
		"web":  {hosts: "a.test,b.test", paths: "/", targets: "172.21.0.3:80", tls: false, strip: true, health: "/up"},
	}
	if len(routes) != len(want) {
		t.Fatalf("%d routes", len(routes))
	}
	for _, rt := range routes {
		w, ok := want[rt.Name]
		if !ok || join(rt.Options.Hosts) != w.hosts || join(rt.Options.PathPrefixes) != w.paths || join(rt.Targets) != w.targets || rt.Options.TLS != w.tls || rt.Options.StripPathPrefix == nil || *rt.Options.StripPathPrefix != w.strip || rt.Options.HealthPath != w.health || rt.Options.DrainTimeout.String() != "30s" {
			t.Fatalf("%s %+v", rt.Name, rt.Options)
		}
	}
	catchAll := []byte(`[{"name":"all","options":{"hosts":[],"path_prefixes":["/"],"tls_enabled":false,"tls_certificate_path":"","tls_private_key_path":"","tls_on_demand_url":"","tls_redirect":false,"tls_policy":"tls12","canonical_host":"","acme_directory":"","acme_cache_path":"","error_page_path":"","strip_prefix":true,"writer_affinity_timeout":0,"read_targets_accept_websockets":false,"exclude_metrics_paths":null,"client_ip_header":""},"target_options":{"health_check_config":{"path":"/up","port":0,"interval":0,"timeout":0,"host":""},"response_timeout":0,"buffer_requests":false,"buffer_responses":false,"max_memory_buffer_size":1048576,"max_request_body_size":0,"max_response_body_size":0,"log_request_headers":null,"log_response_headers":null,"forward_headers":true,"scope_cookie_paths":false},"active_targets":["web:80"],"active_readers":[],"rollout_targets":[],"rollout_readers":[],"rollout_controller":null,"pause_controller":{"state":0,"stop_message":"","fail_after":0}}]`)
	got, err := ParseKamalState(catchAll)
	if err != nil || len(got) != 1 || len(got[0].Options.Hosts) != 0 {
		t.Fatalf("catch-all %v %+v", err, got)
	}
	gotTLS := effectiveTLS(routes)
	if !gotTLS["api"] || !gotTLS["root"] || gotTLS["web"] {
		t.Fatalf("effective tls %#v", gotTLS)
	}
	for _, rt := range routes {
		args := DeployArgs(rt.Name, strings.Join(rt.Targets, ","), optionsFromSpec(rt.Options))
		hasTLS := false
		path := ""
		for i := 0; i < len(args); i++ {
			if args[i] == "--tls" {
				hasTLS = true
			}
			if args[i] == "--path-prefix" && i+1 < len(args) {
				path = args[i+1]
			}
		}
		if hasTLS && path != "" && path != "/" {
			t.Fatalf("replay argv pairs tls with %s: %v", path, args)
		}
	}
}

func TestTLSRedirectOffIsRefused(t *testing.T) {
	raw, err := os.ReadFile("testdata/kamal-proxy-v0.10.4.state")
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte(`"tls_enabled":true,"tls_certificate_path":"","tls_private_key_path":"","tls_on_demand_url":"","tls_redirect":true`), []byte(`"tls_enabled":true,"tls_certificate_path":"","tls_private_key_path":"","tls_on_demand_url":"","tls_redirect":false`), 1)
	_, err = ParseKamalState(raw)
	if err == nil || !strings.Contains(err.Error(), "tls_redirect") {
		t.Fatal(err)
	}
}

func join(s []string) string {
	out := ""
	for i, v := range s {
		if i > 0 {
			out += ","
		}
		out += v
	}
	return out
}

func TestStagingDirectoryMapsAndOtherDirectoriesRefuse(t *testing.T) {
	raw, err := os.ReadFile("testdata/kamal-proxy-v0.10.4.state")
	if err != nil {
		t.Fatal(err)
	}
	staged := bytes.ReplaceAll(raw, []byte(`"acme_directory":""`), []byte(`"acme_directory":"`+letsEncryptStaging+`"`))
	routes, err := ParseKamalState(staged)
	if err != nil || !routes[0].Options.TLSStaging {
		t.Fatalf("%v %+v", err, routes)
	}
	other := bytes.Replace(raw, []byte(`"acme_directory":""`), []byte(`"acme_directory":"https://example.invalid/directory"`), 1)
	if _, err := ParseKamalState(other); err == nil || !strings.Contains(err.Error(), "acme directory") {
		t.Fatal(err)
	}
}
