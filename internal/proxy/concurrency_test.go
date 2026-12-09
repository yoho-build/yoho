package proxy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/yoho-build/yoho/internal/proxy/spec"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// TestReaderNeverSeesAMixedSnapshot runs readers against a writer that loops
// a commit and a rollback (relink to the previous generation, reload it,
// delete the rolled-back one). Every read holds the shared lock, so it must
// see one whole generation: its state.json renders to its caddy.json, the
// live config is that caddy.json, and the classifier says Ok. The writer
// also proves numbers are never reused: each commit gets a fresh one.
func TestReaderNeverSeesAMixedSnapshot(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{webSpec})
	setContainerID(t, state, ContainerName, "cid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := filepath.Join(release.Root, "proxy/caddy")

	const rounds = 6
	var wg sync.WaitGroup
	writerErr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		seen := map[string]bool{"0000000001": true}
		for i := 0; i < rounds; i++ {
			name := "r" + strconv.Itoa(i)
			err := commitCaddy(ctx, host, "", *testTiming(), func(st caddyState) (caddyState, error) {
				st.Routes = append(st.Routes, RouteSpec{Name: name, Targets: []string{name + ":80"}, Options: spec.Options{Hosts: []string{name + ".test"}}})
				return st, nil
			})
			if err != nil {
				writerErr <- fmt.Errorf("commit %d: %w", i, err)
				return
			}
			cur := currentGen(t)
			if seen[cur] {
				writerErr <- fmt.Errorf("commit %d reused generation %s", i, cur)
				return
			}
			seen[cur] = true
			n, _ := strconv.Atoi(cur)
			prev := genName(n - 1)
			for !fileExists(filepath.Join(root, "gen", prev)) {
				n--
				prev = genName(n - 1)
			}
			rollback := "set -eu\n" + proxyLockScript(release.Root+"/proxy") +
				"root=" + remote.Quote(root) + "\n" +
				"ln -sfn " + remote.Quote("gen/"+prev) + " \"$root/current.tmp\"\n" +
				atomicSymlink("$root") +
				"docker exec " + ContainerName + " caddy reload --config " + remote.Quote("/etc/yoho-proxy/gen/"+prev+"/caddy.json") + "\n" +
				"rm -rf " + remote.Quote(filepath.Join(root, "gen", cur)) + "\n"
			if err := host.Run(ctx, remote.Cmd{Script: rollback}); err != nil {
				writerErr <- fmt.Errorf("rollback %d: %w", i, err)
				return
			}
		}
	}()

	var mu sync.Mutex
	var reads int
	readerErr := make(chan error, 2)
	for r := 0; r < 2; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				snap, err := readSnapshot(ctx, host)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					readerErr <- fmt.Errorf("read: %w", err)
					return
				}
				if err := wholeGeneration(snap); err != nil {
					readerErr <- err
					return
				}
				mu.Lock()
				reads++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	close(writerErr)
	close(readerErr)
	for err := range writerErr {
		t.Fatal(err)
	}
	for err := range readerErr {
		t.Fatal(err)
	}
	if reads == 0 {
		t.Fatal("no read completed")
	}
}

// wholeGeneration checks one snapshot is a single generation, served.
func wholeGeneration(snap snapshot) error {
	want, err := Render(snap.State.Settings, snap.State.Routes)
	if err != nil {
		return fmt.Errorf("render gen %d: %w", snap.Gen, err)
	}
	if !sameCanonical(want, snap.Caddy) {
		return fmt.Errorf("mixed snapshot: gen %d state.json does not render to its caddy.json", snap.Gen)
	}
	if c := classifyCurrent(snap); c.Action != reconcileOk {
		return fmt.Errorf("mid-write snapshot at gen %d: %v (%s)", snap.Gen, c.Action, c.Reason)
	}
	if !sameCanonical(snap.Live, snap.Caddy) {
		return fmt.Errorf("gen %d is not the live config", snap.Gen)
	}
	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
