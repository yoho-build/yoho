package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// A boot either keeps a Proxy whose configuration matches (keep) or creates
// or recreates it as one journaled boot operation (launch). Both kinds share
// this: the fence, the lock, readiness and the scoped networks are checked
// the same way for kamal-proxy and Caddy.

// errBootRetry asks a boot to look again: the live Proxy or the current
// generation changed between Go's read and the locked check.
var errBootRetry = errors.New("the Proxy changed during boot")

// bootRun carries what one BootWith already did across retries: the image is
// pulled and the pre-proxy-reboot Hook runs at most once.
type bootRun struct {
	kind   Kind
	out    io.Writer
	opts   BootOptions
	timing OpTiming
	pulled bool
	hooked bool
}

func newBootRun(kind Kind, out io.Writer, opts BootOptions) *bootRun {
	if out == nil {
		out = io.Discard
	}
	return &bootRun{kind: kind, out: out, opts: opts, timing: timingOr(opts.Timing)}
}

// loop runs once until it stops asking to look again.
func (r *bootRun) loop(ctx context.Context, once func(context.Context) error) error {
	var last error
	for attempt := range caddyRetries {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(proxyRetryWait(attempt)):
			}
		}
		err := once(ctx)
		if !errors.Is(err, errBootRetry) {
			return err
		}
		last = err
	}
	return fmt.Errorf("%w: %v", ErrProxyBusy, last)
}

// kindLabelValue is the yoho.proxy.kind label a Proxy of kind carries.
func kindLabelValue(kind Kind) string {
	if kind == KindKamal {
		return ""
	}
	return string(kind)
}

func otherKind(kind Kind) Kind {
	if kind == KindCaddy {
		return KindKamal
	}
	return KindCaddy
}

// keepLocked is what a kind adds to the keep script, all under the same
// exclusive lock: Cleanup runs before a conflict exit, Body after the
// container check ($r says whether it runs), Ready is the readiness
// condition after a start, and Verify the final check.
type keepLocked struct {
	Cleanup string
	Body    string
	Ready   string
	Verify  string
}

// keepScript is the locked part of keep: the container must still be the
// one Go read (ID, configuration and kind), or Go looks again.
func (r *bootRun) keepScript(live liveProxy, want string, k keepLocked) string {
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString(proxyLockScript(release.Root + "/proxy"))
	b.WriteString(containerQuery("c", ContainerName))
	b.WriteString("cid=" + queryField("c", qID) + "\n")
	b.WriteString("cfg=" + queryField("c", qConfig) + "\n")
	b.WriteString("ck=" + queryField("c", qKind) + "\n")
	b.WriteString("if [ \"$cid\" != " + remote.Quote(live.ID) + " ] || [ \"$cfg\" != " + remote.Quote(want) + " ] || [ \"$ck\" != " + remote.Quote(kindLabelValue(r.kind)) + " ]; then\n")
	b.WriteString("  " + k.Cleanup + "echo 'yoho-proxy changed since it was read' >&2\n")
	b.WriteString("  exit " + strconv.Itoa(exitConflict) + "\n")
	b.WriteString("fi\n")
	b.WriteString(queryRunning("c", "r"))
	b.WriteString(k.Body)
	b.WriteString("if [ \"$r\" != true ]; then\n")
	b.WriteString("  docker start \"$cid\" >/dev/null\n")
	b.WriteString("  printf 'started\\n'\n")
	b.WriteString("fi\n")
	b.WriteString(r.timing.waitReady(k.Ready, "the Proxy"))
	b.WriteString(k.Verify)
	if !r.opts.SkipNetwork {
		b.WriteString("plan=$(mktemp)\n")
		b.WriteString(networkPlanScript("\"$plan\"", false))
		b.WriteString(attachAndVerifyScript(ContainerName, "\"$plan\""))
		b.WriteString("rm -f \"$plan\"\n")
	}
	return b.String()
}

