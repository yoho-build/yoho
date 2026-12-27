package proxy

import (
	"testing"

	"github.com/yoho-build/yoho/internal/config"
)

func TestKindOfAndImage(t *testing.T) {
	if KindOf(config.ProxyConfig{}) != KindKamal || Image(config.ProxyConfig{}) != DefaultImage {
		t.Fatal("empty kind must stay kamal-proxy")
	}
	cfg := config.ProxyConfig{Kind: "caddy"}
	if KindOf(cfg) != KindCaddy || Image(cfg) != DefaultCaddyImage {
		t.Fatalf("caddy image %s", Image(cfg))
	}
	if Image(config.ProxyConfig{Kind: "caddy", Image: "example/caddy:1"}) != "example/caddy:1" {
		t.Fatal("explicit image wins")
	}
	if !ImageMatchesKind("caddy:2.11.9-alpine", KindCaddy) || ImageMatchesKind("caddy:2", KindKamal) {
		t.Fatal("image name match")
	}
	if ImageName("ghcr.io/basecamp/kamal-proxy:v0.10.4") != "kamal-proxy" {
		t.Fatal("image name")
	}
}

func TestKindHeaderParsesOldListAsKamal(t *testing.T) {
	raw := `{"web":{"hosts":["a.test"],"targets":["web:80"],"state":"running"}}`
	routes, snap, err := parseListOutput(raw)
	if err != nil || snap.Kind != KindKamal || len(routes) != 1 || routes[0].Service != "web" {
		t.Fatalf("old list: %+v %v %v", routes, snap, err)
	}
	routes, snap, err = parseListOutput("kind=kamal-proxy\n" + raw)
	if err != nil || len(routes) != 1 {
		t.Fatalf("header: %+v %v", routes, err)
	}
	if _, _, err := parseListOutput("kind=kamal-proxy\nstopped\n"); err == nil {
		t.Fatal("stopped must error")
	}
	routes, _, err = parseListOutput("null\n")
	if err != nil || routes != nil {
		t.Fatalf("absent: %v %v", routes, err)
	}
}

func TestProxyKindDriftHint(t *testing.T) {
	err := &ProxyKindDriftError{Server: "s1", Live: KindCaddy, Want: KindKamal}
	if err.Hint() != "yoho proxy switch --kind kamal-proxy" || err.Error() == "" {
		t.Fatal(err)
	}
}

func TestNormalizeRouteFoldsKamalCatchAll(t *testing.T) {
	a := NormalizeRoute(Route{Service: "web", Hosts: []string{"*"}, PathPrefixes: nil, State: ""})
	b := NormalizeRoute(Route{Service: "web", Hosts: []string{""}, PathPrefixes: []string{"/"}, State: "running"})
	if a.State != "running" || a.PathPrefixes[0] != "/" || a.Hosts[0] != b.Hosts[0] {
		t.Fatalf("%+v vs %+v", a, b)
	}
}
