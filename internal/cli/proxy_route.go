package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/yoho-build/yoho/internal/proxy"
)

func proxyRouteCmd(g *globals) *cobra.Command {
	c := &cobra.Command{
		Use:   "route",
		Short: "Manage one Proxy route",
	}
	c.AddCommand(&cobra.Command{
		Use:   "rm <name>",
		Short: "Remove one Proxy route by its name",
		Long: `Remove one route from the Proxy that is running on each Server.

The live kind decides the driver: kamal-proxy remove, or a Caddy generation
commit. Traffic for that hostname stops until another route claims it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := g.load(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			hosts, closeHosts, err := a.connect(ctx)
			if err != nil {
				return err
			}
			defer closeHosts()
			for _, h := range hosts {
				step := a.ui.Step(h.Name, "Remove Proxy route %s", args[0])
				if err := proxy.RemoveRoute(ctx, h.Host, args[0]); err != nil {
					step.Fail(err, "the route name is the one `yoho proxy status` prints; a switch in progress must finish or be aborted with `yoho proxy switch --abort`")
					return &silentError{err}
				}
				step.Done()
			}
			fmt.Fprintln(cmd.OutOrStdout(), "removed "+args[0])
			return nil
		},
	})
	return c
}
