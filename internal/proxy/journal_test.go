package proxy

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/proxy/spec"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
)

// opCase is one journaled operation under fault injection.
type opCase struct {
	name     string
	plant    func(*testing.T, string, *remote.Local) string
	from, to Kind
	// fromGen and toGen are the Caddy generations current must name after a
	// rollback and after the operation completes.
	fromGen, toGen string
}

var opCases = []opCase{
	{name: "kamal-to-caddy", plant: plantK2C, from: KindKamal, to: KindCaddy, fromGen: "none", toGen: "0000000001"},
	{name: "caddy-to-kamal", plant: plantC2K, from: KindCaddy, to: KindKamal, fromGen: "0000000001", toGen: "0000000001"},
	{name: "caddy-boot", plant: plantBoot, from: KindCaddy, to: KindCaddy, fromGen: "0000000001", toGen: "0000000002"},
	{name: "kamal-boot", plant: plantKamalBoot, from: KindKamal, to: KindKamal, fromGen: "none", toGen: "none"},
}

var beginRE = regexp.MustCompile(`(?m)^begin ([a-z_]+)`)

// opSteps reads the step order from run.sh.
func opSteps(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	for _, m := range beginRE.FindAllStringSubmatch(readFile(t, filepath.Join(dir, "run.sh")), -1) {
		out = append(out, m[1])
	}
	if !slices.Contains(out, "verify") || out[0] != "fence" {
		t.Fatalf("unexpected steps %v", out)
	}
	return out
}

// plannedStepsEnv carries a parent's planned steps to its isolated cases as
// "<test name>|<step>,<step>,...", so a case does not plan the operation twice.
const plannedStepsEnv = "YOHO_PROXY_TEST_STEPS"

// plannedSteps plans the operation on a scratch Server and returns its step
// order. Each case builds its own Server afterwards.
func plannedSteps(t *testing.T, plant func(*testing.T, string, *remote.Local) string) []string {
	t.Helper()
	if name, list, ok := strings.Cut(os.Getenv(plannedStepsEnv), "|"); ok && name == t.Name() && os.Getenv(isolatedEnv) == "1" {
		return strings.Split(list, ",")
	}
	state, host := newScriptEnv(t)
	steps := opSteps(t, plant(t, state, host))
	t.Setenv(plannedStepsEnv, t.Name()+"|"+strings.Join(steps, ","))
	return steps
}

// expectForward says whether recovery must finish the operation: always once
// finalize began, otherwise only when verify is recorded done and --resume
// asked for it.
func expectForward(steps []string, step, phase, mode string) bool {
	at := slices.Index(steps, step)
	if step == "finalize" {
		// Past finalize the recorded Proxy may be gone: forward only.
		return true
	}
	verified := at > slices.Index(steps, "verify")
	return verified && mode == "resume"
}

// serverState is everything the invariants compare.
type serverState struct {
	containers []string
	id, kind   string
	running    string
	current    string
	admin      string
	gens       []string
}

func captureState(t *testing.T, state string) serverState {
	t.Helper()
	s := serverState{containers: containers(t, state), current: currentGen(t)}
	s.id = containerField(t, state, ContainerName, "id")
	s.kind = containerField(t, state, ContainerName, "kind")
	s.running = containerField(t, state, ContainerName, "running")
	s.admin = containerField(t, state, ContainerName, "admin")
	gens, _ := filepath.Glob(filepath.Join(release.Root, "proxy/caddy/gen/[0-9]*"))
	for _, g := range gens {
		s.gens = append(s.gens, filepath.Base(g))
	}
	return s
}

func (s serverState) equal(o serverState) bool {
	return slices.Equal(s.containers, o.containers) && s.id == o.id && s.kind == o.kind && s.running == o.running && s.current == o.current && s.admin == o.admin && slices.Equal(s.gens, o.gens)
}

