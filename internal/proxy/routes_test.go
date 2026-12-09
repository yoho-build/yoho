package proxy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/remote"
)

func TestRouteConflictPinnedSemantics(t *testing.T) {
	for _, tc := range []struct {
		name              string
		desired, existing []string
		desiredPaths      []string
		paths             []string
		same, conflict    bool
	}{
		{name: "rename", desired: []string{"a.example.com"}, existing: []string{"a.example.com"}, conflict: true},
		{name: "same-name update", desired: []string{"a.example.com"}, existing: []string{"a.example.com"}, same: true},
		{name: "case literal", desired: []string{"A.example.com"}, existing: []string{"a.example.com"}},
		{name: "port literal", desired: []string{"a.example.com:80"}, existing: []string{"a.example.com"}},
		{name: "trailing dot literal", desired: []string{"a.example.com."}, existing: []string{"a.example.com"}},
		{name: "whitespace literal", desired: []string{" a.example.com"}, existing: []string{"a.example.com"}},
		{name: "CSV aliases", desired: []string{"a.example.com,b.example.com"}, existing: []string{"b.example.com"}, conflict: true},
		{name: "quoted CSV", desired: []string{`"a.example.com,b.example.com"`}, existing: []string{"a.example.com,b.example.com"}, conflict: true},
		{name: "live hosts already decoded", desired: []string{"a.example.com"}, existing: []string{"a.example.com,b.example.com"}},
		{name: "wildcard same", desired: []string{"*.example.com"}, existing: []string{"*.example.com"}, conflict: true},
		{name: "wildcard specific", desired: []string{"a.example.com"}, existing: []string{"*.example.com"}},
		{name: "catchall specific", desired: []string{"a.example.com"}},
		{name: "catchall same", conflict: true},
		{name: "empty flag catchall", desired: []string{""}, existing: []string{""}, conflict: true},
		{name: "quoted empty catchall", desired: []string{`""`}, existing: []string{""}, conflict: true},
		{name: "path route coexists", desired: []string{"a.example.com"}, existing: []string{"a.example.com"}, paths: []string{"/api"}},
		{name: "normalized root prefix", desired: []string{"a.example.com"}, existing: []string{"a.example.com"}, paths: []string{"///"}, conflict: true},
		{name: "root among prefixes", desired: []string{"a.example.com"}, existing: []string{"a.example.com"}, paths: []string{"/api", "/"}, conflict: true},
		{name: "disjoint path prefixes coexist", desired: []string{"a.example.com"}, desiredPaths: []string{"/v1", "/mcp"}, existing: []string{"a.example.com"}, paths: []string{"/"}},
		{name: "disjoint non-root prefixes coexist", desired: []string{"a.example.com"}, desiredPaths: []string{"/v1"}, existing: []string{"a.example.com"}, paths: []string{"/v2"}},
		{name: "overlapping path prefix", desired: []string{"a.example.com"}, desiredPaths: []string{"/v1/"}, existing: []string{"a.example.com"}, paths: []string{"/v1"}, conflict: true},
		{name: "overlapping among multiple prefixes", desired: []string{"a.example.com"}, desiredPaths: []string{"/v2", "/v1"}, existing: []string{"a.example.com"}, paths: []string{"/v1"}, conflict: true},
		{name: "same-name path prefix update", desired: []string{"a.example.com"}, desiredPaths: []string{"/v1"}, existing: []string{"a.example.com"}, paths: []string{"/v1"}, same: true},
		{name: "catchall disjoint path prefixes", desiredPaths: []string{"/v1"}, paths: []string{"/v2"}},
		{name: "catchall overlapping path prefix", desiredPaths: []string{"/v1"}, paths: []string{"/v1"}, conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desired, err := DesiredRoute("new", tc.desired, tc.desiredPaths)
			if err != nil {
				t.Fatal(err)
			}
			name := "old"
			if tc.same {
				name = "new"
			}
			live := Route{Service: name, Hosts: tc.existing, PathPrefixes: tc.paths, State: "stopped"}
			err = CheckRouteConflicts([]Route{desired}, []Route{live})
			var conflict *RouteConflictError
			if errors.As(err, &conflict) != tc.conflict {
				t.Fatalf("conflict=%v err=%v", tc.conflict, err)
			}
			if conflict != nil && (conflict.Desired != "new" || conflict.Existing != "old") {
				t.Fatalf("wrong routes: %+v", conflict)
			}
			// Local desired duplicates obey the very same engine rules.
			err = CheckRouteConflicts([]Route{live, desired}, nil)
			if (err != nil) != tc.conflict {
				t.Fatalf("local conflict=%v err=%v", tc.conflict, err)
			}
		})
	}
	if _, err := DesiredRoute("web", []string{`"unterminated`}, nil); err == nil {
		t.Fatal("malformed CSV accepted")
	}
	if _, err := DesiredRoute("web", nil, []string{`"unterminated`}); err == nil {
		t.Fatal("malformed --path-prefix CSV accepted")
	}
	rt, err := DesiredRoute("web", []string{"", "a.example.com", "a.example.com"}, nil)
	if err != nil || !reflect.DeepEqual(rt.Hosts, []string{"a.example.com", "a.example.com"}) {
		t.Fatalf("empty flag/duplicate same-route host: %+v %v", rt, err)
	}
	if err := CheckRouteConflicts([]Route{rt}, nil); err != nil {
		t.Fatal(err)
	}
	live, err := ParseRoutes(`{"api":{"hosts":["a.example.com"],"path_prefixes":["/api"],"targets":["api:80"]}}`)
	if err != nil || len(live) != 1 || !reflect.DeepEqual(live[0].PathPrefixes, []string{"/api"}) {
		t.Fatalf("path metadata lost: %+v %v", live, err)
	}
}

