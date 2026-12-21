// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"github.com/spf13/cobra"

	"bnema.dev/ermite/internal/adapters/gitpush"
)

// newMirrorDialCmd is the hidden SSH ProxyCommand helper invoked by gitpush
// to resolve and dial mirror targets while blocking private and loopback IPs.
func newMirrorDialCmd() *cobra.Command {
	return &cobra.Command{
		Use:           "mirror-dial <host> <port>",
		Short:         "Dial an SSH mirror target with SSRF protection (called by ssh, not by users)",
		Hidden:        true,
		Args:          cobra.ExactArgs(2),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return gitpush.RunMirrorDial(cmd.Context(), args[0], args[1], cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}