// assertSettled checks the invariants after recovery: one public Proxy of the
// right kind, running the expected generation, no fence, no leftovers.
func assertSettled(t *testing.T, state string, c opCase, forward bool) {
	t.Helper()
	if fencePresent(t) {
		t.Fatalf("fence stayed: %s", readFile(t, switchingPath()))
	}
	got := captureState(t, state)
	if !slices.Equal(got.containers, []string{ContainerName}) {
		t.Fatalf("containers %v, want only %s", got.containers, ContainerName)
	}
	if got.running != "true" {
		t.Fatal("yoho-proxy is not running")
	}
	kind, gen := c.from, c.fromGen
	if forward {
		kind, gen = c.to, c.toGen
	}
	wantKind := ""
	if kind == KindCaddy {
		wantKind = "caddy"
	}
	if got.kind != wantKind {
		t.Fatalf("kind %q, want %q", got.kind, wantKind)
	}
	if forward == (got.id == "old-id") {
		t.Fatalf("forward=%v but yoho-proxy is %s", forward, got.id)
	}
	if got.current != gen {
		t.Fatalf("current %s, want %s", got.current, gen)
	}
	if kind == KindCaddy {
		want := readFile(t, filepath.Join(release.Root, "proxy/caddy/current/caddy.json"))
		if got.admin != strings.TrimSpace(want) {
			t.Fatalf("caddy serves a config other than current/caddy.json")
		}
	} else if _, err := os.Stat(filepath.Join(state, "routes", "web")); err != nil {
		t.Fatalf("kamal-proxy lost the web route: %v", err)
	}
	for _, name := range got.gens {
		if name > gen && name != c.toGen {
			t.Fatalf("generation %s above current %s was left: %v", name, gen, got.gens)
		}
	}
	if !forward && c.toGen != c.fromGen && slices.Contains(got.gens, c.toGen) && c.fromGen != "none" {
		t.Fatalf("rollback kept the installed generation %s: %v", c.toGen, got.gens)
	}
}

func recoverWith(t *testing.T, host *remote.Local, mode string) error {
	t.Helper()
	return Switch(context.Background(), host, SwitchOptions{Timing: testTiming(), Resume: mode == "resume", Abort: mode == "abort", Out: io.Discard})
}

// TestKillAtEveryStepThenRecover kills run.sh (no EXIT trap) at the begin and
// the done of every step of every operation, then runs --resume or --abort.
func TestKillAtEveryStepThenRecover(t *testing.T) {
	for _, c := range opCases {
		// One subtest per operation: an isolated case plans only its own.
		t.Run(c.name, func(t *testing.T) {
			steps := plannedSteps(t, c.plant)
			for _, step := range steps {
				for _, phase := range []string{"begin", "done"} {
					for _, mode := range []string{"resume", "abort"} {
						t.Run(step+":"+phase+"/"+mode, func(t *testing.T) {
							if isolated(t) {
								return
							}
							state, host := newScriptEnv(t)
							dir := c.plant(t, state, host)
							writeFile(t, filepath.Join(dir, "kill"), step+":"+phase)
							if out, err := runOp(t, dir); err == nil {
								t.Fatalf("run.sh was not killed: %s", out)
							}
							if r := journalOf(t, dir).Result; r != "" {
								t.Fatalf("a killed run wrote result %s", r)
							}
							err := recoverWith(t, host, mode)
							if step == "fence" && phase == "begin" {
								if !errors.Is(err, ErrNoSwitchFence) {
									t.Fatalf("no fence was taken, recovery said %v", err)
								}
							} else if err != nil {
								t.Fatal(switchDebug(err))
							}
							forward := expectForward(steps, step, phase, mode)
							assertSettled(t, state, c, forward)
							if !(step == "fence" && phase == "begin") {
								want := resultRolledBack
								if forward {
									want = resultDone
								} else if slices.Index(steps, step) < slices.Index(steps, firstMutating(c)) || step == firstMutating(c) && false {
									want = resultRefused
								}
								if got := journalOf(t, dir).Result; got != want && !(want == resultRolledBack && got == resultRefused && !mutationBegan(t, dir)) {
									t.Fatalf("result %s, want %s\n%s", got, want, readFile(t, filepath.Join(dir, "journal")))
								}
							}
							before := captureState(t, state)
							for _, again := range []string{"resume", "abort"} {
								if err := recoverWith(t, host, again); !errors.Is(err, ErrNoSwitchFence) {
									t.Fatalf("second recovery %s: %v", again, err)
								}
							}
							if after := captureState(t, state); !after.equal(before) {
								t.Fatalf("second recovery changed the Server:\n%+v\n%+v", before, after)
							}
						})
					}
				}
			}
		})
	}
}

