package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/setup"
	"github.com/yoho-build/yoho/internal/transport"
)

func init() {
	extraCommands = append(extraCommands, setupCmd)
}

func stdinIsTTY() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

var stdinReader = bufio.NewReader(os.Stdin)

// promptLine asks on w and returns the trimmed, lowercased answer.
func promptLine(w io.Writer, prompt string) (string, error) {
	fmt.Fprint(w, prompt)
	line, err := stdinReader.ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("read answer: %w", err)
	}
	return strings.ToLower(strings.TrimSpace(line)), nil
}

func setupCmd(g *globals) *cobra.Command {
	var yes, planOnly, containerd, noContainerd bool
	c := &cobra.Command{
		Use:   "setup",
		Short: "Provision the Destination's Servers (Docker, deploy user, firewall, updates)",
		Long: `Setup inspects each Server, prints a checklist of provisioning steps and
applies the needed ones after asking per step (y = yes, N = no, a = all).
Every change needs root or passwordless sudo (servers.<name>.sudo: true).
Supports Debian and Ubuntu.`,
		RunE: func(cmd *cobra.Command, _ []string) (err error) {
			a, err := g.load(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			u := a.ui
			defer func() {
				if err != nil {
					u.Finished(err, "")
				}
			}()
			interactive := !yes && !planOnly && !g.json && stdinIsTTY()
			if !yes && !planOnly && !interactive {
				u.Warn("no TTY to ask on; showing the plan only (pass --yes to apply every step)")
				planOnly = true
			}
			if !transport.LocalPusshAvailable(ctx, nil) {
				u.Warn("docker pussh plugin not available locally; install docker pussh for layer-diff transport (full archives remain available)")
			} else {
				u.Info("docker pussh plugin available locally")
			}
			cfg := setup.Config{
				Setup:                  a.cfg.Setup,
				ProxyPorts:             a.setupProxyPorts(),
				AuthorizedKeys:         resolveAuthorizedKeys(a.cfg.Setup.AuthorizedKeys),
				ContainerdImageStore:   containerd,
				NoContainerdImageStore: noContainerd,
				BuildOnServer:          a.cfg.Builder.Location == "server",
			}
			connected := map[string]remote.Host{}
			defer func() {
				for _, h := range connected {
					_ = h.Close()
				}
			}()
			for _, name := range a.dest.Servers {
				srv := a.cfg.Servers[name]
				// No docker check here: setup is what installs Docker.
				step := u.Step(name, "Connect %s", srv.SSH)
				h, cerr := connectServer(name, srv.SSH, srv.Sudo, a.sshOptions())
				if cerr == nil {
					_, cerr = h.Output(ctx, remote.Cmd{Script: "true"})
				}
				if cerr != nil {
					hint := "check `" + sshCommand(srv.SSH) + "` works without a password"
					if ce, ok := remote.AsConnectError(cerr); ok {
						hint = ce.Hint
					}
					step.Fail(cerr, hint)
					return &silentError{cerr}
				}
				step.Done()
				connected[name] = h
			}
			for _, name := range a.dest.Servers {
				srv := a.cfg.Servers[name]
				cfg.Sudo = srv.Sudo
				// Connecting as a non-root user means that user deploys; a
				// separate deploy user is only created when setup runs as root.
				cfg.Setup.User = a.cfg.Setup.User
				if user, _, _, perr := remote.ParseTarget(srv.SSH); perr == nil && user != "" && user != "root" {
					cfg.Setup.User = user
				}
				u.Title("Setup %s (%s)", name, srv.SSH)
				h := connected[name]
				err = a.setupServer(cmd, h, name, srv.SSH, cfg, planOnly, yes)
				if err != nil {
					return err
				}
			}
			if !planOnly && a.cfg.Network.Mesh == "wireguard" {
				applyMesh := yes
				if !yes {
					ans, e := promptLine(cmd.OutOrStdout(), "Apply WireGuard mesh across all configured Servers? [y/N] ")
					if e != nil {
						return e
					}
					applyMesh = ans == "y" || ans == "yes"
				}
				if applyMesh {
					if err = beginOperation(ctx); err != nil {
						return err
					}
					if err = a.runMesh(ctx, "up"); err != nil {
						return err
					}
				}
			}
			if planOnly && a.cfg.Network.Mesh == "wireguard" {
				u.Info("WireGuard mesh: reconcile all configured Servers (yoho mesh up)")
			}
			if planOnly {
				u.Finished(nil, "Plan only; nothing was changed")
			} else {
				u.Finished(nil, "Setup finished")
			}
			return nil
		},
	}
	c.Flags().BoolVarP(&yes, "yes", "y", false, "Apply every needed step without asking")
	c.Flags().BoolVar(&planOnly, "plan", false, "Only show the plan; change nothing")
	c.Flags().BoolVar(&containerd, "containerd-image-store", false, "Also enable Docker's containerd image store (restarts Docker; needed for pussh)")
	c.Flags().BoolVar(&noContainerd, "no-containerd-image-store", false, "Do not enable the containerd image store automatically on empty Servers")
	c.MarkFlagsMutuallyExclusive("containerd-image-store", "no-containerd-image-store")
	return c
}

func (a *app) setupServer(cmd *cobra.Command, h remote.Host, name, sshTarget string, cfg setup.Config, planOnly, yes bool) error {
	u := a.ui
	ctx := cmd.Context()
	step := u.Step(name, "Inspect Server")
	steps, err := setup.Plan(ctx, h, cfg)
	if err != nil {
		step.Fail(err, "setup supports Debian/Ubuntu; check that the user can run sudo -n true")
		return &silentError{err}
	}
	needed := 0
	for _, ps := range steps {
		if ps.Needed {
			needed++
		}
	}
	step.Done(fmt.Sprintf("%d of %d steps needed", needed, len(steps)))

	rows := make([][]string, 0, len(steps))
	for _, ps := range steps {
		state := "ok"
		switch {
		case ps.Needed && ps.Blocked != "":
			state = "needs sudo"
		case ps.Needed:
			state = "needed"
		}
		rows = append(rows, []string{setupMark(state), ps.Step.Title, state, ps.Detail})
	}
	u.Table([]string{"", "STEP", "STATE", "DETAIL"}, rows)
	for _, ps := range steps {
		if ps.Needed && ps.Blocked != "" {
			u.Warn("%s", ps.Blocked)
			break
		}
	}
	deployUser := cfg.Setup.User
	if deployUser == "" {
		deployUser = "yoho"
	}
	if sshUser, sshHost, sshPort, perr := remote.ParseTarget(sshTarget); perr == nil && deployUser != "root" {
		if sshUser == "root" {
			u.Warn("Server %s connects as root while %s is owned by %s: switch servers.%s.ssh to %s before deploying (or set setup.user: root to deploy as root); deploying as root against a %s-owned root breaks Backups and audit logs",
				name, release.Root, deployUser, name, suggestSSHTarget(deployUser, sshHost, sshPort), deployUser)
		} else if sshUser == "" {
			if out, oerr := h.Output(ctx, remote.Cmd{Script: "id -u"}); oerr == nil && strings.TrimSpace(out) == "0" {
				u.Warn("Server %s connects as root while %s is owned by %s: set User %s in ~/.ssh/config or switch servers.%s.ssh to %s before deploying (or set setup.user: root); deploying as root against a %s-owned root breaks Backups and audit logs",
					name, release.Root, deployUser, deployUser, name, suggestSSHTarget(deployUser, sshHost, sshPort), deployUser)
			}
		}
	}
	for _, ps := range steps {
		if ps.Step.ID == "dirs" && ps.Needed && strings.Contains(ps.Detail, "currently ") {
			u.Warn("existing Yoho directories under %s have different ownership; setup only updates the top-level directories, so check existing files under %s (such as apps/ and audit/) if changing deploy users", release.Root, release.Root)
			break
		}
	}
	if planOnly || needed == 0 {
		return nil
	}

	dirsReady := true
	for _, ps := range steps {
		if ps.Step.ID == "dirs" && ps.Needed {
			dirsReady = false
			ps.Step.OnApplied = func(ctx context.Context) error { return beginOperation(ctx) }
		}
	}
	all := yes
	w := cmd.OutOrStdout()
	var promptErr error
	confirm := func(ps setup.PlannedStep) bool {
		if all {
			if dirsReady {
				if err := beginOperation(ctx); err != nil {
					promptErr = err
					return false
				}
			}
			return true
		}
		if promptErr != nil {
			return false
		}
		fmt.Fprintf(w, "  %s\n    %s\n", ps.Step.Title, ps.Detail)
		ans, err := promptLine(w, "  Apply? [y/N/a=all] ")
		if err != nil {
			promptErr = err
			return false
		}
		switch ans {
		case "a", "all":
			all = true
			if dirsReady {
				if err := beginOperation(ctx); err != nil {
					promptErr = err
					return false
				}
			}
			return true
		case "y", "yes":
			if dirsReady {
				if err := beginOperation(ctx); err != nil {
					promptErr = err
					return false
				}
			}
			return true
		}
		return false
	}
	step = u.Step(name, "Apply")
	err = setup.Apply(ctx, h, steps, confirm, step.Output())
	if err == nil {
		err = promptErr
	}
	if err != nil {
		hint := "fix the cause and rerun `yoho setup`; completed steps are skipped"
		if strings.Contains(err.Error(), "need sudo") {
			hint = "set `sudo: true` for this Server with passwordless sudo, or run the steps as root"
		}
		step.Fail(err, hint)
		return &silentError{err}
	}
	step.Done()
	return nil
}

func setupMark(state string) string {
	switch state {
	case "ok":
		return "[x]"
	case "needed":
		return "[ ]"
	}
	return "[!]"
}

// setupProxyPorts are the Proxy ports the firewall must allow.
func (a *app) setupProxyPorts() []int {
	p := a.proxyConfig()
	if p.Tunnel != nil {
		// Behind Cloudflare Tunnel nothing needs to be reachable from outside.
		return nil
	}
	http, https := 80, 443
	if p.HTTPPort != nil {
		http = *p.HTTPPort
	}
	if p.HTTPSPort != nil {
		https = *p.HTTPSPort
	}
	var ports []int
	for _, x := range []int{http, https} {
		if x > 0 {
			ports = append(ports, x)
		}
	}
	return ports
}

// resolveAuthorizedKeys applies the default: unset means the operator's local
// keys; an explicit empty list authorizes none.
func resolveAuthorizedKeys(configured []string) []string {
	if configured == nil {
		return localPublicKeys()
	}
	return configured
}

// localPublicKeys reads ~/.ssh/*.pub as the default authorized keys.
func localPublicKeys() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(home, ".ssh", "*.pub"))
	var keys []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		k := strings.TrimSpace(string(b))
		if k != "" && !strings.Contains(k, "\n") {
			keys = append(keys, k)
		}
	}
	return keys
}
