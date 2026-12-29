package cmd

import (
	"os"
	"os/signal"

	"github.com/Pilan-AI/mnemo/internal/mcpproxy"
	"github.com/spf13/cobra"
)

var proxyCmd = &cobra.Command{
	Use:          "proxy -- <command> [args...]",
	Short:        "Keep a remote mnemo MCP connection open across disconnects",
	Args:         cobra.MinimumNArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer cancel()
		return mcpproxy.Run(ctx, os.Stdin, cmd.OutOrStdout(), cmd.ErrOrStderr(), args)
	},
}

func init() {
	rootCmd.AddCommand(proxyCmd)
}