func firstMutating(c opCase) string {
	switch c.name {
	case "kamal-to-caddy":
		return "install"
	default:
		return "stop_old"
	}
}

// mutationBegan reports whether the journal shows a step that changes
// containers or generations.
func mutationBegan(t *testing.T, dir string) bool {
	t.Helper()
	body := readFile(t, filepath.Join(dir, "journal"))
	for _, s := range []string{"install", "stop_old", "rename_old", "run_new"} {
		if strings.Contains(body, "step="+s+" phase=begin") {
			return true
		}
	}
	return false
}

// TestFailAtEveryStepRollsBack injects a failure (the EXIT trap runs) at the
// begin and the done of every step.
func TestFailAtEveryStepRollsBack(t *testing.T) {
	for _, c := range opCases {
		// One subtest per operation: an isolated case plans only its own.
		t.Run(c.name, func(t *testing.T) {
			steps := plannedSteps(t, c.plant)
			for _, step := range steps {
				for _, phase := range []string{"begin", "done"} {
					t.Run(step+":"+phase, func(t *testing.T) {
						if isolated(t) {
							return
						}
						state, host := newScriptEnv(t)
						dir := c.plant(t, state, host)
						writeFile(t, filepath.Join(dir, "fail"), step+":"+phase)
						out, err := runOp(t, dir)
						forward := expectForward(steps, step, phase, "trap")
						// run.sh exits 0 once the operation settled, whatever
						// the result; the result says whether it failed.
						if err != nil {
							t.Fatalf("a settled operation exited %v\n%s", err, out)
						}
						st := journalOf(t, dir)
						switch {
						case forward && st.Result != resultDone:
							t.Fatalf("result %s, want done\n%s", st.Result, out)
						case !forward && mutationBegan(t, dir) && st.Result != resultRolledBack:
							t.Fatalf("result %s, want rolled_back\n%s", st.Result, out)
						case !forward && !mutationBegan(t, dir) && st.Result != resultRefused:
							t.Fatalf("result %s, want refused\n%s", st.Result, out)
						}
						assertSettled(t, state, c, forward)
						if err := recoverWith(t, host, "abort"); !errors.Is(err, ErrNoSwitchFence) {
							t.Fatalf("recovery after a settled run: %v", err)
						}
						_ = host
					})
				}
			}
		})
	}
}

// TestUndoFailureKeepsTheFenceThenRecovers makes the undo fail, then fixes it.
func TestUndoFailureKeepsTheFenceThenRecovers(t *testing.T) {
	for _, c := range opCases {
		for _, fault := range []string{"rm-fail", "start-fail"} {
			t.Run(c.name+"/"+fault, func(t *testing.T) {
				if isolated(t) {
					return
				}
				state, host := newScriptEnv(t)
				dir := c.plant(t, state, host)
				writeFile(t, filepath.Join(dir, "kill"), "ready:begin")
				if _, err := runOp(t, dir); err == nil {
					t.Fatal("not killed")
				}
				writeFile(t, filepath.Join(state, fault), "1")
				err := recoverWith(t, host, "abort")
				if err == nil {
					t.Fatal("a failed undo reported success")
				}
				if got := journalOf(t, dir).Result; got != resultNeedsHuman {
					t.Fatalf("result %s", got)
				}
				if !fencePresent(t) {
					t.Fatal("needs_human removed the fence")
				}
				if err := os.Remove(filepath.Join(state, fault)); err != nil {
					t.Fatal(err)
				}
				if err := recoverWith(t, host, "abort"); err != nil {
					t.Fatal(switchDebug(err))
				}
				assertSettled(t, state, c, false)
			})
		}
	}
}

