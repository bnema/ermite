// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"errors"

	"github.com/spf13/cobra"

	"bnema.dev/ermite-api/gen/ermite"
)

func newDepsGenerateCmd(env *cliEnv) *cobra.Command {
	var command string
	var paths []string
	var clearSetting bool
	cmd := &cobra.Command{
		Use:   "generate <repo> (--cmd COMMAND --paths GLOB [--paths GLOB ...] | --clear)",
		Short: "Set or clear the repository's dependency generator (owner only)",
		Long:  "Set or clear the repository's dependency generator (owner only). Requires deps.generate.\n" + jsonFieldsHelp("the response", struct{}{}),
		Args:  cobra.ExactArgs(1),
	}
	cmd.Flags().StringVar(&command, "cmd", "", "shell command to run (do not include credentials)")
	cmd.Flags().StringArrayVar(&paths, "paths", nil, "allowed repository-relative glob (repeatable)")
	cmd.Flags().BoolVar(&clearSetting, "clear", false, "remove the generator setting")
	cmd.MarkFlagsMutuallyExclusive("clear", "cmd")
	cmd.MarkFlagsMutuallyExclusive("clear", "paths")
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		req := &ermite.SetDependencyGenerateRequest{Repo: args[0]}
		if !clearSetting {
			if command == "" || len(paths) == 0 {
				return errors.New("provide --cmd and at least one --paths, or use --clear")
			}
			req.Generate = &ermite.DependencyGenerate{Command: command, Paths: paths}
		}
		c, err := env.client(cmd)
		if err != nil {
			return err
		}
		ctx := env.ctx(cmd)
		if err := requireFeature(ctx, c, "deps.generate", "cannot configure dependency generators"); err != nil {
			return err
		}
		if _, err := c.Deps().SetDependencyGenerate(ctx, req); err != nil {
			return c.Describe(err)
		}
		if *asJSON {
			return writeJSON(cmd.OutOrStdout(), struct{}{})
		}
		noticef(cmd, "dependency generator updated: %s", clean(args[0]))
		return nil
	}
	return cmd
}
