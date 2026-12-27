package composefile

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/config"
)

func TestCheckProxyCaddyRefusals(t *testing.T) {
	dir := t.TempDir()
	body := []byte(`
name: shop
services:
  web:
    image: app
    x-yoho:
      proxy:
        hosts: ["*.example.com"]
        tls: true
        port: 80
  api:
    image: app
    x-yoho:
      proxy:
        hosts: ["A.Example.com"]
        port: 80
        buffering:
          responses: true
          max_response_body: 10
  twin:
    image: app
    x-yoho:
      proxy:
        hosts: ["a.example.com"]
        port: 80
`)
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := Load(context.Background(), dir, nil, nil, "shop", "")
	if err != nil {
		t.Fatal(err)
	}
	zero := 0
	got := CheckProxy(r, "compose", nil, config.ProxyConfig{Kind: "caddy", HTTPSPort: &zero})
	text := msgs(got, LevelError)
	for _, want := range []string{"wildcard", "max_response_body", "https_port"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %s in %s", want, text)
		}
	}
	if kamal := Check(r, "compose", nil); strings.Contains(msgs(kamal, LevelError), "max_response_body") {
		t.Fatal("kamal check must allow max_response_body")
	}
}