// TestBootResumesThroughBootWith: a crashed boot is settled by the next boot,
// which then finishes the change and leaves the crashed boot's directory.
func TestBootResumesThroughBootWith(t *testing.T) {
	steps := plannedSteps(t, plantBoot)
	for _, step := range steps {
		for _, phase := range []string{"begin", "done"} {
			t.Run(step+":"+phase, func(t *testing.T) {
				if isolated(t) {
					return
				}
				state, host := newScriptEnv(t)
				dir := plantBoot(t, state, host)
				writeFile(t, filepath.Join(dir, "kill"), step+":"+phase)
				if _, err := runOp(t, dir); err == nil {
					t.Fatal("not killed")
				}
				if err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming()}); err != nil {
					t.Fatal(switchDebug(err))
				}
				// Recovery never removes another operation's directory: the
				// crashed run's stays, settled and inert, with its journal.
				if _, err := os.Stat(filepath.Join(dir, "recover.sh")); err != nil {
					t.Fatalf("the crashed boot's directory was removed: %v", err)
				}
				assertBooted(t, state, []string{"web"}, dir)
			})
		}
	}
}

// assertBooted checks one running Caddy serving current, whose settings are
// bootCfg's and whose routes are names.
func assertBooted(t *testing.T, state string, names []string, inert ...string) {
	t.Helper()
	if fencePresent(t) {
		t.Fatal("fence stayed")
	}
	if got := containers(t, state); !slices.Equal(got, []string{ContainerName}) {
		t.Fatalf("containers %v", got)
	}
	if containerField(t, state, ContainerName, "kind") != "caddy" || containerField(t, state, ContainerName, "running") != "true" {
		t.Fatal("caddy is not running")
	}
	body := readFile(t, filepath.Join(release.Root, "proxy/caddy/current/state.json"))
	st, err := decodeState([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if st.Settings.HTTPSPort != 8443 {
		t.Fatalf("settings %+v", st.Settings)
	}
	var got []string
	for _, rt := range st.Routes {
		got = append(got, rt.Name)
	}
	slices.Sort(got)
	if !slices.Equal(got, names) {
		t.Fatalf("routes %v, want %v", got, names)
	}
	cfg := readFile(t, filepath.Join(release.Root, "proxy/caddy/current/caddy.json"))
	if containerField(t, state, ContainerName, "admin") != strings.TrimSpace(cfg) {
		t.Fatal("caddy does not serve current")
	}
	dirs, _ := filepath.Glob(filepath.Join(release.Root, "proxy/caddy/boot/*"))
	dirs = slices.DeleteFunc(dirs, func(d string) bool { return slices.Contains(inert, d) })
	if len(dirs) != 0 {
		t.Fatalf("boot left %v", dirs)
	}
}

// deployAPI deploys a route the way a concurrent App deploy would. Its
// target probe window is short: against a stopped Proxy the deploy fails
// after one retry instead of the 30s default.
func deployAPI(ctx context.Context, host remote.Host, name string) error {
	return DeployRoute(ctx, host, config.ProxyConfig{Kind: "caddy"}, RouteSpec{Name: name, Targets: []string{name + ":80"}, Options: spec.Options{Hosts: []string{name + ".test"}, DeployTimeout: time.Second}})
}

func genNumber(t *testing.T, name string) int {
	t.Helper()
	n, err := strconv.Atoi(name)
	if err != nil {
		t.Fatalf("generation %q", name)
	}
	return n
}

// TestBootKeepsCommitsDuringTheHook: deploys commit while the pre-proxy-reboot
// Hook runs, after boot read generation 1. The boot must render onto their
// generation, never delete it, and never move current back.
func TestBootKeepsCommitsDuringTheHook(t *testing.T) {
	if isolated(t) {
		return
	}
	for _, commits := range []int{1, 2} {
		t.Run(strconv.Itoa(commits), func(t *testing.T) {
			state, host := newScriptEnv(t)
			putRunningCaddy(t, state, []RouteSpec{webSpec})
			var hooks []string
			names := []string{"web"}
			last := 0
			err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming(), OnReboot: func(ctx context.Context, hook string) error {
				hooks = append(hooks, hook)
				if hook != "pre-proxy-reboot" {
					return nil
				}
				for i := range commits {
					name := "api" + strconv.Itoa(i)
					if err := deployAPI(ctx, host, name); err != nil {
						return err
					}
					names = append(names, name)
				}
				last = genNumber(t, currentGen(t))
				return nil
			}})
			if err != nil {
				t.Fatal(switchDebug(err))
			}
			slices.Sort(names)
			assertBooted(t, state, names)
			if got := genNumber(t, currentGen(t)); got <= last {
				t.Fatalf("current %d is not past the deploy's %d", got, last)
			}
			if _, err := os.Stat(filepath.Join(release.Root, "proxy/caddy/gen", genName(last))); err != nil {
				t.Fatalf("the deploy's generation was deleted: %v", err)
			}
			if !slices.Equal(hooks, []string{"pre-proxy-reboot", "post-proxy-reboot"}) {
				t.Fatalf("hooks %v", hooks)
			}
		})
	}
}

