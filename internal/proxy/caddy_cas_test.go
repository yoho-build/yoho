package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/proxy/spec"
	"github.com/yoho-build/yoho/internal/remote"
)

func TestRouteNameAllowsUppercase(t *testing.T) {
	if _, err := SpecFor("shop-prod-Web", config.ServiceProxy{Port: 80}); err != nil {
		t.Fatal(err)
	}
}

func TestNoteDrainSplitsWarning(t *testing.T) {
	warn, rest := NoteDrain(&DrainTimeout{Route: "web", Pending: []string{"old:80"}})
	if rest != nil || !strings.Contains(warn, "web") {
		t.Fatalf("warn %q rest %v", warn, rest)
	}
	warn, rest = NoteDrain(errors.New("boom"))
	if warn != "" || rest == nil {
		t.Fatalf("warn %q rest %v", warn, rest)
	}
}

func TestSwitchScriptExitCodesAndUnpublishedHTTP(t *testing.T) {
	zero := 0
	if args := caddyRunArgs(config.ProxyConfig{Kind: "caddy", HTTPPort: &zero, HTTPSPort: &zero}); strings.Contains(strings.Join(args, " "), "--publish") {
		t.Fatalf("unpublished HTTP still publishes: %v", args)
	}
	if skip := networkPlanScript("/plan", true); strings.Contains(skip, LabelAttach) {
		t.Fatal("SkipNetwork still plans the scoped networks")
	}
	if !strings.Contains(commitScript(-1, 1, "digest", "/stage", "/live", ""), "cmp -s") {
		t.Fatal("missing current is not recovered from a generation")
	}
}

type casHost struct {
	fakeHost
	snaps []string
	n     int
	runs  int
	files map[string][]byte
}

func (h *casHost) Output(_ context.Context, c remote.Cmd) (string, error) {
	h.scripts = append(h.scripts, c.Script)
	if strings.Contains(c.Script, "current=yes") {
		return "current=yes", nil
	}
	if strings.Contains(c.Script, "docker container ls") {
		i := h.n
		if i >= len(h.snaps) {
			i = len(h.snaps) - 1
		}
		h.n++
		if strings.Contains(c.Script, "digest=") {
			return h.snaps[i] + "\ndigest=" + sha256Hex([]byte(h.snaps[i])), nil
		}
		return h.snaps[i], nil
	}
	return "", nil
}

func (h *casHost) Run(_ context.Context, c remote.Cmd) error {
	h.scripts = append(h.scripts, c.Script)
	if strings.Contains(c.Script, "caddy reload") || strings.Contains(c.Script, "cmp -s") {
		h.runs++
		if h.runs == 1 {
			return &remote.ExitError{Code: exitConflict, Stderr: "proxy generation changed"}
		}
	}
	return nil
}

func (h *casHost) WriteFile(_ context.Context, path string, body []byte, _ os.FileMode, _ bool) error {
	if h.files == nil {
		h.files = map[string][]byte{}
	}
	h.files[path] = append([]byte(nil), body...)
	return nil
}

func snapText(names ...string) string {
	var routes []RouteSpec
	for _, name := range names {
		routes = append(routes, RouteSpec{Name: name, Targets: []string{name + ":80"}, Options: spec.Options{Hosts: []string{name + ".test"}}})
	}
	st := caddyState{Generation: 1, Settings: Settings{HTTPPort: 80, HTTPSPort: 443}, Routes: routes}
	state, _ := json.Marshal(st)
	live := []byte(`{"apps":{}}`)
	return "status=true\nkind=caddy\ngen=0000000001\n" +
		blob("state", state) + blob("caddy", live) + blob("live", live) +
		"gens ok\npending ABSENT\nhwm ABSENT\n.\n"
}

func blob(name string, b []byte) string {
	return name + " " + itoa(len(b)) + "\n" + string(b) + "\n"
}

func itoa(n int) string {
	return strings.TrimLeft(strings.ReplaceAll(strings.Repeat("0", 0)+jsonNumber(n), "\n", ""), "\n")
}

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestCommitCaddyKeepsConcurrentRoute(t *testing.T) {
	h := &casHost{snaps: []string{snapText("other"), snapText("other", "extra")}}
	err := commitCaddy(context.Background(), h, "", *testTiming(), func(st caddyState) (caddyState, error) {
		st.Routes = upsertRoute(st.Routes, RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"web.test"}}})
		return st, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	matched := false
	for path, body := range h.files {
		if !strings.HasSuffix(path, "state.json") {
			continue
		}
		var got caddyState
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, rt := range got.Routes {
			names[rt.Name] = true
		}
		matched = matched || (names["other"] && names["extra"] && names["web"])
	}
	if !matched {
		t.Fatalf("no generation kept the concurrent route: %+v", h.files)
	}
}