// keep leaves a matching Proxy in place. Under the lock and the fence it
// checks the container is still the one Go read, starts it when stopped,
// waits until it answers and joins the scoped networks it is missing.
func (r *bootRun) keep(ctx context.Context, host remote.Host, live liveProxy, want string, k keepLocked) error {
	if !live.Running {
		fmt.Fprintf(r.out, "[%s] starting proxy %s\n", host.Name(), ContainerName)
	}
	_, err := host.Output(ctx, remote.Cmd{Script: r.keepScript(live, want, k)})
	if err != nil {
		if code, _, ok := exitCode(err); ok && code == exitConflict {
			return errBootRetry
		}
		if mapped := mapProxyExit(host.Name(), err); errors.Is(mapped, ErrProxySwitching) {
			return mapped
		}
		return fmt.Errorf("proxy on %s: %w", host.Name(), err)
	}
	return nil
}

// bootPlan is one boot operation, ready to upload.
type bootPlan struct {
	id    string
	dir   string
	image string
	files map[string][]byte
}

// newBootOp allocates a boot operation id and its directory.
func newBootOp() (id, dir string, err error) {
	hex, err := randHex(6)
	if err != nil {
		return "", "", err
	}
	id = "boot-" + hex
	dir, err = opDirFor(id)
	return id, dir, err
}

// launch runs a planned boot operation and waits for it. Only this caller
// removes the operation directory, and only once the operation is finished
// (opFinished); anything else keeps it with its recover.sh.
func (r *bootRun) launch(ctx context.Context, host remote.Host, p bootPlan, exists bool) error {
	if err := requireOpTools(ctx, host); err != nil {
		return err
	}
	if err := uploadOp(ctx, host, p.dir, p.files); err != nil {
		return errors.Join(err, removeOwnOp(ctx, host, p.id, p.dir))
	}
	if !r.pulled {
		if err := Pull(ctx, host, p.image); err != nil {
			return errors.Join(err, removeOwnOp(ctx, host, p.id, p.dir))
		}
		r.pulled = true
	}
	if exists && r.opts.OnReboot != nil && !r.hooked {
		if err := r.opts.OnReboot(ctx, "pre-proxy-reboot"); err != nil {
			return errors.Join(err, removeOwnOp(ctx, host, p.id, p.dir))
		}
		r.hooked = true
	}
	if exists {
		fmt.Fprintf(r.out, "[%s] warning: proxy configuration changed, recreating %s (brief proxy downtime)\n", host.Name(), ContainerName)
	} else {
		fmt.Fprintf(r.out, "[%s] booting proxy %s (%s)\n", host.Name(), ContainerName, p.image)
	}
	if err := launchOp(ctx, host, p.dir); err != nil {
		return err
	}
	st, err := pollOp(ctx, host, p.dir, io.Discard, r.timing.BootDeadline, r.timing.Poll)
	if err != nil {
		return err
	}
	if err := opFinished(ctx, host, p.id, st); err != nil {
		return fmt.Errorf("boot proxy on %s is not finished: %w; journal %s, log %s; run `yoho proxy switch --resume` (or --abort)", host.Name(), err, p.dir+"/journal", p.dir+"/log")
	}
	switch st.Result {
	case resultDone:
		if err := removeOwnOp(ctx, host, p.id, p.dir); err != nil {
			return err
		}
		if exists && r.opts.OnReboot != nil {
			return r.opts.OnReboot(ctx, "post-proxy-reboot")
		}
		return nil
	case resultRefused:
		switch {
		case st.note("conflict"):
			if err := removeOwnOp(ctx, host, p.id, p.dir); err != nil {
				return err
			}
			return errBootRetry
		case st.note("fence-held"):
			return fmt.Errorf("%w: a Proxy operation is running on %s; retry after it ends, or run `yoho proxy switch --abort` if it crashed", ErrProxySwitching, host.Name())
		case st.note("drift"):
			return &ProxyKindDriftError{Server: host.Name(), Live: otherKind(r.kind), Want: r.kind}
		case st.note("live-unknown"):
			return fmt.Errorf("boot proxy on %s refused: it cannot tell which Caddy generation %s serves (its admin API does not answer, or current has no valid config), and a generation newer than current exists that may be live; nothing was changed. Retry once `docker exec %s curl -fsS localhost:2019/config/` answers, or, if no deploy is running and that newer generation is not live, remove it from %s/gen/; log %s", host.Name(), ContainerName, ContainerName, caddyRoot(), p.dir+"/log")
		}
		return fmt.Errorf("boot proxy on %s was refused; journal %s, log %s", host.Name(), p.dir+"/journal", p.dir+"/log")
	}
	// rolled_back: finished, the directory stays for the journal it names.
	return fmt.Errorf("boot proxy on %s failed at %s and was rolled back; the previous Proxy is serving; journal %s, log %s", host.Name(), st.Progress, p.dir+"/journal", p.dir+"/log")
}

