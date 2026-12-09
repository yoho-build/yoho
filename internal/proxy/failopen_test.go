package proxy

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// TestScriptsDoNotHideAFailedStateRead fails when a generated Proxy script
// treats a failed read as empty data or as an absent container, ignores a
// failed move of proxy state, ignores a failed undo step, or removes the
// switch container without checking. It covers every script the package
// generates: the fixed builders and everything sent to a Server while the
// Proxy operations below run.
func TestScriptsDoNotHideAFailedStateRead(t *testing.T) {
	if isolated(t) {
		return
	}
	scripts := allProxyScripts(t)
	if len(scripts) < 40 {
		t.Fatalf("only %d scripts were recorded", len(scripts))
	}
	for name, script := range scripts {
		for _, line := range strings.Split(script, "\n") {
			if hidesFailedRead(line) || hidesFailedInspect(line) || absenceFromFailedInspect(line) || readInArgument(line) {
				t.Errorf("%s hides a failed read: %s", name, line)
			}
			if ignoresFailure(line) {
				t.Errorf("%s ignores a failure: %s", name, line)
			}
		}
		if uncheckedTempRemoval(script) {
			t.Errorf("%s removes the switch container without checking", name)
		}
	}
}

// recordingHost records every script sent to the Server, including uploaded
// .sh files, while it runs them on the fake Server.
type recordingHost struct {
	*remote.Local
	scripts map[string]string
	op      string
}

func (h *recordingHost) record(s string) {
	h.scripts[h.op+"#"+strconv.Itoa(len(h.scripts))] = s
}

func (h *recordingHost) Run(ctx context.Context, cmd remote.Cmd) error {
	h.record(cmd.Script)
	return h.Local.Run(ctx, cmd)
}

func (h *recordingHost) Output(ctx context.Context, cmd remote.Cmd) (string, error) {
	h.record(cmd.Script)
	return h.Local.Output(ctx, cmd)
}

func (h *recordingHost) WriteFile(ctx context.Context, path string, data []byte, mode os.FileMode, sudo bool) error {
	if strings.HasSuffix(path, ".sh") {
		h.record(string(data))
	}
	return h.Local.WriteFile(ctx, path, data, mode, sudo)
}