// TestHookFailureAfterACommitKeepsIt: a deploy commits during the Hook, then
// the Hook fails. The deploy's generation stays current.
func TestHookFailureAfterACommitKeepsIt(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{webSpec})
	err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming(), OnReboot: func(ctx context.Context, hook string) error {
		if err := deployAPI(ctx, host, "api"); err != nil {
			return err
		}
		return errors.New("hook failed")
	}})
	if err == nil || !strings.Contains(err.Error(), "hook failed") {
		t.Fatal(err)
	}
	if got := currentGen(t); got != "0000000002" {
		t.Fatalf("current %s", got)
	}
	st, err := decodeState([]byte(readFile(t, filepath.Join(release.Root, "proxy/caddy/current/state.json"))))
	if err != nil || len(st.Routes) != 2 || st.Settings.HTTPSPort != 443 {
		t.Fatalf("%v %+v", err, st)
	}
	if dirs, _ := filepath.Glob(filepath.Join(release.Root, "proxy/caddy/boot/*")); len(dirs) != 0 {
		t.Fatalf("boot left %v", dirs)
	}
	if containerField(t, state, ContainerName, "id") != "cid-"+ContainerName {
		t.Fatal("the Proxy was recreated")
	}
}

// TestDeployBetweenBootStepsIsRefusedThenLands: a deploy that runs while a
// crashed boot holds its fence is refused, writes no generation, and lands
// after recovery on top of whatever the boot left.
func TestDeployBetweenBootStepsIsRefusedThenLands(t *testing.T) {
	steps := plannedSteps(t, plantBoot)
	for _, step := range steps[1:] {
		for _, phase := range []string{"begin", "done"} {
			for _, mode := range []string{"resume", "abort"} {
				t.Run(step+":"+phase+"/"+mode, func(t *testing.T) {
					if isolated(t) {
						return
					}
					state, host := newScriptEnv(t)
					dir := plantBoot(t, state, host)
					writeFile(t, filepath.Join(dir, "kill"), step+":"+phase)
					if _, err := runOp(t, dir); err == nil {
						t.Fatal("not killed")
					}
					before := captureState(t, state)
					if err := deployAPI(context.Background(), host, "api"); err == nil {
						t.Fatal("a deploy committed during a boot")
					}
					if after := captureState(t, state); !slices.Equal(after.gens, before.gens) || after.current != before.current {
						t.Fatalf("a refused deploy changed generations: %v -> %v", before.gens, after.gens)
					}
					if err := recoverWith(t, host, mode); err != nil {
						t.Fatal(switchDebug(err))
					}
					settled := genNumber(t, currentGen(t))
					// A number the boot allocated is never reused, even
					// when the boot rolled it back: the deploy takes the
					// high-water mark.
					want := settled + 1
					if hw, err := os.ReadFile(filepath.Join(release.Root, "proxy/caddy/gen/.next")); err == nil {
						if n, err := strconv.Atoi(strings.TrimSpace(string(hw))); err == nil && n > want {
							want = n
						}
					}
					if err := deployAPI(context.Background(), host, "api"); err != nil {
						t.Fatal(err)
					}
					if got := genNumber(t, currentGen(t)); got != want {
						t.Fatalf("deploy went from %d to %d, want %d", settled, got, want)
					}
					st, err := decodeState([]byte(readFile(t, filepath.Join(release.Root, "proxy/caddy/current/state.json"))))
					if err != nil || len(st.Routes) != 2 {
						t.Fatalf("%v %+v", err, st.Routes)
					}
				})
			}
		}
	}
}