// requireOpTools checks the Server has what a journaled operation needs.
func requireOpTools(ctx context.Context, host remote.Host) error {
	out, err := host.Output(ctx, remote.Cmd{Script: "set -eu\ncommand -v flock >/dev/null || { echo 'flock is required'; exit 1; }\ncommand -v setsid >/dev/null || { echo 'setsid is required'; exit 1; }\nprintf 'ok\\n'\n"})
	if err != nil {
		return fmt.Errorf("proxy operations on %s need flock and setsid: %w", host.Name(), err)
	}
	if !strings.Contains(out, "ok") {
		return fmt.Errorf("proxy operations on %s need flock and setsid", host.Name())
	}
	return nil
}

// removeOwnOp removes operation id's directory for its owner. Under the lock
// it refuses while the fence names id: an unfinished operation keeps its
// directory and recover.sh.
func removeOwnOp(ctx context.Context, host remote.Host, id, dir string) error {
	inner := "set -eu\n" +
		"fence=" + remote.Quote(switchingPath()) + "\n" +
		"fid=\n" +
		"if [ -f \"$fence\" ]; then fid=$(awk -F= '$1 == \"id\" { print $2; exit }' \"$fence\"); fi\n" +
		"if [ \"$fid\" = " + remote.Quote(id) + " ]; then echo 'the operation still holds the fence; its directory stays' >&2; exit 1; fi\n" +
		"rm -rf " + remote.Quote(dir) + "\n"
	script := "set -eu\nmkdir -p " + remote.Quote(release.Root+"/proxy") + "\nflock " + remote.Quote(proxyLockFile()) + " sh -c " + remote.Quote(inner) + "\n"
	if err := host.Run(ctx, remote.Cmd{Script: script}); err != nil {
		return fmt.Errorf("remove %s: %w", dir, err)
	}
	return nil
}

// restoreOrphaned renames a lone yoho-proxy-old of kind back. Journaled
// operations leave a fence instead; this repairs older interrupted swaps.
func restoreOrphaned(ctx context.Context, host remote.Host, kind Kind) (bool, error) {
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString(proxyLockScript(release.Root + "/proxy"))
	writeGuard(&b, guard{Allow: []string{string(kind), "absent"}})
	b.WriteString(containerQuery("c", ContainerName))
	b.WriteString(containerQuery("o", ContainerName+"-old"))
	b.WriteString("if [ -n \"$c\" ] || [ -z \"$o\" ]; then exit 0; fi\n")
	b.WriteString("oid=" + queryField("o", qID) + "\n")
	b.WriteString("k=" + queryField("o", qKind) + "\n")
	b.WriteString("if [ \"$k\" != " + remote.Quote(kindLabelValue(kind)) + " ]; then echo \"proxy kind drift: live=${k:-kamal-proxy} want=" + string(kind) + "\" >&2; exit " + strconv.Itoa(exitDrift) + "; fi\n")
	b.WriteString("docker rename \"$oid\" " + ContainerName + "\n")
	b.WriteString("docker start \"$oid\" >/dev/null\n")
	b.WriteString("printf 'restored\\n'\n")
	out, err := host.Output(ctx, remote.Cmd{Script: b.String()})
	if err != nil {
		mapped := mapProxyExit(host.Name(), err)
		if errors.Is(mapped, ErrProxySwitching) || errors.Is(mapped, ErrProxyKindChanged) {
			return false, mapped
		}
		return false, mapBootErr(host.Name(), kind, err)
	}
	return strings.Contains(out, "restored"), nil
}