// allProxyScripts is generatedScripts plus every script the Proxy operations
// send while a kamal-proxy boots, recreates, deploys and removes a route,
// switches to Caddy, Caddy deploys, removes, reboots with new settings and
// starts, and the Server switches back.
func allProxyScripts(t *testing.T) map[string]string {
	t.Helper()
	out := generatedScripts(t)
	state, local := newScriptEnv(t)
	h := &recordingHost{Local: local, scripts: map[string]string{}}
	ctx := context.Background()
	kamal := config.ProxyConfig{}
	port := 8443
	caddy := config.ProxyConfig{Kind: "caddy"}
	caddy2 := config.ProxyConfig{Kind: "caddy", HTTPSPort: &port}
	metrics := config.ProxyConfig{Metrics: true}
	steps := []struct {
		name string
		run  func() error
	}{
		{"kamal-boot", func() error {
			return BootWith(ctx, h, kamal, io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
		}},
		{"kamal-deploy", func() error { return DeployRoute(ctx, h, kamal, webSpec) }},
		{"kamal-list", func() error { _, err := List(ctx, h); return err }},
		{"kamal-recreate", func() error {
			return BootWith(ctx, h, metrics, io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
		}},
		{"to-caddy", func() error {
			writeRoute(t, state, "web", "a.test", "web:80")
			return Switch(ctx, h, SwitchOptions{Timing: testTiming(), Want: KindCaddy, Config: caddy, Lookup: func(string) (RouteSpec, error) { return webSpec, nil }})
		}},
		{"caddy-deploy", func() error { return deployAPI(ctx, h, "api") }},
		{"caddy-remove", func() error { return RemoveRoute(ctx, h, "api") }},
		{"caddy-list", func() error { _, err := List(ctx, h); return err }},
		{"caddy-settings", func() error {
			return BootWith(ctx, h, caddy2, io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
		}},
		{"caddy-start", func() error {
			return BootWith(ctx, h, caddy2, io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
		}},
		{"to-kamal", func() error {
			return Switch(ctx, h, SwitchOptions{Timing: testTiming(), Want: KindKamal, Config: config.ProxyConfig{Kind: "kamal-proxy"}})
		}},
		{"kamal-remove", func() error { return Remove(ctx, h, "web") }},
	}
	for _, s := range steps {
		h.op = s.name
		if err := s.run(); err != nil {
			var logs strings.Builder
			for _, pat := range []string{"proxy/switch/*/*", "proxy/caddy/boot/*/*"} {
				files, _ := filepath.Glob(filepath.Join(release.Root, pat))
				for _, f := range files {
					if b := filepath.Base(f); b == "journal" || b == "log" {
						logs.WriteString(f + ":\n" + readFile(t, f) + "\n")
					}
				}
			}
			t.Fatalf("%s: %v\n%s", s.name, err, logs.String())
		}
	}
	for k, v := range h.scripts {
		out[k] = v
	}
	return out
}

func hidesFailedRead(line string) bool {
	if strings.Contains(line, "printf '[]'") || strings.Contains(line, `printf "[]"`) {
		if !strings.Contains(line, "absent") {
			return true
		}
	}
	for _, bad := range []string{
		"|| echo '[]'", `|| echo "[]"`, "|| echo '{}'", `|| echo "{}"`,
		"|| printf '[]'", `|| printf "[]"`, "|| printf '{}'", `|| printf "{}"`,
		"|| echo false", "|| echo none",
	} {
		if strings.Contains(line, bad) {
			return true
		}
	}
	if !strings.Contains(line, "|| true") {
		return false
	}
	return strings.Contains(line, "kamal-proxy.state") || strings.Contains(line, " mv ") || strings.Contains(line, "state.json")
}

// hidesFailedInspect flags a container inspect whose failure becomes empty
// output. Scripts tell an absent container from a failed Docker call with
// `container ls` (containerQuery, q_cid), so an inspect never needs `|| true`.
func hidesFailedInspect(line string) bool {
	return containerInspect(line) && strings.Contains(line, "|| true")
}

// absenceFromFailedInspect flags an existence check by a silenced inspect
// (`if docker container inspect X >/dev/null 2>&1`): a Docker failure reads
// as an absent container.
func absenceFromFailedInspect(line string) bool {
	if !containerInspect(line) || !strings.Contains(line, ">/dev/null 2>&1") {
		return false
	}
	return strings.Contains(line, "if ") || strings.Contains(line, "||") || strings.Contains(line, "&&")
}

// readInArgument flags a Docker read inside another command's argument
// (`printf '%s' "$(docker ...)"`): set -e does not see its failure, so it
// prints empty data. Reads are assignments of their own.
func readInArgument(line string) bool {
	t := strings.TrimSpace(line)
	return (strings.HasPrefix(t, "printf ") || strings.HasPrefix(t, "echo ")) && strings.Contains(t, "$(docker ")
}

// containerInspect is a container inspect, not an image, network or volume
// inspect (whose `|| pull`/`|| create` fallbacks fail on their own).
func containerInspect(line string) bool {
	return strings.Contains(line, "docker container inspect") || strings.Contains(line, "docker inspect")
}

// ignoresFailure flags a mutating Docker or file command whose failure is
// swallowed. The journaled scripts run under set -e and check nothing by hand.
func ignoresFailure(line string) bool {
	if !strings.Contains(line, "|| true") && !strings.Contains(line, "|| :") {
		return false
	}
	for _, m := range []string{"docker rm", "docker rename", "docker start", "docker stop", "docker run", "network connect", "ln -s", "rm -f \"$fence\""} {
		if strings.Contains(line, m) {
			return true
		}
	}
	return false
}

func uncheckedTempRemoval(script string) bool {
	for _, line := range strings.Split(script, "\n") {
		if !strings.Contains(line, "docker rm") || !strings.Contains(line, "yoho-proxy-switch-") {
			continue
		}
		if strings.Contains(line, "if !") || strings.Contains(line, "if docker rm") {
			continue
		}
		return true
	}
	return false
}

// TestGuardTellsAbsenceFromADockerFailure: the kind guard every route change
// and boot runs under the lock. An absent Proxy is allowed only where the
// guard says absent; a failed Docker query refuses instead of reading as
// absent or as kamal-proxy.
func TestGuardTellsAbsenceFromADockerFailure(t *testing.T) {
	if isolated(t) {
		return
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, state string)
		allow []string
		code  int
	}{
		{"absent allowed", func(*testing.T, string) {}, []string{"caddy", "absent"}, 0},
		{"absent refused", func(*testing.T, string) {}, []string{"caddy"}, exitKind},
		{"caddy", func(t *testing.T, s string) { putContainer(t, s, ContainerName, "caddy") }, []string{"caddy"}, 0},
		{"kamal is drift", func(t *testing.T, s string) { putContainer(t, s, ContainerName, "") }, []string{"caddy", "absent"}, exitKind},
		{"old caddy only", func(t *testing.T, s string) { putContainer(t, s, ContainerName+"-old", "caddy") }, []string{"caddy"}, 0},
		{"failed query, absent allowed", func(t *testing.T, s string) { writeFile(t, filepath.Join(s, "query-fail"), "1") }, []string{"kamal-proxy", "absent"}, 1},
		{"failed query, kamal allowed", func(t *testing.T, s string) {
			putContainer(t, s, ContainerName, "caddy")
			writeFile(t, filepath.Join(s, "query-fail"), "1")
		}, []string{"kamal-proxy"}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state, host := newScriptEnv(t)
			c.setup(t, state)
			var b strings.Builder
			b.WriteString("set -eu\n")
			writeGuard(&b, guard{Allow: c.allow})
			err := host.Run(context.Background(), remote.Cmd{Script: b.String()})
			code := 0
			if err != nil {
				var ok bool
				if code, _, ok = exitCode(err); !ok {
					t.Fatal(err)
				}
			}
			if code != c.code {
				t.Fatalf("exit %d, want %d: %v", code, c.code, err)
			}
		})
	}
}

// TestDockerFailureIsNotAnAbsentProxy: the Go-side read and a kamal boot
// refuse when Docker fails, instead of treating the Proxy as absent and
// creating one.
func TestDockerFailureIsNotAnAbsentProxy(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	writeFile(t, filepath.Join(state, "query-fail"), "1")
	if _, _, _, _, exists, err := inspectProxyImage(context.Background(), host); err == nil {
		t.Fatalf("a failed query read as exists=%v", exists)
	}
	if err := BootWith(context.Background(), host, config.ProxyConfig{}, io.Discard, BootOptions{Recreate: true, Timing: testTiming()}); err == nil {
		t.Fatal("boot went ahead on a failed Docker query")
	}
	if got := containers(t, state); len(got) != 0 {
		t.Fatalf("boot created %v", got)
	}
}
