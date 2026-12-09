// Package cli wires Yoho's commands.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/composefile"
	"github.com/yoho-build/yoho/internal/config"
	"github.com/yoho-build/yoho/internal/release"
	"github.com/yoho-build/yoho/internal/remote"
	"github.com/yoho-build/yoho/internal/secrets"
	"github.com/yoho-build/yoho/internal/ui"
)

// Version is set at build time with -ldflags "-X .../cli.Version=...".
var Version = "dev"

type globals struct {
	configPath  string
	destination string
	json        bool
	verbose     bool
	activeUI    *ui.UI
	// secretsRetries is --secrets-retries; negative means unset.
	secretsRetries int
	// tailscaleAuthKeyFile is --tailscale-auth-key-file: a Tailscale auth
	// key for the tsnet Gate's node (access install) or this CLI's own node
	// (scoped access to a tsnet Gate).
	tailscaleAuthKeyFile string
}

// Execute runs the CLI and returns the process exit code.
func Execute() int {
	g := &globals{json: jsonRequested(os.Args[1:])}
	root := newRoot(g)

	ctx, cancel := signalContext()
	defer cancel()
	defer memberTailnet.close()
	if err := root.ExecuteContext(ctx); err != nil {
		var silent *silentError
		if !g.json && !errors.As(err, &silent) {
			fmt.Fprintln(os.Stderr, "Error:", err)
			if ce, ok := remote.AsConnectError(err); ok {
				fmt.Fprintln(os.Stderr, "hint:", ce.Hint)
			}
		}
		var me *mutationError
		if errors.As(err, &me) {
			return me.code
		}
		var ee *exitError
		if errors.As(err, &ee) {
			return ee.code
		}
		var validation *validationError
		if errors.As(err, &validation) {
			return 10
		}
		if strings.HasPrefix(err.Error(), "unknown command ") {
			if g.json {
				g.ui(root).Event("error", "", map[string]any{"error": err.Error(), "outcome": "failed", "exit_code": 10})
			}
			return 10
		}
		return 1
	}
	return 0
}

// extraCommands lets other files register commands.
var extraCommands []func(*globals) *cobra.Command

// silentError is returned when the UI already reported the failure.
type silentError struct{ err error }

func (e *silentError) Error() string { return e.err.Error() }
func (e *silentError) Unwrap() error { return e.err }

// exitError carries a process exit code other than 1.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the Yoho version",
		Run:   func(cmd *cobra.Command, _ []string) { fmt.Fprintln(cmd.OutOrStdout(), Version) },
	}
}

func (g *globals) ui(cmd *cobra.Command) *ui.UI {
	if g.activeUI != nil {
		return g.activeUI
	}
	mode := ui.Human
	if g.json {
		mode = ui.JSON
	}
	return ui.New(cmd.OutOrStdout(), mode, g.verbose)
}

// app is a loaded App: Yoho file plus selected Destination.
type app struct {
	// orphans marks the Servers where `app start` clears a stopped entry of
	// a Service no longer in the current Release.
	orphans        map[string]bool
	rolesLocksHeld bool
	// meshPlanned lets plan and apply read Roles addresses from the planned
	// mesh allocation before the first `yoho mesh up`; apply reconciles the
	// mesh and re-reads the real allocation before any rollout.
	meshPlanned   bool
	previewName   string
	previewPR     int
	previewBranch string
	templateName  string

	g        *globals
	dir      string
	path     string
	overlay  string
	cfg      *config.Config
	destName string
	dest     config.Destination
	ui       *ui.UI
	// scoped: the Destination is reached through the Gate (ADR 0011).
	scoped    bool
	operation string
	progress  func(context.Context, string, string)
	// lockWait is --lock-wait: how long to wait for a held Destination
	// lock (0: refuse at once).
	lockWait time.Duration
}

// load loads the App for cmd. With scoped access only the commands the Gate
// serves run; the rest fail before connecting.
func (g *globals) load(cmd *cobra.Command) (*app, error) {
	a, err := g.loadApp(cmd)
	if err != nil {
		if operationID(cmd.Context()) != "" {
			return nil, &exitError{10, err}
		}
		return nil, err
	}
	if a.scoped && !scopedCommand(cmd) {
		return nil, a.fail(&hintError{
			fmt.Sprintf("`%s` is not available with scoped access to %s/%s", cmd.CommandPath(), a.cfg.App, a.destName),
			"scoped access serves deploy, plan, rollback, releases, app ps/logs/stats, tui and ui; ask the operator for the rest",
		})
	}
	a.warnExperimentalProxy()
	return a, nil
}

// loadOperator loads the App for operator-only commands (`yoho access`),
// which always use full SSH whatever the Destination's access says.
func (g *globals) loadOperator(cmd *cobra.Command) (*app, error) {
	a, err := g.loadApp(cmd)
	if err != nil {
		return nil, &validationError{err}
	}
	a.scoped = false
	return a, nil
}

