package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// deployBeforeKeep is the script Server with a deploy that runs right
// before the boot's keep script: after every read the boot decided from,
// before the keep takes the lock.
type deployBeforeKeep struct {
	*remote.Local
	fire  func()
	fired bool
}

func (h *deployBeforeKeep) Output(ctx context.Context, c remote.Cmd) (string, error) {
	if !h.fired && strings.Contains(c.Script, "yoho-proxy changed since it was read") {
		h.fired = true
		h.fire()
	}
	return h.Local.Output(ctx, c)
}

// TestSameSettingsBootEndsServingCurrent: a same-settings boot of a running
// Caddy, and a deploy that reloads generation 2 and dies before it moves
// current, between the boot's repair and its keep. The boot must not report
// success with current one generation behind live: its locked section opens
// with the snapshot CAS (a conflict here), repairs again, and ends with the
// admin API serving current's marker.
func TestSameSettingsBootEndsServingCurrent(t *testing.T) {
	if isolated(t) {
		return
	}
	state, local := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{webSpec})
	setContainerID(t, state, ContainerName, "cid")
	cfg := config.ProxyConfig{Kind: "caddy"}
	writeFile(t, filepath.Join(state, "c", ContainerName, "hash"), configHash(caddyRunArgs(cfg)))
	writeFile(t, filepath.Join(state, "c", ContainerName, "nets"), "yoho\n")
	h := &deployBeforeKeep{Local: local, fire: func() { writeNextGen(t, state, []RouteSpec{apiSpec, webSpec}) }}
	if err := BootWith(context.Background(), h, cfg, io.Discard, BootOptions{Recreate: true, Timing: testTiming(), SkipNetwork: true}); err != nil {
		t.Fatal(switchDebug(err))
	}
	if !h.fired {
		t.Fatal("the boot never reached its keep script")
	}
	if got := currentGen(t); got != "0000000002" {
		t.Fatalf("the boot succeeded with current %s behind the live generation 0000000002", got)
	}
	live := readFile(t, filepath.Join(state, "c", ContainerName, "admin"))
	if !sameCanonical([]byte(live), []byte(readFile(t, filepath.Join(release.Root, "proxy/caddy/current/caddy.json")))) {
		t.Fatal("Caddy does not serve current")
	}
}

// TestImageRecreateRollsAPendingGenerationForward: an image-only recreate.
// During the pre-proxy-reboot Hook a deploy stages generation 2 (proved by
// gen/.pending), reloads it, dies before it moves current, and the Caddy
// container then stops. A stopped container proves nothing: the boot must
// not start the replacement from generation 1.
func TestImageRecreateRollsAPendingGenerationForward(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{webSpec})
	hook := func(_ context.Context, name string) error {
		if name != "pre-proxy-reboot" {
			return nil
		}
		writeNextGen(t, state, []RouteSpec{apiSpec, webSpec})
		body := readFile(t, filepath.Join(release.Root, "proxy/caddy/gen/0000000002/caddy.json"))
		sum := sha256.Sum256([]byte(body))
		writeFile(t, filepath.Join(release.Root, "proxy/caddy/gen/.pending"), "2\n"+hex.EncodeToString(sum[:])+"\n")
		writeFile(t, filepath.Join(release.Root, "proxy/caddy/gen/.next"), "3\n")
		writeFile(t, filepath.Join(state, "c", ContainerName, "running"), "false")
		return nil
	}
	if err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming(), OnReboot: hook}); err != nil {
		t.Fatal(switchDebug(err))
	}
	assertBooted(t, state, []string{"api", "web"})
}

// TestKeepInstallsSettingsInTheLock: the container configuration matches
// but current's settings do not (443 stored, 8443 wanted). The keep script
// installs the settings generation, numbered from the CAS-checked snapshot,
// and ends serving it; a stopped Caddy is started first and then checked.
func TestKeepInstallsSettingsInTheLock(t *testing.T) {
	for _, running := range []bool{true, false} {
		t.Run(map[bool]string{true: "running", false: "stopped"}[running], func(t *testing.T) {
			if isolated(t) {
				return
			}
			state, host := newScriptEnv(t)
			putRunningCaddy(t, state, []RouteSpec{webSpec})
			setContainerID(t, state, ContainerName, "cid")
			writeFile(t, filepath.Join(state, "c", ContainerName, "hash"), configHash(caddyRunArgs(bootCfg())))
			writeFile(t, filepath.Join(state, "c", ContainerName, "nets"), "yoho\n")
			writeFile(t, filepath.Join(release.Root, "proxy/caddy/gen/.next"), "5\n")
			if !running {
				writeFile(t, filepath.Join(state, "c", ContainerName, "running"), "false")
			}
			if err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming(), SkipNetwork: true}); err != nil {
				t.Fatal(switchDebug(err))
			}
			if got := currentGen(t); got != "0000000005" {
				t.Fatalf("current is %s, want the high-water 0000000005", got)
			}
			st, err := decodeState([]byte(readFile(t, filepath.Join(release.Root, "proxy/caddy/current/state.json"))))
			if err != nil || st.Generation != 5 {
				t.Fatalf("state %+v %v", st, err)
			}
			if containerField(t, state, ContainerName, "id") != "cid" {
				t.Fatal("the matching container was recreated")
			}
			assertBooted(t, state, []string{"web"})
			live := readFile(t, filepath.Join(state, "c", ContainerName, "admin"))
			if !sameCanonical([]byte(live), []byte(readFile(t, filepath.Join(release.Root, "proxy/caddy/current/caddy.json")))) {
				t.Fatal("Caddy does not serve current")
			}
		})
	}
}
