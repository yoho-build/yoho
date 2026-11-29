package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/gate"
	"github.com/yoho-build/yoho/internal/release"
)

func init() { extraCommands = append(extraCommands, gateCmd) }

// GateConfigPath is the Gate's root-owned configuration, written by `yoho
// access install`.
const GateConfigPath = "/etc/yoho/gate.json"

// GateConfig is GateConfigPath.
type GateConfig struct {
	// Root is the Yoho root the Gate serves (default release.DefaultRoot).
	Root string `json:"root,omitempty"`
	// Network: public (default, OpenSSH keys) or tailscale (OpenSSH only
	// from the tailnet, the tailnet identity is the credential; ADR 0022).
	Network string `json:"network,omitempty"`
	// Port is the sshd port of a tailnet Gate when it is not 22 (Tailscale
	// SSH answers tailnet port 22).
	Port int `json:"port,omitempty"`
}

// gateCmd is the Server side of scoped access (ADR 0011). sshd runs it from
// the forced command of a Member's key in /home/yoho-gate/.ssh/authorized_keys,
// through sudo, so it is root; it reads one request on stdin and exits.
// SSH_ORIGINAL_COMMAND is ignored: the request names the verb. On a tailnet
// Gate (ADR 0022) sshd's ForceCommand runs it as `gate --via tailscale`.
func gateCmd(_ *globals) *cobra.Command {
	var member, key, root, rollout, via, tsIdentity string
	c := &cobra.Command{
		Use:    "gate --member NAME",
		Short:  "Serve one scoped-access request on stdin (run by sshd for Members)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// A client that goes away closes the pipes: writes must fail
			// (and deploys finish and unlock), not kill the Gate.
			signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP)
			conf, err := loadGateConfig(GateConfigPath)
			if err != nil {
				return err
			}
			release.Root = conf.Root
			gate.StartRolloutWorker = gate.StartDetachedProcess
			opts := gate.Options{Member: member, Key: key, Version: Version, In: os.Stdin, Out: os.Stdout, Network: conf.Network, Via: via}
			if tsIdentity != "" {
				if rollout == "" {
					return errors.New("--tailscale-identity is only for rollout workers")
				}
				opts.Tailscale = &gate.TailscaleIdentity{}
				if err := json.Unmarshal([]byte(tsIdentity), opts.Tailscale); err != nil {
					return fmt.Errorf("--tailscale-identity: %w", err)
				}
			}
			var code int
			if rollout != "" {
				if via != "" {
					return errors.New("--via cannot be combined with --rollout")
				}
				app, dest, ok := strings.Cut(rollout, "/")
				if !ok || gate.ValidAppDest(app, dest) != nil {
					return fmt.Errorf("rollout %q must be app/destination", rollout)
				}
				code = gate.RunWorker(cmd.Context(), opts, app, dest)
			} else {
				code = gate.Serve(cmd.Context(), opts)
			}
			if code != 0 {
				exitFunc(code)
			}
			return nil
		},
	}
	c.Flags().StringVar(&member, "member", "", "Member this key belongs to")
	c.Flags().StringVar(&key, "key", "", "Fingerprint of the key, for the audit log")
	c.Flags().StringVar(&rollout, "rollout", "", "app/destination of a detached deploy or rollback")
	c.Flags().MarkHidden("rollout")
	c.Flags().StringVar(&via, "via", "", "tailscale: identify the Member from the tailnet peer (sshd's ForceCommand on a tailnet Gate)")
	c.Flags().StringVar(&tsIdentity, "tailscale-identity", "", "Tailscale identity of a detached rollout's Member (JSON)")
	c.Flags().MarkHidden("tailscale-identity")
	// Older forced commands passed --root; the root now comes only from
	// GateConfigPath, so the flag is accepted and ignored.
	c.Flags().StringVar(&root, "root", "", "ignored (see "+GateConfigPath+")")
	c.Flags().MarkHidden("root")
	return c
}

// loadGateRoot reads the Yoho root from the Gate config.
func loadGateRoot(p string) (string, error) {
	c, err := loadGateConfig(p)
	return c.Root, err
}

// loadGateConfig reads the Gate config, with defaults filled in. A missing
// file means the default root and the public network; the file must be
// root-owned and not writable by group or others, since it decides which
// directories the root Gate trusts and how Members are identified.
func loadGateConfig(p string) (GateConfig, error) {
	def := GateConfig{Root: release.DefaultRoot, Network: gate.NetworkPublic}
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return def, nil
	}
	if err != nil {
		return GateConfig{}, err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o022 != 0 {
		return GateConfig{}, fmt.Errorf("%s must be a regular file not writable by group or others", p)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != 0 && os.Geteuid() == 0 {
		return GateConfig{}, fmt.Errorf("%s must be owned by root", p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return GateConfig{}, err
	}
	var c GateConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return GateConfig{}, fmt.Errorf("%s: %w", p, err)
	}
	if c.Root == "" {
		c.Root = def.Root
	}
	if !path.IsAbs(c.Root) || path.Clean(c.Root) != c.Root {
		return GateConfig{}, fmt.Errorf("%s: root must be a clean absolute path", p)
	}
	switch c.Network {
	case "":
		c.Network = gate.NetworkPublic
	case gate.NetworkPublic, gate.NetworkTailscale:
	default:
		return GateConfig{}, fmt.Errorf("%s: network %q must be public or tailscale", p, c.Network)
	}
	return c, nil
}