// yohoFile returns --config, else the Yoho file in the working directory.
func (g *globals) yohoFile() (string, error) {
	if g.configPath != "" {
		return g.configPath, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	path, err := config.Find(wd)
	if err != nil {
		return "", fmt.Errorf("%w\nhint: run `yoho init` to create a Yoho file", err)
	}
	return path, nil
}

func (g *globals) loadApp(cmd *cobra.Command) (*app, error) {
	path, err := g.yohoFile()
	if err != nil {
		return nil, err
	}
	selected := g.destination
	if selected == "" {
		selected = os.Getenv("YOHO_DESTINATION")
	}
	cfg, name, overlay, err := config.LoadForDestination(path, selected)
	if err != nil {
		if destSelectErr(err) {
			return nil, fmt.Errorf("%w\nhint: pass -d <destination>", err)
		}
		return nil, err
	}
	if errs := config.Validate(cfg); len(errs) > 0 {
		return nil, fmt.Errorf("invalid %s:\n  %w", filepath.Base(path), errors.Join(errs...))
	}
	dest, err := cfg.Dest(name)
	if err != nil {
		return nil, err
	}
	a := &app{g: g, dir: filepath.Dir(path), path: path, overlay: overlay, cfg: cfg, destName: name, dest: dest, ui: g.ui(cmd)}
	if ctx := cmd.Context(); ctx != nil {
		if r, _ := ctx.Value(auditRunKey{}).(*auditRun); r != nil && r.h == nil {
			r.a = a
		}
	}
	a.operation = operationID(cmd.Context())
	a.progress = operationProgress(cmd.Context())
	release.Root = a.root()
	if a.scoped, err = scopedAccess(dest, os.Getenv); err != nil {
		return nil, err
	}
	if a.scoped && a.dest.Roles != nil {
		return nil, fmt.Errorf("Roles are operator-only; scoped (Gate) access is not supported")
	}
	if f := cmd.Flags().Lookup(lockWaitFlag); f != nil {
		a.lockWait, _ = cmd.Flags().GetDuration(lockWaitFlag)
	}
	return a, nil
}

func (a *app) root() string {
	if len(a.dest.Servers) > 0 {
		if s, ok := a.cfg.Servers[a.dest.Servers[0]]; ok && s.Root != "" {
			return s.Root
		}
	}
	return release.DefaultRoot
}

func (a *app) project() string { return release.ProjectName(a.cfg.App, a.destName) }

func (a *app) compose(ctx context.Context) (*composefile.Result, error) {
	r, err := composefile.Load(ctx, a.dir, a.cfg.Compose, a.dest.Env, a.project(), a.sourceDestination())
	if err != nil {
		return nil, err
	}
	findings := composefile.CheckRoles(r, a.dest, a.proxyConfig(), a.cfg.App)
	// Tags follow the resolved access (YOHO_ACCESS wins), not the file's.
	tagDest := a.dest
	tagDest.Access = "operator"
	if a.scoped {
		tagDest.Access = "scoped"
	}
	findings = append(findings, composefile.CheckTags(r, a.cfg.Servers, tagDest)...)
	if composefile.HasErrors(findings) {
		var messages []string
		for _, f := range findings {
			messages = append(messages, f.String())
		}
		return nil, errors.New(strings.Join(messages, "\n"))
	}
	if a.previewName != "" {
		if err := a.checkPreviewHostCollisions(ctx, r); err != nil {
			return nil, err
		}
		if err := a.preparePreviewCompose(r); err != nil {
			return nil, err
		}
	}
	for _, key := range a.cfg.Secrets.Nonempty {
		for _, name := range sortedKeys(r.Ext) {
			if _, generated := r.Ext[name].Generate[key]; generated {
				return nil, fmt.Errorf("secrets.nonempty: source key %s is generated on the Server; only locally resolved keys may be declared", key)
			}
		}
	}
	return r, nil
}

func destSelectErr(err error) bool {
	s := err.Error()
	return strings.Contains(s, "unknown Destination") || strings.Contains(s, "choose one with -d")
}

// secretKeys lists every key a Service may reference: file keys, provider
// values for this Destination, and keys generated on the Server.
func (a *app) secretKeys(r *composefile.Result) ([]string, error) {
	keys, err := secrets.FileKeys(a.dir, a.sourceDestination())
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, k := range keys {
		seen[k] = true
	}
	for k, v := range a.cfg.Secrets.Values {
		if len(v.Destinations) == 0 || contains(v.Destinations, a.sourceDestination()) {
			seen[k] = true
		}
	}
	if r != nil {
		for _, ext := range r.Ext {
			for k := range ext.Generate {
				seen[k] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// resolveSecretsRetries picks the retry count: the flag, then the
// environment, then one retry on a terminal (someone can approve again) and
// none otherwise, so agents and CI never wait twice silently.
func resolveSecretsRetries(flag int, env string, tty bool) int {
	if flag >= 0 {
		return flag
	}
	if n, err := strconv.Atoi(strings.TrimSpace(env)); err == nil && n >= 0 {
		return n
	}
	if tty {
		return 1
	}
	return 0
}

// loadSecrets resolves the Destination's secrets. step, when not nil, is the
// "Resolve secrets" step that shows a provider approval wait.
func (a *app) loadSecrets(ctx context.Context, step *ui.Step) (*secrets.Store, error) {
	// Only opt-in contracts need compose inspection here. Commands that never
	// resolve secrets retain their existing offline/retained-state behavior.
	if len(a.cfg.Secrets.Nonempty) > 0 {
		if _, err := a.compose(ctx); err != nil {
			return nil, err
		}
	}
	return secrets.Load(ctx, a.dir, a.sourceDestination(), a.cfg.Secrets, secrets.LoadOptions{
		Warn:    func(msg string) { a.ui.Warn("%s", msg) },
		Retries: resolveSecretsRetries(a.g.secretsRetries, os.Getenv("YOHO_SECRETS_RETRIES"), stdinIsTTY()),
		OnWait: func(ev secrets.WaitEvent) {
			msg := "waiting for secrets provider approval… (" + ev.Provider + ")"
			fields := map[string]any{"provider": ev.Provider, "key": ev.Key, "elapsed_ms": ev.Elapsed.Milliseconds()}
			if step != nil {
				step.Waiting(msg, fields)
			} else {
				a.ui.Waiting(msg, fields)
			}
		},
	})
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// sourceDestination keeps template overlays and secret-provider filters on previews.
func (a *app) sourceDestination() string {
	if a.templateName != "" {
		return a.templateName
	}
	return a.destName
}

func newRoot(g *globals) *cobra.Command {
	root := &cobra.Command{
		Use:   "yoho",
		Short: "Deploy Docker Compose apps to your own servers with zero downtime",
		Long: `Yoho deploys Docker Compose (or Swarm) apps to servers over SSH:
builds images locally, ships them without a registry, switches traffic with
the Proxy (kamal-proxy or Caddy), keeps secrets in your password manager, and backs up volumes.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	pf := root.PersistentFlags()
	pf.StringVarP(&g.configPath, "config", "c", "", "Yoho file (default: yoho.{yml,yaml,toml,json,jsonc} in the current directory)")
	pf.StringVarP(&g.destination, "destination", "d", "", "Destination (default: $YOHO_DESTINATION, then production, then the only one)")
	pf.BoolVar(&g.json, "json", g.json, "Emit NDJSON events instead of human output")
	pf.BoolVarP(&g.verbose, "verbose", "v", false, "Stream remote command output")
	pf.StringVar(&g.tailscaleAuthKeyFile, "tailscale-auth-key-file", "", "File with a Tailscale auth key: for the tsnet Gate's node (`yoho access install`) or this CLI's own tailnet node (scoped access to a tsnet Gate; TS_AUTHKEY works too)")
	pf.IntVar(&g.secretsRetries, "secrets-retries", -1, "Times to rerun a secrets provider call whose approval prompt timed out (default: $YOHO_SECRETS_RETRIES, then 1 on a terminal, else 0)")

	root.AddCommand(
		initCmd(g),
		configCmd(g),
		schemaCmd(g),
		secretsCmd(g),
		versionCmd(),
	)
	for _, add := range extraCommands {
		root.AddCommand(add(g))
	}
	configureValidation(g, root)
	auditWrap(g, root)

	return root
}

func configureValidation(g *globals, root *cobra.Command) {
	failure := func(cmd *cobra.Command, err error) error {
		wrapped := &validationError{err}
		if g.json {
			g.ui(cmd).Event("error", "", map[string]any{"error": err.Error(), "outcome": "failed", "exit_code": 10})
			return &silentError{wrapped}
		}
		return wrapped
	}
	root.SetFlagErrorFunc(failure)
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if err := cmd.ValidateRequiredFlags(); err != nil {
			return failure(cmd, err)
		}
		if err := cmd.ValidateFlagGroups(); err != nil {
			return failure(cmd, err)
		}
		return nil
	}
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		if cmd.Args != nil {
			inner := cmd.Args
			cmd.Args = func(c *cobra.Command, args []string) error {
				if err := inner(c, args); err != nil {
					return failure(c, err)
				}
				return nil
			}
		}
		if cmd.PreRunE != nil {
			inner := cmd.PreRunE
			cmd.PreRunE = func(c *cobra.Command, args []string) error {
				if err := inner(c, args); err != nil {
					return failure(c, err)
				}
				return nil
			}
		}
		for _, sub := range cmd.Commands() {
			walk(sub)
		}
	}
	walk(root)
}

func jsonRequested(args []string) bool {
	requested := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		switch arg {
		case "--json", "--json=true":
			requested = true
		case "--json=false":
			requested = false
		}
	}
	return requested
}
