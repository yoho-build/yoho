package dash

import (
	"strings"
	"testing"
)

const caddyMetrics = `
caddy_http_request_duration_seconds_count{code="200",handler="reverse_proxy",host="a.test",method="GET"} 4
caddy_http_request_duration_seconds_count{code="500",handler="reverse_proxy",host="a.test",method="GET"} 1
caddy_http_request_duration_seconds_count{code="200",handler="static_response",host="a.test",method="GET"} 9
caddy_http_request_duration_seconds_bucket{code="200",handler="reverse_proxy",host="a.test",le="0.1"} 4
caddy_http_request_duration_seconds_bucket{code="200",handler="reverse_proxy",host="a.test",le="+Inf"} 4
caddy_http_requests_in_flight{handler="reverse_proxy",host="a.test"} 2
caddy_http_request_duration_seconds_count{code="200",handler="reverse_proxy",host="other.test",method="GET"} 7
caddy_http_request_duration_seconds_count{code="200",handler="reverse_proxy",host="wild.example.com",method="GET"} 3
`

func TestParseCaddyTraffic(t *testing.T) {
	routes := []ProxyRoute{
		{Service: "web", Route: "app-prod-web", Hosts: []string{"a.test"}, PathPrefixes: []string{"/", "/api"}},
		{Service: "api", Route: "app-prod-api", Hosts: []string{"a.test"}, PathPrefixes: []string{"/api"}},
		{Service: "wild", Route: "app-prod-wild", Hosts: []string{"*.example.com"}},
		{Service: "rest", Route: "app-prod-rest"},
	}
	got := parseTraffic(strings.Split(caddyMetrics, "\n"), routes)
	by := map[string]RouteTraffic{}
	for _, rt := range got.Routes {
		by[rt.Route] = rt
	}
	web := by["app-prod-web"]
	if web.Requests != 5 || web.Errors != 1 || web.InFlight != 2 || web.Note != "per-path split needs kamal-proxy" {
		t.Fatalf("web %+v", web)
	}
	if len(web.Buckets) == 0 {
		t.Fatal("missing latency buckets")
	}
	if by["app-prod-wild"].Requests != 3 {
		t.Fatalf("wildcard %+v", by["app-prod-wild"])
	}
	if by["app-prod-rest"].Requests != 7 || by["app-prod-rest"].Note != "approximate" {
		t.Fatalf("catch-all %+v", by["app-prod-rest"])
	}
	script := MetricsScriptFor("caddy", []string{"app-prod-web"})
	if !strings.Contains(script, "grep '^caddy_http_'") || strings.Contains(script, " -e ") {
		t.Fatalf("script %s", script)
	}
}