// TestBootReadinessFailureRestoresContainerAndConfig: the new Caddy never
// serves its generation. The old container must come back on the old
// generation, not the new settings.
func TestBootReadinessFailureRestoresContainerAndConfig(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	putRunningCaddy(t, state, []RouteSpec{webSpec})
	before := readFile(t, filepath.Join(release.Root, "proxy/caddy/current/caddy.json"))
	writeFile(t, filepath.Join(state, "ready-never"), "1")
	err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
	if err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("%v", err)
	}
	if currentGen(t) != "0000000001" {
		t.Fatalf("current %s", currentGen(t))
	}
	if _, err := os.Stat(filepath.Join(release.Root, "proxy/caddy/gen/0000000002")); !os.IsNotExist(err) {
		t.Fatal("the failed generation was kept")
	}
	if got := containerField(t, state, ContainerName, "admin"); got != strings.TrimSpace(before) {
		t.Fatal("the restored Caddy serves the new settings")
	}
	if containerField(t, state, ContainerName, "id") != "cid-"+ContainerName || containerField(t, state, ContainerName, "running") != "true" || fencePresent(t) {
		t.Fatal("the recorded Caddy was not restored")
	}
}

// TestBootNetworkVerification: the live membership check accepts a Proxy on
// every planned network, and a missing one rolls back instead of exiting.
func TestBootNetworkVerification(t *testing.T) {
	if isolated(t) {
		return
	}
	for _, missing := range []bool{false, true} {
		t.Run(strconv.FormatBool(missing), func(t *testing.T) {
			state, host := newScriptEnv(t)
			putRunningCaddy(t, state, []RouteSpec{webSpec})
			writeFile(t, filepath.Join(state, "nets", "appnet"), "1")
			if missing {
				writeFile(t, filepath.Join(state, "connect-noop"), "1")
			}
			err := BootWith(context.Background(), host, bootCfg(), io.Discard, BootOptions{Recreate: true, Timing: testTiming()})
			if missing {
				if err == nil || !strings.Contains(err.Error(), "rolled back") {
					t.Fatal(err)
				}
				if containerField(t, state, ContainerName, "id") != "cid-"+ContainerName || currentGen(t) != "0000000001" {
					t.Fatal("rollback did not restore the recorded Caddy and generation")
				}
				return
			}
			if err != nil {
				t.Fatal(switchDebug(err))
			}
			nets := containerField(t, state, ContainerName, "nets")
			if !strings.Contains(nets, "appnet") || !strings.Contains(nets, Network) {
				t.Fatalf("nets %q", nets)
			}
		})
	}
}

// TestNetworkTemplateIsRealDockerOutput runs the verify template through the
// same engine Docker uses: one network per line.
func TestNetworkTemplateIsRealDockerOutput(t *testing.T) {
	if isolated(t) {
		return
	}
	state, _ := newScriptEnv(t)
	putContainer(t, state, ContainerName, "caddy")
	writeFile(t, filepath.Join(state, "c", ContainerName, "nets"), "yoho\nappnet\n")
	out, err := execSh("-c", "docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{println $k}}{{end}}' yoho-proxy")
	if err != nil || out != "appnet\nyoho\n\n" {
		t.Fatalf("%v %q", err, out)
	}
	out, err = execSh("-c", `docker inspect -f '{{range $k,$v := .NetworkSettings.Networks}}{{$k}}\n{{end}}' yoho-proxy`)
	if err != nil || !strings.Contains(out, `\n`) {
		t.Fatalf("the literal \\n is not literal: %v %q", err, out)
	}
}