func TestRouteDisplayedCatchallAmbiguity(t *testing.T) {
	for _, hosts := range [][]string{nil, {"*"}, {"app.example.com"}, {"*.example.com"}} {
		want, err := DesiredRoute("new", hosts, nil)
		if err != nil {
			t.Fatal(err)
		}
		live, err := ParseRoutes(`{"old":{"hosts":["*"],"path_prefixes":["/"],"targets":["old:80"]}}`)
		if err != nil {
			t.Fatal(err)
		}
		err = CheckRouteConflicts([]Route{want}, live)
		var conflict *RouteConflictError
		blocked := len(hosts) == 0 || hosts[0] == "*"
		if errors.As(err, &conflict) != blocked {
			t.Fatalf("hosts=%v err=%v", hosts, err)
		}
		if conflict != nil && !conflict.DisplayAmbiguous {
			t.Fatal("display ambiguity not explained")
		}
		if live[0].Hosts[0] != "*" {
			t.Fatal("public List display changed")
		}
		live[0].PathPrefixes = []string{"/api"}
		if err := CheckRouteConflicts([]Route{want}, live); err != nil {
			t.Fatalf("distinct path rejected: %v", err)
		}
	}
	// Unlike live List, known desired literal '*' and catch-all are distinct.
	catchall, _ := DesiredRoute("catchall", nil, nil)
	literal, _ := DesiredRoute("literal", []string{"*"}, nil)
	if err := CheckRouteConflicts([]Route{catchall, literal}, nil); err != nil {
		t.Fatalf("known local hosts over-normalized: %v", err)
	}
}