// clearOldStep removes a leftover yoho-proxy-old; the check step proved its
// kind.
func clearOldStep() opStep {
	return opStep{Name: "clear_old", Run: "o=$(q_cid " + ContainerName + "-old)\nif [ -n \"$o\" ]; then docker rm -f \"$o\" >/dev/null; fi\n"}
}

// settleBootFence recovers a boot operation that crashed. It never removes
// the operation's directory: only its owner does. A switch fence is refused:
// only the switch commands recover a switch.
func settleBootFence(ctx context.Context, host remote.Host, out io.Writer) error {
	id, err := fenceSwitchID(ctx, host)
	if err != nil {
		return err
	}
	if id == "" {
		return nil
	}
	if !strings.HasPrefix(id, "boot-") {
		return fmt.Errorf("%w: a Proxy switch is running on %s; retry after it ends, or run `yoho proxy switch --abort` if it crashed", ErrProxySwitching, host.Name())
	}
	dir, err := opDirFor(id)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "[%s] settling an interrupted Proxy boot (%s)\n", host.Name(), id)
	if err := settleOp(ctx, host, id, dir, "resume"); err != nil {
		return fmt.Errorf("%w; journal %s; fix the reported problem, then run `yoho proxy switch --abort`", err, dir+"/journal")
	}
	now, err := fenceSwitchID(ctx, host)
	if err != nil {
		return err
	}
	if now == id {
		return fmt.Errorf("%w: the interrupted Proxy boot on %s could not be settled; journal %s", ErrProxySwitching, host.Name(), dir+"/journal")
	}
	return nil
}

// bootKamal makes yoho-proxy a running kamal-proxy matching cfg. Routes live
// in the state volume, which the old and the new container share.
func bootKamal(ctx context.Context, host remote.Host, cfg config.ProxyConfig, out io.Writer, opts BootOptions) error {
	r := newBootRun(KindKamal, out, opts)
	if err := settleBootFence(ctx, host, r.out); err != nil {
		return err
	}
	if !opts.SkipNetwork {
		if err := EnsureNetwork(ctx, host); err != nil {
			return err
		}
	}
	return r.loop(ctx, func(ctx context.Context) error { return r.kamalOnce(ctx, host, cfg) })
}

