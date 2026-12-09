package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/proxy/spec"

	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// testShell is the fake Server's /bin/sh: dash when the machine has it (the
// POSIX shell Debian and Ubuntu Servers use, and much cheaper to start than
// bash in sh mode), else the system sh.
var testShell = func() string {
	if _, err := os.Stat("/bin/dash"); err == nil {
		return "/bin/dash"
	}
	return "/bin/sh"
}()

func newScriptEnv(t *testing.T) (string, *remote.Local) {
	t.Helper()
	base := t.TempDir()
	state := filepath.Join(base, "state")
	bin := filepath.Join(base, "bin")
	if err := os.MkdirAll(filepath.Join(state, "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	docker := `#!__SH__
S=` + state + `
T=` + fakeTemplate + `
cdir() { printf '%s/c/%s' "$S" "$1"; }
exists() { [ -n "$1" ] && [ -d "$(cdir "$1")" ]; }
put() { mkdir -p "$(cdir "$1")"; printf '%s' "$2" > "$(cdir "$1")/$3"; }
kindof() { if [ -f "$(cdir "$1")/kind" ]; then cat "$(cdir "$1")/kind"; fi; }
idof() { if [ -f "$(cdir "$1")/id" ]; then cat "$(cdir "$1")/id"; else printf '%s' "$1"; fi; }
resolve() {
  if exists "$1"; then printf '%s' "$1"; return; fi
  for d in "$S"/c/*; do
    [ -d "$d" ] || continue
    if [ "$(idof "$(basename "$d")")" = "$1" ]; then basename "$d"; return; fi
  done
  printf '%s' "$1"
}
# cjson prints the container's inspect object; the template helper renders it.
cjson() {
  d=$(cdir "$1")
  run=$(cat "$d/running" 2>/dev/null || echo false)
  labels=""
  for pair in "yoho.proxy.kind:kind" "yoho.proxy.config:hash" "yoho.proxy.switch:switch"; do
    key=${pair%%:*}; f=${pair#*:}
    if [ -s "$d/$f" ]; then labels="$labels${labels:+,}\"$key\":\"$(cat "$d/$f")\""; fi
  done
  nets=""
  if [ -f "$d/nets" ]; then
    while IFS= read -r n; do [ -n "$n" ] && nets="$nets${nets:+,}\"$n\":{}"; done < "$d/nets"
  fi
  st=exited
  if [ "$run" = true ]; then st=running; fi
  printf '{"Id":"%s","Name":"/%s","State":{"Running":%s,"Status":"%s"},"Config":{"Image":"img","Labels":{%s}},"HostConfig":{"PortBindings":{}},"NetworkSettings":{"Networks":{%s}}}' "$(idof "$1")" "$1" "$run" "$st" "$labels" "$nets"
}
inspect() {
  if [ -f "$S/query-fail" ]; then echo 'Cannot connect to the Docker daemon' >&2; exit 1; fi
  fmt=""
  if [ "${1:-}" = -f ] || [ "${1:-}" = --format ]; then fmt=$2; shift 2; fi
  name=$(resolve "${1:-}")
  if ! exists "$name"; then echo "Error: No such object: ${1:-}" >&2; exit 1; fi
  if [ -z "$fmt" ]; then printf '[]\n'; exit 0; fi
  cjson "$name" | "$T" inspect "$fmt"
  exit $?
}
# kill-at: hand a kill point to the operation that holds the fence, so a
# test can kill a run that Go launched (its directory name is random).
if [ -f "$S/kill-at" ] && [ -f "__REL__/proxy/switching" ]; then
  fid=$(sed -n 's/^id=//p' "__REL__/proxy/switching")
  case "$fid" in
    boot-*) od="__ROOT__/boot/${fid#boot-}";;
    *) od="__REL__/proxy/switch/$fid";;
  esac
  if [ -d "$od" ]; then mv "$S/kill-at" "$od/kill"; fi
fi
case "$1" in
  info) printf 'json-file\n'; exit 0;;
  image|pull)
    printf '%s\n' "$1" >> "$S/calls"
    if [ -f "$S/pull-fail" ]; then echo 'pull failed' >&2; exit 1; fi
    exit 0;;
  volume)
    printf 'volume %s\n' "$2" >> "$S/calls"
    if [ "$2" = inspect ] && [ -f "$S/no-volume" ]; then exit 1; fi
    exit 0;;
  network)
    shift
    case "$1" in
      ls)
        if [ -d "$S/nets" ]; then for n in "$S"/nets/*; do [ -f "$n" ] && printf '%s\n' "$(basename "$n")"; done; fi
        exit 0;;
      inspect) exit 0;;
      connect)
        if [ -f "$S/connect-fail" ]; then echo 'connect failed' >&2; exit 1; fi
        name=$(resolve "$3")
        if ! exists "$name"; then echo "Error: No such container: $3" >&2; exit 1; fi
        if [ -f "$S/connect-noop" ]; then exit 0; fi
        if [ -f "$(cdir "$name")/nets" ] && grep -Fqx -- "$2" "$(cdir "$name")/nets"; then
          echo "Error response from daemon: endpoint with name $name already exists in network $2" >&2; exit 1
        fi
        printf '%s\n' "$2" >> "$(cdir "$name")/nets"
        exit 0;;
      *) exit 0;;
    esac;;
  ps) exit 0;;
  inspect) shift; inspect "$@";;
  container)
    shift
    case "$1" in
      inspect) shift; inspect "$@";;
      ls)
        shift
        if [ -f "$S/query-fail" ]; then echo 'Cannot connect to the Docker daemon' >&2; exit 1; fi
        fmt='{{.Names}}'; fname=""; fid=""
        while [ $# -gt 0 ]; do
          case "$1" in
            --filter)
              case "$2" in
                name=*) fname=${2#name=}; fname=${fname#^/}; fname=${fname%\$};;
                id=*) fid=${2#id=};;
              esac
              shift 2;;
            --format) fmt=$2; shift 2;;
            *) shift;;
          esac
        done
        for d in "$S"/c/*; do
          [ -d "$d" ] || continue
          n=$(basename "$d")
          if [ -n "$fname" ] && [ "$n" != "$fname" ]; then continue; fi
          if [ -n "$fid" ] && [ "$(idof "$n")" != "$fid" ]; then continue; fi
          st=exited
          if [ "$(cat "$d/running" 2>/dev/null)" = true ]; then st=running; fi
          labels=""
          for pair in "yoho.proxy.kind:kind" "yoho.proxy.config:hash" "yoho.proxy.switch:switch"; do
            key=${pair%%:*}; f=${pair#*:}
            if [ -s "$d/$f" ]; then labels="$labels${labels:+,}\"$key\":\"$(cat "$d/$f")\""; fi
          done
          printf '{"ID":"%s","Names":"%s","Image":"img","State":"%s","Labels":{%s}}' "$(idof "$n")" "$n" "$st" "$labels" | "$T" ls "$fmt" || exit 1
        done
        exit 0;;
    esac
    exit 0;;
  exec)
    name=$(resolve "$2")
    shift 2
    text="$*"
    printf 'exec %s %s\n' "$name" "$text" >> "$S/execs"
    if ! exists "$name"; then echo "Error: No such container: $name" >&2; exit 1; fi
    if [ "$(cat "$(cdir "$name")/running" 2>/dev/null || echo false)" != true ]; then echo "Error: container $name is not running" >&2; exit 1; fi
    case "$text" in
      *curl*)
        if [ "$(kindof "$name")" != caddy ]; then echo 'executable file not found in $PATH' >&2; exit 1; fi
        # admin-down names a container id whose admin API does not answer.
        if [ -f "$S/admin-down" ] && [ "$(cat "$(cdir "$name")/id")" = "$(cat "$S/admin-down")" ]; then echo 'curl: (7) connection refused' >&2; exit 7; fi
        ;;
    esac
    case "$text" in
      *reload*)
        if [ -f "$S/reload-fail" ]; then exit 1; fi
        cfg=""
        prev=""
        for a in $text; do
          if [ "$prev" = --config ]; then cfg=$a; fi
          prev=$a
        done
        case "$cfg" in
          /etc/yoho-proxy/*) cfg="__ROOT__${cfg#/etc/yoho-proxy}";;
        esac
        if [ "$(head -c 1 "$cfg")" != "{" ] || [ "$(tr -d ' \n\t' < "$cfg" | tail -c 1)" != "}" ]; then echo 'caddy: invalid config' >&2; exit 1; fi
        cp "$cfg" "$(cdir "$name")/admin"
        exit 0;;
      *upstreams*)
        n=$(cat "$S/ups" 2>/dev/null || echo 0)
        printf '[{"address":"old:80","num_requests":%s}]\n' "$n"
        if [ "$n" != 0 ]; then echo 0 > "$S/ups"; fi
        exit 0;;
      *2019/id/*)
        id=${text##*/id/}
        id=${id%% *}
        if [ -f "$S/ready-never" ]; then
          case "$(cat "$(cdir "$name")/id")" in
            id-*) echo 'not ready' >&2; exit 1;;
          esac
        fi
        n=$(cat "$S/ready-fails" 2>/dev/null || echo 0)
        if [ "$n" != 0 ]; then echo $((n-1)) > "$S/ready-fails"; echo 'not ready' >&2; exit 1; fi
        if grep -q "$id" "$(cdir "$name")/admin"; then exit 0; fi
        echo 'unknown id' >&2
        exit 1;;
      *2019/config*)
        n=$(cat "$S/ready-fails" 2>/dev/null || echo 0)
        if [ "$n" != 0 ]; then echo $((n-1)) > "$S/ready-fails"; echo 'not ready' >&2; exit 1; fi
        if [ ! -f "$(cdir "$name")/admin" ]; then echo 'no config' >&2; exit 1; fi
        cat "$(cdir "$name")/admin"
        exit 0;;
      *http_code*) printf '200'; exit 0;;
      *kamal-proxy\ list*)
        if [ -f "$S/list-fail" ]; then echo 'list failed' >&2; exit 1; fi
        case "$text" in
          *--json*)
            n=0
            for f in "$S"/routes/*; do [ -f "$f" ] && n=$((n+1)); done
            if [ "$n" = 0 ]; then printf '{}\n'; exit 0; fi
            printf '{\n'
            sep=""
            for f in "$S"/routes/*; do
              [ -f "$f" ] || continue
              h=$(sed -n 1p "$f")
              [ -n "$h" ] || h='*'
              pfx=$(sed -n 3p "$f")
              [ -n "$pfx" ] || pfx=/
              tls=$(sed -n 4p "$f")
              if [ "$tls" = 1 ]; then tls=true; else tls=false; fi
              printf '%s  "%s": {\n    "hosts": ["%s"],\n    "path_prefixes": ["%s"],\n    "targets": ["%s"],\n    "tls": %s,\n    "state": "running"\n  }' "$sep" "$(basename "$f")" "$h" "$pfx" "$(sed -n 2p "$f")" "$tls"
              sep=$(printf ',\n')
            done
            printf '\n}\n'
            ;;
          *)
            printf '\033[3;94mService\033[0m  \033[3;94mHost\033[0m  \033[3;94mPath\033[0m  \033[3;94mTarget\033[0m  \033[3;94mState\033[0m  \033[3;94mTLS\033[0m  \033[3;94mRollout\033[0m\n'
            for f in "$S"/routes/*; do
              [ -f "$f" ] || continue
              printf '\033[1;34m%s\033[0m  %s  /  %s  running  no  no\n' "$(basename "$f")" "$(sed -n 1p "$f")" "$(sed -n 2p "$f")"
            done
            ;;
        esac
        exit 0;;
      *kamal-proxy\ deploy*)
        svc=""; target=""; host=""; prefix=""
        set -f
        set -- $text
        while [ $# -gt 0 ]; do
          case "$1" in
            deploy) svc=$2; shift 2;;
            --target) target=$2; shift 2;;
            --host) host="${host}${host:+,}$2"; shift 2;;
            --path-prefix) prefix=$2; shift 2;;
            *) shift;;
          esac
        done
        mkdir -p "$S/routes"
        if [ -s "$S/scoped-net" ] && ! grep -qx "$(cat "$S/scoped-net")" "$(cdir "$name")/nets" 2>/dev/null; then echo 'no route to backend' >&2; exit 1; fi
        for f in "$S"/routes/*; do
          [ -f "$f" ] || continue
          if [ "$(basename "$f")" != "$svc" ] && [ -n "$host" ] && [ "$(sed -n 1p "$f")" = "$host" ]; then echo hostname conflict >&2; exit 1; fi
        done
        printf '%s\n%s\n%s\n' "$host" "$target" "$prefix" > "$S/routes/$svc"
        printf 'deploy %s\n' "$svc" >> "$S/order"
        printf '[' > "$S/kamal-proxy.state"
        set +f
        sep=""
        for f in "$S"/routes/*; do
          [ -f "$f" ] || continue
          printf '%s{"name":"%s"}' "$sep" "$(basename "$f")" >> "$S/kamal-proxy.state"
          sep=,
        done
        printf ']\n' >> "$S/kamal-proxy.state"
        exit 0;;
      *kamal-proxy\ remove*)
        if [ -f "$S/remove-fail" ]; then echo 'remove failed' >&2; exit 1; fi
        set -- $text
        printf 'remove %s\n' "$3" >> "$S/order"
        rm -f "$S/routes/$3"
        exit 0;;
      *kamal-proxy.state*)
        if [ -f "$S/state-unreadable" ] && [ -e "$S/kamal-proxy.state" ]; then echo 'unreadable' >&2; exit 1; fi
        if [ ! -f "$S/kamal-proxy.state" ]; then exit 3; fi
        cat "$S/kamal-proxy.state"
        exit 0;;
      *) exit 0;;
    esac;;
  run)
    printf 'run\n' >> "$S/calls"
    case "$*" in
      *'--entrypoint test'*)
        if [ -e "$S/kamal-proxy.state" ]; then exit 0; fi
        exit 1;;
      *'--entrypoint cat'*)
        if [ -e "$S/kamal-proxy.state" ] && [ ! -f "$S/kamal-proxy.state" ]; then echo 'unreadable' >&2; exit 1; fi
        if [ -f "$S/state-unreadable" ] && [ -e "$S/kamal-proxy.state" ]; then echo 'unreadable' >&2; exit 1; fi
        if [ ! -f "$S/kamal-proxy.state" ]; then echo 'unreadable' >&2; exit 1; fi
        cat "$S/kamal-proxy.state"
        exit 0;;
    esac
    name=yoho-proxy
    kind=""
    hash=""
    sw=""
    net=""
    while [ $# -gt 0 ]; do
      case "$1" in
        --name) name=$2; shift 2;;
        --network) net=$2; shift 2;;
        --label)
          case "$2" in
            yoho.proxy.kind=*) kind=${2#*=};;
            yoho.proxy.config=*) hash=${2#*=};;
            yoho.proxy.switch=*) sw=${2#*=};;
          esac
          shift 2;;
        *) shift;;
      esac
    done
    if exists "$name"; then echo "docker: Error response from daemon: Conflict. The container name \"/$name\" is already in use." >&2; exit 125; fi
    if [ -f "$S/run-fail" ]; then echo 'docker: Error response from daemon: port is already allocated.' >&2; exit 125; fi
    put "$name" "id-$name-$$" id
    put "$name" "$kind" kind
    put "$name" "$hash" hash
    if [ -n "$sw" ]; then put "$name" "$sw" switch; fi
    if [ -n "$net" ]; then printf '%s\n' "$net" > "$(cdir "$name")/nets"; fi
    if [ -f "$S/run-fail-created" ]; then put "$name" false running; echo 'docker: Error response from daemon: driver failed programming external connectivity.' >&2; exit 125; fi
    put "$name" true running
    printf 'run %s\n' "$name" >> "$S/order"
    if [ -f "__ROOT__/current/caddy.json" ]; then cp "__ROOT__/current/caddy.json" "$(cdir "$name")/admin"; else printf '{}\n' > "$(cdir "$name")/admin"; fi
    if [ -f "$S/empty-array" ] && [ "$kind" != caddy ] && [ ! -e "$S/kamal-proxy.state" ]; then printf '[]\n' > "$S/kamal-proxy.state"; fi
    if [ "$kind" != caddy ] && [ -f "$S/kamal-proxy.state" ]; then
      mkdir -p "$S/routes"
      grep -o '"name":"[^"]*"' "$S/kamal-proxy.state" | while IFS= read -r pair; do
        n=${pair#\"name\":\"}
        n=${n%\"}
        if [ -n "$n" ] && [ ! -f "$S/routes/$n" ]; then printf '%s\n%s\n%s\n' '*' 'old:80' / > "$S/routes/$n"; fi
      done
    fi
    exit 0;;
  start)
    name=$(resolve "$2")
    if ! exists "$name"; then echo "Error: No such container: $2" >&2; exit 1; fi
    if [ -f "$S/start-fail" ]; then echo 'start failed' >&2; exit 1; fi
    if [ -f "$S/start-exits" ]; then put "$name" false running; exit 0; fi
    put "$name" true running
    if [ "$(kindof "$name")" = caddy ]; then
      if [ -f "__ROOT__/current/caddy.json" ]; then cp "__ROOT__/current/caddy.json" "$(cdir "$name")/admin"; fi
    fi
    exit 0;;
  stop)
    name=$(resolve "$2")
    if ! exists "$name"; then echo "Error: No such container: $2" >&2; exit 1; fi
    put "$name" false running
    exit 0;;
  rm)
    if [ -f "$S/rm-fail" ]; then echo 'rm failed' >&2; exit 1; fi
    shift
    while [ $# -gt 0 ]; do case "$1" in -*) shift;; *) break;; esac; done
    name=$(resolve "$1")
    if ! exists "$name"; then echo "Error: No such container: $1" >&2; exit 1; fi
    rm -rf "$(cdir "$name")"
    exit 0;;
  rename)
    name=$(resolve "$2")
    if ! exists "$name"; then echo "Error: No such container: $2" >&2; exit 1; fi
    if exists "$3"; then echo "Error: the name $3 is already in use" >&2; exit 1; fi
    mv "$(cdir "$name")" "$(cdir "$3")"
    exit 0;;
  *) exit 0;;
esac
`
	docker = strings.ReplaceAll(docker, "__SH__", testShell)
	docker = strings.ReplaceAll(docker, "__REL__", filepath.Join(base, "root"))
	docker = strings.ReplaceAll(docker, "__CFG__", filepath.Join(base, "root", "proxy/caddy/current/caddy.json"))
	docker = strings.ReplaceAll(docker, "__ROOT__", filepath.Join(base, "root", "proxy/caddy"))
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o755); err != nil {
		t.Fatal(err)
	}
	mv := "#!__SH__\nif [ \"${1:-}\" = --help ]; then printf 'mv -T\\n'; exit 0; fi\nif [ -n \"${DOCKER_STATE:-}\" ] && [ -f \"$DOCKER_STATE/fail-mv\" ]; then\n  for a in \"$@\"; do case \"$a\" in *current.tmp*) rm -f \"$DOCKER_STATE/fail-mv\"; echo 'mv refused' >&2; exit 1;; esac; done\nfi\nsrc=; dest=; force=\nwhile [ $# -gt 0 ]; do\n  case \"$1\" in\n    -fT|-T) shift;;\n    -f) force=-f; shift;;\n    *) if [ -z \"$src\" ]; then src=$1; else dest=$1; fi; shift;;\n  esac\ndone\nif [ -n \"$dest\" ]; then rm -f \"$dest\"; exec /bin/mv $force \"$src\" \"$dest\"; fi\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "mv"), []byte(strings.ReplaceAll(mv, "__SH__", testShell)), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"setsid": "#!__SH__\nexec \"$@\"\n",
		"curl":   "#!__SH__\nif [ -n \"${DOCKER_STATE:-}\" ] && [ -f \"$DOCKER_STATE/probe-code\" ]; then cat \"$DOCKER_STATE/probe-code\"; exit 0; fi\nprintf '200'\n",
		"sleep":  "#!__SH__\nif [ -n \"${DOCKER_STATE:-}\" ] && [ -f \"$DOCKER_STATE/block\" ]; then /bin/sleep \"$1\"; fi\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(strings.ReplaceAll(body, "__SH__", testShell)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// flock locks for real, as on a Server.
	if err := os.Symlink(fakeFlock, filepath.Join(bin, "flock")); err != nil {
		t.Fatal(err)
	}
	// The fake Server's sh: the scripts and the fakes run under it.
	if err := os.Symlink(testShell, filepath.Join(bin, "sh")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_STATE", state)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := release.Root
	root := filepath.Join(base, "root")
	release.Root = root
	t.Cleanup(func() { release.Root = old })
	t.Cleanup(func() { reapDetachedSwitches(root) })
	if err := os.MkdirAll(release.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	return state, &remote.Local{}
}

func reapDetachedSwitches(root string) {
	out, _ := exec.Command("pgrep", "-f", filepath.Join(root, "proxy")+"/").Output()
	self, _ := exec.Command("ps", "-o", "pgid=", "-p", strconv.Itoa(os.Getpid())).Output()
	mine := strings.TrimSpace(string(self))
	seen := map[string]bool{}
	var groups []string
	for _, pid := range strings.Fields(string(out)) {
		pgid, _ := exec.Command("ps", "-o", "pgid=", "-p", pid).Output()
		g := strings.TrimSpace(string(pgid))
		if g == "" || g == "0" || g == "1" || g == mine {
			_ = exec.Command("kill", pid).Run()
			groups = append(groups, pid)
			continue
		}
		if seen[g] {
			continue
		}
		seen[g] = true
		groups = append(groups, "-"+g)
		_ = exec.Command("kill", "--", "-"+g).Run()
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, g := range groups {
		for time.Now().Before(deadline) {
			if exec.Command("kill", "-0", "--", g).Run() != nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if exec.Command("kill", "-0", "--", g).Run() == nil {
			_ = exec.Command("kill", "-9", "--", g).Run()
			for time.Now().Before(deadline) {
				if exec.Command("kill", "-0", "--", g).Run() != nil {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
}
func putContainer(t *testing.T, state, name, kind string) {
	t.Helper()
	dir := filepath.Join(state, "c", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"running": "true", "kind": kind, "admin": "{}\n", "hash": "abc", "id": "cid-" + name} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScriptFreshBoot(t *testing.T) {
	if isolated(t) {
		return
	}
	_, host := newScriptEnv(t)
	if err := BootWith(context.Background(), host, config.ProxyConfig{Kind: "caddy"}, nil, BootOptions{Recreate: true, Timing: testTiming(), SkipNetwork: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(release.Root, "proxy/caddy/current/caddy.json")); err != nil {
		t.Fatal(err)
	}
}

func TestScriptBootRecoversOld(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName+"-old", "caddy")
	// The old Caddy serves the stored generation current names.
	rendered, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(state, "c", ContainerName+"-old", "admin"), string(rendered))
	gen := filepath.Join(release.Root, "proxy/caddy/gen/0000000001")
	writeFile(t, filepath.Join(gen, "caddy.json"), string(rendered))
	writeFile(t, filepath.Join(gen, "state.json"), "{\"yoho\":\"caddy-state\",\"generation\":1,\"settings\":{\"http_port\":80,\"https_port\":443},\"routes\":[]}\n")
	if err := os.Symlink("gen/0000000001", filepath.Join(release.Root, "proxy/caddy/current")); err != nil {
		t.Fatal(err)
	}
	if err := BootWith(context.Background(), host, config.ProxyConfig{Kind: "caddy"}, nil, BootOptions{Recreate: true, Timing: testTiming(), SkipNetwork: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(state, "c", ContainerName)); err != nil {
		t.Fatal("old container was not recovered")
	}
}

func TestScriptReloadFailureRemovesGeneration(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "caddy")
	body := []byte("{}\n")
	gen := filepath.Join(release.Root, "proxy/caddy/gen/0000000001")
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "caddy.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "state.json"), []byte("{\"yoho\":\"caddy-state\",\"generation\":1,\"settings\":{\"http_port\":80,\"https_port\":443},\"routes\":[]}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("gen/0000000001", filepath.Join(release.Root, "proxy/caddy/current")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "admin"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "reload-fail"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := commitCaddy(context.Background(), host, "", *testTiming(), func(st caddyState) (caddyState, error) {
		st.Routes = append(st.Routes, RouteSpec{Name: "web", Targets: []string{"web:80"}})
		return st, nil
	})
	if err == nil || !strings.Contains(err.Error(), "reload") {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(release.Root, "proxy/caddy/gen/0000000002")); !os.IsNotExist(err) {
		t.Fatal("failed generation was kept")
	}
	target, err := os.Readlink(filepath.Join(release.Root, "proxy/caddy/current"))
	if err != nil || !strings.Contains(target, "0000000001") {
		t.Fatalf("current %q %v", target, err)
	}
}

func TestScriptMissingCurrentRelink(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "caddy")
	gen := filepath.Join(release.Root, "proxy/caddy/gen/0000000002")
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "caddy.json"), []byte("{\n  \"a\": 1\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(gen, "state.json"), "{\"yoho\":\"caddy-state\",\"generation\":2,\"routes\":[]}\n")
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "admin"), []byte("{\"a\":1}"), 0o644); err != nil {
		t.Fatal(err)
	}
	linked, err := recoverMissingCurrent(context.Background(), host, "", []string{"caddy", "absent"})
	if err != nil || !linked {
		t.Fatal(err, linked)
	}
	target, err := os.Readlink(filepath.Join(release.Root, "proxy/caddy/current"))
	if err != nil || !strings.Contains(target, "0000000002") {
		t.Fatalf("current %q %v", target, err)
	}
}

func TestScriptListAdminError(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "caddy")
	if err := os.Remove(filepath.Join(state, "c", ContainerName, "admin")); err != nil {
		t.Fatal(err)
	}
	gen := filepath.Join(release.Root, "proxy/caddy/gen/0000000001")
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "caddy.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "state.json"), []byte("{\"generation\":1,\"routes\":[]}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("gen/0000000001", filepath.Join(release.Root, "proxy/caddy/current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(gen, "caddy.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := List(context.Background(), host); err == nil {
		t.Fatal("admin error was ignored")
	}
}

func TestScriptDeployWaitsForDrain(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "caddy")
	if err := os.WriteFile(filepath.Join(state, "ups"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	gen := filepath.Join(release.Root, "proxy/caddy/gen/0000000001")
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	stateJSON := []byte("{\"yoho\":\"caddy-state\",\"generation\":1,\"settings\":{\"http_port\":80,\"https_port\":443},\"routes\":[{\"name\":\"web\",\"targets\":[\"old:80\"],\"options\":{\"hosts\":[\"a.test\"]}}]}\n")
	if err := os.WriteFile(filepath.Join(gen, "state.json"), stateJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	rendered, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, []RouteSpec{{Name: "web", Targets: []string{"old:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "caddy.json"), rendered, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "admin"), rendered, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("gen/0000000001", filepath.Join(release.Root, "proxy/caddy/current")); err != nil {
		t.Fatal(err)
	}
	spec := RouteSpec{Name: "web", Targets: []string{"new:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}
	spec.Options.DrainTimeout = 2 * time.Second
	if err := DeployRoute(context.Background(), host, config.ProxyConfig{Kind: "caddy"}, spec); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadFile(filepath.Join(state, "ups"))
	if err != nil || strings.TrimSpace(string(left)) != "0" {
		t.Fatalf("drain did not wait: %q %v", left, err)
	}
}

func TestBootRelinksGenerationWithoutContainer(t *testing.T) {
	if isolated(t) {
		return
	}
	_, host := newScriptEnv(t)
	gen := filepath.Join(release.Root, "proxy/caddy/gen/0000000001")
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	rendered, err := Render(Settings{HTTPPort: 80, HTTPSPort: 443}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "caddy.json"), rendered, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "state.json"), []byte("{\"yoho\":\"caddy-state\",\"generation\":1,\"settings\":{\"http_port\":80,\"https_port\":443},\"routes\":[]}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := BootWith(context.Background(), host, config.ProxyConfig{Kind: "caddy"}, nil, BootOptions{Recreate: true, Timing: testTiming(), SkipNetwork: true}); err != nil {
		t.Fatal(err)
	}
}

func TestRepairStopsAtFenceBeforeLock(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "caddy")
	old := []byte("{\"a\":1}\n")
	next := []byte("{\"a\":2}\n")
	for _, item := range []struct {
		name string
		body []byte
	}{{"0000000001", old}, {"0000000002", next}} {
		dir := filepath.Join(release.Root, "proxy/caddy/gen", item.name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "caddy.json"), item.body, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{\"yoho\":\"caddy-state\",\"generation\":1,\"routes\":[]}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(release.Root, "proxy"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("gen/0000000001", filepath.Join(release.Root, "proxy/caddy/current")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "admin"), next, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(switchingPath(), []byte("id=abc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := repairCurrent(context.Background(), host, "abc", *testTiming())
	if err == nil || !errors.Is(err, ErrProxySwitching) {
		t.Fatalf("%v", err)
	}
}

func TestInterruptedCommitIsPromoted(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putContainer(t, state, ContainerName, "caddy")
	gen := filepath.Join(release.Root, "proxy/caddy/gen/0000000001")
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("{}\n")
	if err := os.WriteFile(filepath.Join(gen, "caddy.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "state.json"), []byte("{\"yoho\":\"caddy-state\",\"generation\":1,\"settings\":{\"http_port\":80,\"https_port\":443},\"routes\":[]}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("gen/0000000001", filepath.Join(release.Root, "proxy/caddy/current")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "admin"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "fail-mv"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := commitCaddy(context.Background(), host, "", *testTiming(), func(st caddyState) (caddyState, error) {
		st.Routes = append(st.Routes, RouteSpec{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}})
		return st, nil
	})
	if err == nil {
		t.Fatal("promotion should have been interrupted")
	}
	routes, lerr := List(context.Background(), host)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if len(routes) != 1 || routes[0].Service != "web" || routes[0].Target != "web:80" {
		t.Fatalf("after interrupted promotion: %+v", routes)
	}
	// List only reads: it shows the live N+1 but promotes nothing.
	cur, rerr := os.Readlink(filepath.Join(release.Root, "proxy/caddy/current"))
	if rerr != nil || !strings.Contains(cur, "0000000001") {
		t.Fatalf("List changed current: %q %v", cur, rerr)
	}
	if err := RepairCurrent(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	cur, rerr = os.Readlink(filepath.Join(release.Root, "proxy/caddy/current"))
	if rerr != nil || !strings.Contains(cur, "0000000002") {
		t.Fatalf("current %q %v", cur, rerr)
	}
}

func TestSwitchFinished(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	live := []RouteSpec{{Name: "web", Targets: []string{"web:80"}, Options: spec.Options{Hosts: []string{"a.test"}}}}
	putRunningCaddy(t, state, live)
	match := []RouteSpec{{Name: "web", Options: spec.Options{Hosts: []string{"a.test"}}}}
	ok, err := SwitchFinished(context.Background(), host, KindCaddy, match)
	if err != nil || !ok {
		t.Fatalf("finished: ok=%v err=%v", ok, err)
	}
	if err := os.WriteFile(switchingPath(), []byte("id=abc\nkind=caddy\nlive=kamal-proxy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok, err = SwitchFinished(context.Background(), host, KindCaddy, match)
	if err != nil || ok {
		t.Fatalf("fence: ok=%v err=%v", ok, err)
	}
	if err := os.Remove(switchingPath()); err != nil {
		t.Fatal(err)
	}
	ok, err = SwitchFinished(context.Background(), host, KindCaddy, []RouteSpec{{Name: "web", Options: spec.Options{Hosts: []string{"other.test"}}}})
	if err != nil || ok {
		t.Fatalf("mismatch: ok=%v err=%v", ok, err)
	}
	ok, err = SwitchFinished(context.Background(), host, KindCaddy, nil)
	if err != nil || ok {
		t.Fatalf("missing expected: ok=%v err=%v", ok, err)
	}
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "running"), []byte("false"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok, err = SwitchFinished(context.Background(), host, KindCaddy, match)
	if err != nil || ok {
		t.Fatalf("stopped: ok=%v err=%v", ok, err)
	}
}

func putRunningCaddy(t *testing.T, state string, routes []RouteSpec) {
	t.Helper()
	putContainer(t, state, ContainerName, "caddy")
	settings := Settings{HTTPPort: 80, HTTPSPort: 443}
	body, err := Render(settings, routes)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(release.Root, "proxy/caddy")
	gen := filepath.Join(root, "gen/0000000001")
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	stateBody, err := json.Marshal(caddyState{Generation: 1, Settings: settings, Routes: routes})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "caddy.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, "state.json"), append(stateBody, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("gen/0000000001", filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "c", ContainerName, "admin"), body, 0o644); err != nil {
		t.Fatal(err)
	}
}