// TestQueuedOperationDoesNotTakeTheFence: a second operation refuses while a
// crashed one holds the fence, and leaves it alone.
func TestQueuedOperationDoesNotTakeTheFence(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	dir := plantK2C(t, state, host)
	writeFile(t, filepath.Join(dir, "kill"), "rename_old:done")
	if _, err := runOp(t, dir); err == nil {
		t.Fatal("not killed")
	}
	second := planBootAt(t, host)
	if out, err := runOp(t, second); err != nil {
		t.Fatalf("a refused operation exited %v: %s", err, out)
	}
	st := journalOf(t, second)
	if st.Result != resultRefused || !st.note("fence-held") {
		t.Fatalf("%+v", st)
	}
	if !strings.Contains(readFile(t, switchingPath()), "id=abcabc") {
		t.Fatal("the fence changed hands")
	}
	if containerField(t, state, ContainerName+"-old", "id") != "old-id" {
		t.Fatal("the second operation touched the containers")
	}
	if err := recoverWith(t, host, "abort"); err != nil {
		t.Fatal(switchDebug(err))
	}
	assertSettled(t, state, opCases[0], false)
}

// planBootAt plans a Caddy boot against whatever is live, without checks.
func planBootAt(t *testing.T, host *remote.Local) string {
	t.Helper()
	dir := caddyRoot() + "/boot/fedcba"
	op := journalOp{ID: "boot-fedcba", Dir: dir, Kind: KindCaddy, Live: KindCaddy, Op: "boot", OldReady: "true", Timing: *testTiming()}
	op.Steps = []opStep{op.fenceStep(), {Name: "check", Run: "old=none\noldrun=false\n", Done: "\"old=$old oldrun=$oldrun\""}, {Name: "verify"}}
	if err := uploadOp(context.Background(), host, dir, op.files()); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestRecoveryLeavesAnotherOperationsFence: settling an operation whose
// fence was replaced does nothing when it changed nothing.
func TestRecoveryLeavesAnotherOperationsFence(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	dir := plantK2C(t, state, host)
	writeFile(t, filepath.Join(dir, "kill"), "fence:begin")
	if _, err := runOp(t, dir); err == nil {
		t.Fatal("not killed")
	}
	writeFile(t, switchingPath(), "id=bbbbbb\n")
	if out, err := execSh(filepath.Join(dir, "recover.sh"), "abort"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if readFile(t, switchingPath()) != "id=bbbbbb\n" {
		t.Fatal("recovery touched another operation's fence")
	}
}

// TestTerminalJournalClearsItsFence: a run that wrote its result but died
// before removing the fence is finished by recovery without changes.
func TestTerminalJournalClearsItsFence(t *testing.T) {
	if isolated(t) {
		return
	}
	state, host := newScriptEnv(t)
	dir := plantK2C(t, state, host)
	writeFile(t, filepath.Join(dir, "kill"), "fence:done")
	if _, err := runOp(t, dir); err == nil {
		t.Fatal("not killed")
	}
	f, err := os.OpenFile(filepath.Join(dir, "journal"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("result=rolled_back\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	before := captureState(t, state)
	if err := recoverWith(t, host, "resume"); err != nil {
		t.Fatal(err)
	}
	if fencePresent(t) || !captureState(t, state).equal(before) {
		t.Fatal("a terminal journal was not just cleared")
	}
}

// TestPollReportsTheJournal: polling stops at a result, including
// needs_human, and times out naming the last step.
func TestPollReportsTheJournal(t *testing.T) {
	if isolated(t) {
		return
	}
	_, host := newScriptEnv(t)
	dir := filepath.Join(release.Root, "proxy/switch/abcabc")
	writeFile(t, filepath.Join(dir, "journal"), "step=fence phase=begin\nstep=fence phase=done\nstep=rename_old phase=begin\n")
	_, err := pollOp(context.Background(), host, dir, io.Discard, 0, testTiming().Poll)
	if err == nil || !strings.Contains(err.Error(), "still running") || !strings.Contains(err.Error(), "rename_old begin") {
		t.Fatal(err)
	}
	// A result without exited=: run.sh may still hold the fence and the lock.
	writeFile(t, filepath.Join(dir, "journal"), "step=fence phase=begin\nresult=rolled_back\n")
	if _, err := pollOp(context.Background(), host, dir, io.Discard, 0, testTiming().Poll); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("a result before run.sh exited ended the wait: %v", err)
	}
	writeFile(t, filepath.Join(dir, "journal"), "step=fence phase=begin\nresult=needs_human reason=undo\nexited=1\n")
	st, err := pollOp(context.Background(), host, dir, io.Discard, 0, testTiming().Poll)
	if err != nil || st.Result != resultNeedsHuman || st.Reason != "undo" {
		t.Fatalf("%+v %v", st, err)
	}
}

// TestStartWrapperRecordsADeadRun: start.sh records needs_human when run.sh
// dies holding the fence, and refused when it never took it.
func TestStartWrapperRecordsADeadRun(t *testing.T) {
	if isolated(t) {
		return
	}
	for _, point := range []string{"fence:begin", "stop_old:done"} {
		t.Run(point, func(t *testing.T) {
			state, host := newScriptEnv(t)
			dir := plantK2C(t, state, host)
			writeFile(t, filepath.Join(dir, "kill"), point)
			if out, err := execSh(filepath.Join(dir, "start.sh")); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			want := resultNeedsHuman
			if point == "fence:begin" {
				want = resultRefused
			}
			if got := journalOf(t, dir).Result; got != want {
				t.Fatalf("result %s, want %s", got, want)
			}
			if point == "fence:begin" {
				return
			}
			if err := recoverWith(t, host, "abort"); err != nil {
				t.Fatal(switchDebug(err))
			}
			assertSettled(t, state, opCases[0], false)
		})
	}
}

// TestOpDirRefusesForeignIDs: a fence id cannot name another directory.
func TestOpDirRefusesForeignIDs(t *testing.T) {
	for _, id := range []string{"../x", "boot-../../x", "ABC", ""} {
		if _, err := opDirFor(id); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	if d, err := opDirFor("boot-abcdef"); err != nil || !strings.HasSuffix(d, "/proxy/caddy/boot/abcdef") {
		t.Fatal(d, err)
	}
}

// TestStateChangeAfterPlanRefuses: the check step re-reads the source of
// truth under the lock. A change since Go read it (a deploy commit, an edit
// of kamal-proxy.state, a changed retained volume) refuses before any
// mutation and leaves the live Proxy and the deploy's change alone.
func TestStateChangeAfterPlanRefuses(t *testing.T) {
	if isolated(t) {
		return
	}
	cases := []struct {
		name   string
		plant  func(*testing.T, string, *remote.Local) string
		change func(*testing.T, string, *remote.Local)
	}{
		{"kamal-source", plantK2C, func(t *testing.T, state string, _ *remote.Local) {
			p := filepath.Join(state, "kamal-proxy.state")
			writeFile(t, p, readFile(t, p)+" ")
		}},
		{"caddy-commit", plantC2K, func(t *testing.T, _ string, host *remote.Local) {
			if err := deployAPI(context.Background(), host, "api"); err != nil {
				t.Fatal(err)
			}
		}},
		{"retained-volume", plantC2K, func(t *testing.T, state string, _ *remote.Local) {
			writeFile(t, filepath.Join(state, "kamal-proxy.state"), `[{"name":"stale"}]`+"\n")
		}},
		{"boot-commit", plantBoot, func(t *testing.T, _ string, host *remote.Local) {
			if err := deployAPI(context.Background(), host, "api"); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state, host := newScriptEnv(t)
			dir := c.plant(t, state, host)
			c.change(t, state, host)
			before := captureState(t, state)
			if out, err := runOp(t, dir); err != nil {
				t.Fatalf("a refused operation exited %v: %s", err, out)
			}
			if got := journalOf(t, dir).Result; got != resultRefused {
				t.Fatalf("result %s\n%s", got, readFile(t, filepath.Join(dir, "journal")))
			}
			if mutationBegan(t, dir) {
				t.Fatal("a mutating step began after the check refused")
			}
			if fencePresent(t) || !captureState(t, state).equal(before) {
				t.Fatal("a refused operation changed the Server")
			}
		})
	}
}