func (r *bootRun) kamalOnce(ctx context.Context, host remote.Host, cfg config.ProxyConfig) error {
	live, err := readLiveProxy(ctx, host)
	if err != nil {
		return err
	}
	if live.Exists && live.Kind != KindKamal {
		return &ProxyKindDriftError{Server: host.Name(), Live: live.Kind, Want: KindKamal}
	}
	// The run arguments come first: a failed read changes nothing.
	args, err := desiredRunArgs(ctx, host, cfg, live.Label)
	if err != nil {
		return err
	}
	want := configHash(args)
	image := Image(cfg)
	if live.Exists && proxyUnhealthy(live.Status) && !r.opts.Recreate {
		return fmt.Errorf("proxy container %s is %s; run `yoho proxy boot` to recreate it", ContainerName, live.Status)
	}
	if live.Exists && !r.opts.Recreate {
		if live.Label == want && !proxyUnhealthy(live.Status) {
			if !live.FromFallback && live.ID != "" {
				if err := r.keep(ctx, host, live, want, keepLocked{Ready: kamalReadyCond(ContainerName)}); err != nil {
					return err
				}
			} else if !live.Running {
				fmt.Fprintf(r.out, "[%s] starting proxy %s\n", host.Name(), ContainerName)
				if err := host.Run(ctx, remote.Cmd{Script: lockedStartScript(cfg, true, false, "")}); err != nil {
					return fmt.Errorf("start proxy: %w", err)
				}
			}
			if adv := SecurityAdvisory(live.Image); adv != "" {
				fmt.Fprintf(r.out, "[%s] warning: proxy %s runs %s (SECURITY: %s; update proxy.image and run `yoho proxy upgrade`)\n", host.Name(), ContainerName, VersionLabel(live.Image), adv)
			}
			return nil
		}
		if err := portExposureError(host.Name(), cfg, live.PubPorts, live.HasPorts, live.Running); err != nil {
			return err
		}
		drift := driftNotice(live.Image, image, cfg)
		if !live.Running {
			fmt.Fprintf(r.out, "[%s] starting proxy %s (%s)\n", host.Name(), ContainerName, drift)
			if err := host.Run(ctx, remote.Cmd{Script: lockedStartScript(cfg, true, false, "")}); err != nil {
				return fmt.Errorf("start proxy: %w", err)
			}
			return nil
		}
		fmt.Fprintf(r.out, "[%s] keeping proxy %s: %s\n", host.Name(), ContainerName, drift)
		return nil
	}
	if !live.Exists && !r.opts.Recreate {
		return r.kamalCreateNoRecreate(ctx, host, cfg, args, want, image)
	}
	if !live.Exists || live.FromFallback {
		restored, err := restoreOrphaned(ctx, host, KindKamal)
		if err != nil {
			return err
		}
		if restored {
			return errBootRetry
		}
	}
	if live.Exists && !proxyUnhealthy(live.Status) && live.Label == want {
		if err := r.keep(ctx, host, live, want, keepLocked{Ready: kamalReadyCond(ContainerName)}); err != nil {
			return err
		}
		if adv := SecurityAdvisory(live.Image); adv != "" {
			fmt.Fprintf(r.out, "[%s] warning: proxy %s runs %s (SECURITY: %s; update proxy.image and run `yoho proxy upgrade`)\n", host.Name(), ContainerName, VersionLabel(live.Image), adv)
		}
		return nil
	}
	if live.Exists && r.opts.ExpectedImage != "" && live.Image != r.opts.ExpectedImage {
		return fmt.Errorf("%s runs %s, changed since approved %s; rerun to revalidate", host.Name(), VersionLabel(live.Image), VersionLabel(r.opts.ExpectedImage))
	}
	if live.Exists && !r.opts.AllowDowngrade && live.Image != "" && CompareImages(live.Image, image) > 0 {
		return fmt.Errorf("%s runs %s, newer than the configured %s; run `yoho upgrade` to update Yoho CLI, or pass --force to downgrade (older versions may not read the newer state file)", host.Name(), VersionLabel(live.Image), VersionLabel(image))
	}
	if adv := SecurityAdvisory(image); adv != "" {
		fmt.Fprintf(r.out, "[%s] warning: proxy %s image %s (SECURITY: %s)\n", host.Name(), ContainerName, VersionLabel(image), adv)
	}
	p, err := r.kamalPlan(live, args, want, image)
	if err != nil {
		return err
	}
	return r.launch(ctx, host, p, live.Exists)
}

