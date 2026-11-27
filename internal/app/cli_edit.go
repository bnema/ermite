// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite/internal/adapters/client"
	"github.com/spf13/cobra"
)

// readTextFile accepts files and stdin only, with the same 1 MiB text limit.
func readTextFile(cmd *cobra.Command, path string) (string, error) {
	r := cmd.InOrStdin()
	if path != "-" {
		f, err := os.Open(path) //nolint:gosec // a path supplied by the user
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	data, err := io.ReadAll(io.LimitReader(r, (1<<20)+1))
	if err != nil {
		return "", err
	}
	if len(data) > 1<<20 {
		return "", fmt.Errorf("text file exceeds the 1 MiB limit")
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}

func addEditTextFlag(cmd *cobra.Command, field string) *string {
	flag := field + "-file"
	path := cmd.Flags().String(flag, "", "read the replacement "+field+" from this file, or - for standard input")
	_ = cmd.MarkFlagFilename(flag)
	return path
}

func readEditText(cmd *cobra.Command, flag, path string) (*string, error) {
	if !cmd.Flags().Changed(flag) {
		return nil, nil
	}
	text, err := readTextFile(cmd, path)
	if err != nil {
		return nil, fmt.Errorf("read --%s: %w", flag, err)
	}
	return &text, nil
}

func newIssueEditCmd(env *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use: "edit <repo> <number>", Short: "Edit an issue",
		Long: `Edit the title and/or body of an issue. Only supplied fields change.
The title is one line of at most 120 characters. Read the body from a file only;
--body-file - reads standard input (at most 1 MiB). An empty file clears the body.
At least one flag is required. Prints a confirmation, then the full web URL.
Needs the issue:write scope.
JSON: an issue (see ` + "`ermite issue --help`).",
		Args: cobra.ExactArgs(2), ValidArgsFunction: completeIssueRepoThenNumber(env),
	}
	title := cmd.Flags().String("title", "", "replacement title")
	path := addEditTextFlag(cmd, "body")
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		hasTitle := cmd.Flags().Changed("title")
		if !hasTitle && !cmd.Flags().Changed("body-file") {
			return fmt.Errorf("at least one of --title or --body-file is required")
		}
		n, err := parseNumber(args[1])
		if err != nil {
			return err
		}
		body, err := readEditText(cmd, "body-file", *path)
		if err != nil {
			return err
		}
		c, err := env.client(cmd)
		if err != nil {
			return err
		}
		ctx := env.ctx(cmd)
		if err := requireFeature(ctx, c, client.FeatureIssueEdit, "cannot edit issues"); err != nil {
			return err
		}
		req := &ermite.EditIssueRequest{Repo: args[0], Number: n, Body: body}
		if hasTitle {
			req.Title = title
		}
		res, err := c.Issues().EditIssue(ctx, req)
		if err != nil {
			return c.Describe(err)
		}
		return outputIssue(cmd, res.GetIssue(), *asJSON, "Edited", c.URL())
	}
	return cmd
}

func newMREditCmd(env *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use: "edit <repo> <number>", Short: "Edit a merge request",
		Long: `Edit the title, description and/or target branch of a merge request. Only supplied fields change.
Changing the target requires an open merge request and cancels auto-merge if armed.
The title is one line of at most 120 characters. Read the description from a file only;
--description-file - reads standard input (at most 1 MiB). An empty file clears the description.
At least one flag is required. Prints a confirmation, then the full web URL.
Needs the mr:write scope.
JSON: a merge request (see ` + "`ermite mr --help`).",
		Args: cobra.ExactArgs(2), ValidArgsFunction: completeMRRepoThenNumber(env),
	}
	title := cmd.Flags().String("title", "", "replacement title")
	path := addEditTextFlag(cmd, "description")
	target := cmd.Flags().String("target", "", "replacement target branch (changing it requires an open merge request)")
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		hasTitle, hasTarget := cmd.Flags().Changed("title"), cmd.Flags().Changed("target")
		if !hasTitle && !cmd.Flags().Changed("description-file") && !hasTarget {
			return fmt.Errorf("at least one of --title, --description-file or --target is required")
		}
		n, err := parseNumber(args[1])
		if err != nil {
			return err
		}
		desc, err := readEditText(cmd, "description-file", *path)
		if err != nil {
			return err
		}
		c, err := env.client(cmd)
		if err != nil {
			return err
		}
		ctx := env.ctx(cmd)
		if err := requireMREditFeatures(ctx, c, hasTarget); err != nil {
			return err
		}
		req := &ermite.EditMergeRequestRequest{Repo: args[0], Number: n, Description: desc}
		if hasTitle {
			req.Title = title
		}
		if hasTarget {
			req.TargetBranch = target
		}
		res, err := c.MergeRequests().EditMergeRequest(ctx, req)
		if err != nil {
			return c.Describe(err)
		}
		return outputMR(cmd, res.GetMergeRequest(), *asJSON, "Edited", c.URL())
	}
	return cmd
}

func requireMREditFeatures(ctx context.Context, c *client.Client, retarget bool) error {
	res, err := c.Server().GetVersion(ctx, &ermite.GetVersionRequest{})
	if err != nil {
		return c.Describe(err)
	}
	if !slices.Contains(res.GetFeatures(), client.FeatureMREdit) {
		return fmt.Errorf("the server does not support %s, so it cannot edit merge requests (upgrade the server, see `ermite version`)", client.FeatureMREdit)
	}
	if retarget && !slices.Contains(res.GetFeatures(), client.FeatureMRRetarget) {
		return fmt.Errorf("the server does not support %s, so it cannot change the target of merge requests (upgrade the server, see `ermite version`)", client.FeatureMRRetarget)
	}
	return nil
}