func TestListFailsClosedLocalShell(t *testing.T) {
	if isolated(t) {
		return
	}
	// Every docker command is a disposable local shim: no real Docker/Server.
	dir := t.TempDir()
	shim := "#!/bin/sh\nset -eu\ncase \"$1 $2\" in\n'container ls')\n  case \"$PROXY_TEST_MODE\" in missing) exit 0;; stopped) printf 'exited\\n';; paused) printf 'paused\\n';; daemon) echo 'daemon unavailable' >&2; exit 42;; *) printf 'running\\n';; esac;;\n'container inspect')\n  printf '\\n';;\n'exec yoho-proxy')\n  case \"$PROXY_TEST_MODE\" in query) echo 'proxy query failed' >&2; exit 43;; empty) exit 0;; malformed) printf 'invalid\\n';; *) printf '{}\\n';; esac;;\n*) echo 'unexpected docker command' >&2; exit 99;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, mode := range []string{"missing", "running", "stopped", "paused", "daemon", "query", "empty", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("PROXY_TEST_MODE", mode)
			routes, err := List(context.Background(), &remote.Local{})
			wantErr := mode == "stopped" || mode == "paused" || mode == "daemon" || mode == "query" || mode == "empty" || mode == "malformed"
			if (err != nil) != wantErr || len(routes) != 0 {
				t.Fatalf("routes=%v err=%v", routes, err)
			}
			if mode == "stopped" && !errors.Is(err, ErrProxyStopped) {
				t.Fatalf("stopped mode want ErrProxyStopped, got %v", err)
			}
			if mode == "paused" && errors.Is(err, ErrProxyStopped) {
				t.Fatalf("paused mode must NOT be treated as ErrProxyStopped: %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "unexpected docker") {
				t.Fatal(err)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := &fakeHost{}
	if _, err := List(ctx, h); !errors.Is(err, context.Canceled) || len(h.scripts) != 0 {
		t.Fatalf("canceled query: %v %v", err, h.scripts)
	}
}

func TestCheckInheritedTLS(t *testing.T) {
	secure := Route{Service: "shop-production-web", Hosts: []string{"secure.example.com"}, TLS: true}
	plainRoot := Route{Service: "shop-production-plain", Hosts: []string{"plain.example.com"}}
	api := Route{Service: "shop-production-api", Hosts: []string{"plain.example.com", "secure.example.com"}, PathPrefixes: []string{"/v1"}}
	var e *InheritedTLSError
	if err := CheckInheritedTLS([]Route{secure, plainRoot, api}, nil, nil); !errors.As(err, &e) || e.Route != api.Service || e.Other != "secure.example.com" {
		t.Fatalf("mixed TLS in one App: %v", err)
	}
	// On the Server, a hostname without a root route counts as no TLS.
	if err := CheckInheritedTLS([]Route{secure, api}, nil, nil); !errors.As(err, &e) {
		t.Fatalf("missing root route: %v", err)
	}
	// Another App's live root route takes part.
	otherApp := Route{Service: "blog-production-web", Hosts: []string{"plain.example.com"}, TLS: true}
	if err := CheckInheritedTLS([]Route{secure, api}, []Route{otherApp}, nil); err != nil {
		t.Fatalf("both roots TLS: %v", err)
	}
	// A desired route replaces its own live version.
	stale := Route{Service: "shop-production-plain", Hosts: []string{"plain.example.com"}, TLS: true}
	if err := CheckInheritedTLS([]Route{secure, plainRoot, api}, []Route{stale}, nil); !errors.As(err, &e) {
		t.Fatalf("replaced live route: %v", err)
	}
	// A route the deploy removes no longer counts.
	oldRoot := Route{Service: "shop-production-old", Hosts: []string{"plain.example.com"}, TLS: true}
	if err := CheckInheritedTLS([]Route{secure, api}, []Route{oldRoot}, nil); err != nil {
		t.Fatalf("kept old root: %v", err)
	}
	if err := CheckInheritedTLS([]Route{secure, api}, []Route{oldRoot}, map[string]bool{"shop-production-old": true}); !errors.As(err, &e) {
		t.Fatalf("removed old root still counted: %v", err)
	}
	// One hostname, or a route serving /, is fine.
	single := Route{Service: "shop-production-api", Hosts: []string{"secure.example.com"}, PathPrefixes: []string{"/v1"}}
	root := Route{Service: "shop-production-api", Hosts: []string{"plain.example.com", "secure.example.com"}, PathPrefixes: []string{"/", "/v1"}}
	for _, rt := range []Route{single, root} {
		if err := CheckInheritedTLS([]Route{secure, plainRoot, rt}, nil, nil); err != nil {
			t.Errorf("%v: %v", rt, err)
		}
	}
}

func TestCheckInheritedTLSOtherAppsPathRoutes(t *testing.T) {
	a := Route{Service: "blog-production-a", Hosts: []string{"a.example.com"}, TLS: true}
	b := Route{Service: "blog-production-b", Hosts: []string{"b.example.com"}, TLS: true}
	v1 := Route{Service: "blog-production-v1", Hosts: []string{"a.example.com", "b.example.com"}, PathPrefixes: []string{"/v1"}}
	live := []Route{a, b, v1}
	// Taking over a.example.com's root without TLS breaks blog's /v1.
	mine := Route{Service: "shop-production-web", Hosts: []string{"a.example.com"}}
	var e *InheritedTLSError
	if err := CheckInheritedTLS([]Route{mine}, live, nil); !errors.As(err, &e) || e.Route != v1.Service || e.By != mine.Service {
		t.Fatalf("other App's path route: %v", err)
	}
	mine.TLS = true
	if err := CheckInheritedTLS([]Route{mine}, live, nil); err != nil {
		t.Fatalf("same TLS: %v", err)
	}
	// Already mixed before this deploy: not refused.
	b.TLS = false
	if err := CheckInheritedTLS([]Route{mine}, []Route{a, b, v1}, nil); err != nil {
		t.Fatalf("pre-existing mix: %v", err)
	}
}

func TestCheckInheritedTLSOffline(t *testing.T) {
	secure := Route{Service: "shop-production-web", Hosts: []string{"secure.example.com"}, TLS: true}
	api := Route{Service: "shop-production-api", Hosts: []string{"other.example.com", "secure.example.com"}, PathPrefixes: []string{"/v1"}}
	// other.example.com's root may be another App's: unknown offline.
	if err := CheckInheritedTLSOffline([]Route{secure, api}); err != nil {
		t.Fatalf("unknown root judged offline: %v", err)
	}
	plainRoot := Route{Service: "shop-production-plain", Hosts: []string{"other.example.com"}}
	var e *InheritedTLSError
	if err := CheckInheritedTLSOffline([]Route{secure, plainRoot, api}); !errors.As(err, &e) {
		t.Fatalf("known mix: %v", err)
	}
}