// kamalCreateNoRecreate boots a missing kamal-proxy during a non-Recreate
// deploy/apply/rollback. Under the Server-wide lock, if another deploy created
// or recovered yoho-proxy in the meantime, it verifies kind and port bindings
// and keeps/starts it instead of replacing it (ADR 0024).
func (r *bootRun) kamalCreateNoRecreate(ctx context.Context, host remote.Host, cfg config.ProxyConfig, args []string, want, image string) error {
	if err := Pull(ctx, host, image); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "[%s] booting proxy %s (%s)\n", host.Name(), ContainerName, image)
	if adv := SecurityAdvisory(image); adv != "" {
		fmt.Fprintf(r.out, "[%s] warning: proxy %s image %s (SECURITY: %s)\n", host.Name(), ContainerName, VersionLabel(image), adv)
	}
	run := "docker run -d --pull=never --label " + remote.Quote(configLabel+"="+want) + " " + remote.QuoteArgs(args...) + " >/dev/null"
	old := ContainerName + "-old"
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString(proxyLockScript(release.Root + "/proxy"))
	b.WriteString("if ! docker container inspect " + ContainerName + " >/dev/null 2>&1 && docker container inspect " + old + " >/dev/null 2>&1; then\n")
	b.WriteString("  ok=$(docker container inspect -f '{{with index .Config.Labels \"" + kindLabel + "\"}}{{.}}{{end}}' " + old + " 2>/dev/null || true)\n")
	b.WriteString("  if [ -n \"$ok\" ]; then echo \"proxy kind drift: live=$ok want=kamal-proxy\" >&2; exit " + strconv.Itoa(exitDrift) + "; fi\n")
	b.WriteString("  docker rename " + old + " " + ContainerName + "\n")
	b.WriteString("fi\n")
	b.WriteString("if docker container inspect " + ContainerName + " >/dev/null 2>&1; then\n")
	b.WriteString("  ck=$(docker container inspect -f '{{with index .Config.Labels \"" + kindLabel + "\"}}{{.}}{{end}}' " + ContainerName + " 2>/dev/null || true)\n")
	b.WriteString("  if [ -n \"$ck\" ]; then echo \"proxy kind drift: live=$ck want=kamal-proxy\" >&2; exit " + strconv.Itoa(exitDrift) + "; fi\n")
	b.WriteString(disabledPortsGuardSh(cfg))
	b.WriteString("  cur_lbl=$(docker container inspect -f '{{with index .Config.Labels \"" + configLabel + "\"}}{{.}}{{end}}' " + ContainerName + " 2>/dev/null || true)\n")
	b.WriteString("  cur_img=$(docker container inspect -f '{{.Config.Image}}' " + ContainerName + " 2>/dev/null || true)\n")
	b.WriteString("  st=$(docker container inspect -f '{{.State.Status}}' " + ContainerName + ")\n")
	b.WriteString("  case \"$st\" in\n")
	b.WriteString("    running) ;;\n")
	b.WriteString("    exited|created) docker start " + ContainerName + " >/dev/null ;;\n")
	b.WriteString("    *) echo \"proxy container " + ContainerName + " is $st; run yoho proxy boot to recreate it\" >&2; exit 1 ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("  printf 'RETAINED|%s|%s\\n' \"$cur_lbl\" \"$cur_img\"\n")
	b.WriteString("  exit 0\n")
	b.WriteString("else\n")
	b.WriteString("  " + run + "\n")
	b.WriteString("fi\n")
	if !r.opts.SkipNetwork {
		b.WriteString("plan=$(mktemp)\n")
		b.WriteString(networkPlanScript("\"$plan\"", false))
		b.WriteString(attachAndVerifyScript(ContainerName, "\"$plan\""))
		b.WriteString("rm -f \"$plan\"\n")
	}
	var scriptOut bytes.Buffer
	if err := host.Run(ctx, remote.Cmd{Script: b.String(), Stdout: &scriptOut}); err != nil {
		mapped := mapProxyExit(host.Name(), err)
		if errors.Is(mapped, ErrProxySwitching) {
			return mapped
		}
		return mapBootErr(host.Name(), KindKamal, err)
	}
	for _, line := range strings.Split(scriptOut.String(), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "RETAINED|"); ok {
			curLbl, curImg, _ := strings.Cut(rest, "|")
			if curLbl != want {
				fmt.Fprintf(r.out, "[%s] keeping proxy %s: %s\n", host.Name(), ContainerName, driftNotice(curImg, image, cfg))
			} else if adv := SecurityAdvisory(curImg); adv != "" {
				fmt.Fprintf(r.out, "[%s] warning: proxy %s runs %s (SECURITY: %s; update proxy.image and run `yoho proxy upgrade`)\n", host.Name(), ContainerName, VersionLabel(curImg), adv)
			}
			break
		}
	}
	return nil
}

