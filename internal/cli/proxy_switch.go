package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/deploy"
	"github.com/yoho-build/yoho/internal/plan"
	"github.com/yoho-build/yoho/internal/proxy"
	"github.com/yoho-build/yoho/internal/remote"
)

// ExperimentalSwitchWarning is the warning `yoho proxy switch` prints on use.
const ExperimentalSwitchWarning = "yoho proxy switch is experimental: it may change in later releases; see \"Known risks\" in docs/adr/0024-caddy-second-proxy.md"

func proxySwitchCmd(g *globals) *cobra.Command {
	var dryRun, yes, abort, resume bool
	var timeout, verify time.Duration
	var kind string
	c := &cobra.Command{
		Use:   "switch",
		Short: "Switch the Server's Proxy between kamal-proxy and Caddy (experimental)",
		Long: `Experimental: replace yoho-proxy with the other kind and replay every
live route. The command and the Caddy Proxy kind may change in later
releases; see "Known risks" in docs/adr/0024-caddy-second-proxy.md.

A kamal-proxy source is read from kamal-proxy's own state file. A Caddy
source is the current generation. An unknown kamal-proxy state format is
refused.

The switch runs on the Server as one journaled operation that holds the
proxy lock and a fence until it ends. Every step is recorded before and after
it acts, so a crash leaves a journal that recovery replays.

A Server that already has a fence is left alone. --resume finishes a switch
whose replacement was verified, and otherwise rolls it back. --abort rolls
back whenever the recorded Proxy is still there. Both restore the containers
and the Caddy generation, then remove the fence; when an undo step fails the
fence stays and the journal says why. They also settle an interrupted Caddy
boot. --dry-run prints the plan and changes nothing.

Without --yes the command asks; with --json and no --yes it refuses.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := g.load(cmd)
			if err != nil {
				return err
			}
			a.ui.Warn("%s", ExperimentalSwitchWarning)
			ctx := cmd.Context()
			if conflictingSwitchFlags(dryRun, abort, resume) {
				return fmt.Errorf("--dry-run, --abort and --resume cannot be combined")
			}
			if !abort && !resume && kind != string(proxy.KindKamal) && kind != string(proxy.KindCaddy) {
				return fmt.Errorf("--kind must be kamal-proxy or caddy")
			}
			if g.json && !yes && !dryRun && !abort {
				return fmt.Errorf("refusing to switch without --yes when --json is set")
			}
			hosts, closeHosts, err := a.connect(ctx)
			if err != nil {
				return err
			}
			defer closeHosts()
			manager := remote.Host(nil)
			skip := map[string]bool{}
			if a.dest.Runtime == "swarm" && len(hosts) > 0 {
				manager = hosts[0].Host
			}
			changed := []string{}
			var expected []proxy.RouteSpec
			if manager != nil && !abort && !resume {
				var lerr error
				expected, lerr = proxy.SourceSpecs(ctx, manager)
				if lerr != nil {
					return lerr
				}
			}
			if manager != nil && !abort && !resume {
				var source proxy.Kind
				for _, h := range hosts {
					st, serr := proxy.Status(ctx, h.Host, a.proxyConfig())
					if serr != nil {
						return serr
					}
					skipOne, next, cerr := classifySwitch(kind, st.Kind, st.Exists, source)
					if cerr != nil {
						return fmt.Errorf("%s: %w", h.Name, cerr)
					}
					source = next
					if skipOne {
						done, derr := proxy.SwitchFinished(ctx, h.Host, proxy.Kind(kind), expected)
						if derr != nil {
							return fmt.Errorf("%s: %w", h.Name, derr)
						}
						if done {
							skip[h.Name] = true
							continue
						}
					}
				}
			}
			cfg := proxy.SwitchConfig(a.proxyConfig(), proxy.Kind(kind))
			if !abort && !resume {
				for _, h := range hosts {
					if skip[h.Name] {
						continue
					}
					snap, _, err := proxy.CheckSwitch(ctx, h.Host, proxy.SwitchOptions{
						Want: proxy.Kind(kind), Config: cfg, DryRun: dryRun,
						Lookup: func(name string) (proxy.RouteSpec, error) {
							src := h.Host
							if manager != nil {
								src = manager
							}
							return deploy.LookupRouteSpec(ctx, src, name)
						},
					})
					if err != nil {
						switched := strings.Join(changed, ", ")
						if switched == "" {
							switched = "none"
						}
						return fmt.Errorf("%s: %w; switched: %s", h.Name, err, switched)
					}
					if r := snap.Repair(); r != "" {
						a.ui.Info("%s: the Caddy generation needs a repair (%s); the switch repairs it after confirmation", h.Name, r)
					}
				}
			}
			for _, h := range hosts {
				step := a.ui.Step(h.Name, "Switch Proxy")
				if skip[h.Name] {
					step.Done("already " + kind)
					continue
				}
				if abort || resume {
					err := proxy.Switch(ctx, h.Host, proxy.SwitchOptions{Abort: abort, Resume: resume, Out: step.Output()})
					if errors.Is(err, proxy.ErrNoSwitchFence) {
						step.Done("nothing to do")
						continue
					}
					if err != nil {
						step.Fail(err, "the journal named in the error says which step failed; fix it, then run `yoho proxy switch --abort` again")
						return fmt.Errorf("%w; switched: %s", err, strings.Join(changed, ", "))
					}
					step.Done("recovered")
					changed = append(changed, h.Name)
					continue
				}
				question := fmt.Sprintf("Switch the Proxy on %s to %s? The switch runs on the Server and holds the proxy lock until it finishes.", h.Name, kind)
				ok, err := confirm(cmd, yes || dryRun, question)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("switch cancelled")
				}
				hook := a.proxyHookFor("switch", a.serverVersion(ctx, h.Host), []plan.NamedHost{h})
				err = proxy.Switch(ctx, h.Host, proxy.SwitchOptions{
					Want: proxy.Kind(kind), Config: cfg, SkipNetwork: a.dest.Runtime == "swarm",
					DryRun: dryRun, Resume: resume, Deadline: timeout, VerifyTimeout: verify, Out: step.Output(), OnReboot: hook,
					Lookup: func(name string) (proxy.RouteSpec, error) {
						src := h.Host
						if manager != nil {
							src = manager
						}
						return deploy.LookupRouteSpec(ctx, src, name)
					},
				})
				if err != nil {
					step.Fail(err, "run `yoho deploy` once for each named App with this Yoho version, then switch again")
					return fmt.Errorf("%w; switched: %s", err, strings.Join(changed, ", "))
				}
				changed = append(changed, h.Name)
				if dryRun {
					step.Done("dry-run")
					continue
				}
				step.Done("now " + kind)
			}
			if len(changed) > 0 && !dryRun {
				a.ui.Info("%s", "switched: "+strings.Join(changed, ", "))
			}
			return nil
		},
	}
	c.Flags().StringVar(&kind, "kind", "", "Proxy kind to switch to: kamal-proxy or caddy")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "Print the plan and change nothing")
	c.Flags().BoolVarP(&yes, "yes", "y", false, "Do not ask for confirmation")
	c.Flags().BoolVar(&abort, "abort", false, "Roll back an interrupted switch or boot and remove its fence")
	c.Flags().BoolVar(&resume, "resume", false, "Finish a verified switch, or roll back an unverified one")
	c.Flags().DurationVar(&timeout, "timeout", 0, "How long to wait; 0 waits at least 10 minutes")
	c.Flags().DurationVar(&verify, "verify-timeout", 0, "How long public probes retry; 0 means 120s")
	return c
}

func classifySwitch(target string, live proxy.Kind, exists bool, source proxy.Kind) (bool, proxy.Kind, error) {
	if !exists {
		return false, source, fmt.Errorf("no Proxy")
	}
	if string(live) == target {
		return true, source, nil
	}
	if source == "" {
		return false, live, nil
	}
	if live != source {
		return false, source, fmt.Errorf("kind %s is neither %s nor %s", live, source, target)
	}
	return false, source, nil
}

func preflightThenSwitch(hosts []string, preflight, run func(string) error) (changed []string, err error) {
	for _, h := range hosts {
		if err = preflight(h); err != nil {
			return nil, fmt.Errorf("%s: %w; switched: none", h, err)
		}
	}
	for _, h := range hosts {
		if err = run(h); err != nil {
			return changed, fmt.Errorf("%s: %w; switched: %s", h, err, strings.Join(changed, ", "))
		}
		changed = append(changed, h)
	}
	return changed, nil
}

func visitRecovery(hosts []string, recover func(string) error) (changed, idle []string, err error) {
	for _, h := range hosts {
		err = recover(h)
		if errors.Is(err, proxy.ErrNoSwitchFence) {
			idle = append(idle, h)
			continue
		}
		if err != nil {
			return changed, idle, fmt.Errorf("%s: %w; switched: %s", h, err, strings.Join(changed, ", "))
		}
		changed = append(changed, h)
	}
	return changed, idle, nil
}

func conflictingSwitchFlags(dryRun, abort, resume bool) bool {
	return abort && resume || dryRun && (abort || resume)
}
