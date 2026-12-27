package deploy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

func TestExports(t *testing.T) {
	ctx := context.Background()
	if !ValidVersion("abc.1") || ValidVersion("../x") {
		t.Error("ValidVersion")
	}
	out, err := EscapeDollars([]byte("a: x$y\n"))
	if err != nil || !strings.Contains(string(out), "x$$y") {
		t.Errorf("EscapeDollars: %q %v", out, err)
	}
	withRoot(t)
	h := &remote.Local{}
	p := release.Dir("a", "b", "v1") + "/release.json"
	if err := WriteJSON(ctx, h, p, release.Release{App: "a", Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	r, err := ReadRelease(ctx, h, p)
	if err != nil || r.Version != "v1" {
		t.Fatalf("ReadRelease: %+v %v", r, err)
	}
	rels, err := ListReleases(ctx, h, "a", "b")
	if err != nil || len(rels) != 1 {
		t.Fatalf("ListReleases: %v %v", rels, err)
	}
	if len(SHA256Hex(nil)) != 64 || string(EnvFile(map[string]string{"A": "1"})) != "A=\"1\"\n" {
		t.Error("SHA256Hex/EnvFile")
	}
}

func TestLookupRouteSpecFollowsCurrentSymlink(t *testing.T) {
	withRoot(t)
	app := filepath.Join(release.Root, "apps", "shop", "production")
	rel := filepath.Join(app, "releases", "v1")
	if err := os.MkdirAll(rel, 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"app":"shop","destination":"production","proxy_routes":{"web":{"name":"shop-production-web","targets":["web:80"]}}}`)
	if err := os.WriteFile(filepath.Join(rel, "release.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("releases/v1", filepath.Join(app, "current")); err != nil {
		t.Fatal(err)
	}
	got, err := LookupRouteSpec(context.Background(), &remote.Local{}, "shop-production-web")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "shop-production-web" || len(got.Targets) != 1 {
		t.Fatalf("%+v", got)
	}
}