// kamalPlan builds the boot operation that creates or recreates kamal-proxy.
func (r *bootRun) kamalPlan(live liveProxy, args []string, want, image string) (bootPlan, error) {
	id, dir, err := newBootOp()
	if err != nil {
		return bootPlan{}, err
	}
	wantCurImg := ""
	if live.Exists && (!r.opts.AllowDowngrade || r.opts.ExpectedImage != "") {
		wantCurImg = live.Image
		if r.opts.ExpectedImage != "" {
			wantCurImg = r.opts.ExpectedImage
		}
	}
	op := journalOp{ID: id, Dir: dir, Kind: KindKamal, Live: KindKamal, Op: "boot",
		OldReady: kamalReadyCond(ContainerName), NewReady: kamalReadyCond(ContainerName), Timing: r.timing}
	steps := []opStep{op.fenceStep(), kamalBootCheckStep(live, image, wantCurImg)}
	if live.Exists {
		steps = append(steps, clearOldStep(), stopOldStep(), renameOldStep())
	}
	run := "docker run -d --pull=never --label " + remote.Quote(configLabel+"="+want) + " --label " + remote.Quote("yoho.proxy.switch="+id) + " " + remote.QuoteArgs(args...)
	steps = append(steps,
		runNewStep(run),
		networksStep("networks", ContainerName, r.opts.SkipNetwork),
		opStep{Name: "ready", Run: r.timing.waitReady(kamalReadyCond(ContainerName), "the new kamal-proxy")},
		opStep{Name: "verify", Run: replacementRunning()},
	)
	if live.Exists {
		steps = append(steps, finalizeStep())
	}
	op.Steps = steps
	return bootPlan{id: id, dir: dir, image: image, files: op.files()}, nil
}

// kamalBootCheckStep rechecks under the lock the container the boot was
// computed from. A change is a conflict: Go looks again.
func kamalBootCheckStep(live liveProxy, image, wantCurImg string) opStep {
	var b strings.Builder
	b.WriteString("conflict() { j 'note=conflict'; echo \"kamal-proxy boot: $1\" >&2; exit 1; }\n")
	b.WriteString("drift() { j 'note=drift'; echo \"proxy kind drift: live=$1 want=kamal-proxy\" >&2; exit 1; }\n")
	b.WriteString("c=$(q_cid " + ContainerName + ")\n")
	b.WriteString("o=$(q_cid " + ContainerName + "-old)\n")
	if live.Exists {
		b.WriteString("if [ \"$c\" != " + remote.Quote(live.ID) + " ]; then conflict 'yoho-proxy changed'; fi\n")
		b.WriteString("k=$(q_label \"$c\" " + kindLabel + ")\n")
		b.WriteString("if [ -n \"$k\" ]; then drift \"$k\"; fi\n")
		b.WriteString("l=$(q_label \"$c\" " + configLabel + ")\n")
		b.WriteString("if [ \"$l\" != " + remote.Quote(live.Label) + " ]; then conflict 'yoho-proxy was recreated'; fi\n")
		if wantCurImg != "" {
			b.WriteString("cur_img=$(docker container inspect -f '{{.Config.Image}}' " + ContainerName + ")\n")
			b.WriteString("if [ \"$cur_img\" != " + remote.Quote(wantCurImg) + " ]; then conflict \"proxy image changed while waiting for lock ($cur_img); rerun to revalidate\"; fi\n")
		}
		b.WriteString("if [ -n \"$o\" ]; then k=$(q_label \"$o\" " + kindLabel + "); if [ -n \"$k\" ]; then drift \"$k\"; fi; fi\n")
		b.WriteString("old=$c\n")
		b.WriteString("oldrun=$(q_running \"$c\")\n")
	} else {
		b.WriteString("if [ -n \"$c\" ] || [ -n \"$o\" ]; then conflict 'a Proxy container appeared'; fi\n")
		b.WriteString("old=none\n")
		b.WriteString("oldrun=false\n")
	}
	b.WriteString("if ! docker image inspect " + remote.Quote(image) + " >/dev/null 2>&1; then docker pull -q " + remote.Quote(image) + " >/dev/null; fi\n")
	return opStep{Name: "check", Run: b.String(), Done: "\"old=$old oldrun=$oldrun\""}
}
