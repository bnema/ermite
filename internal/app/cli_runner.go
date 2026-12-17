// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite/internal/adapters/client"
)

type jsonRunner struct {
	ID           string      `json:"id"`
	Name         string      `json:"name"`
	Labels       []string    `json:"labels"`
	Isolation    string      `json:"isolation" help:"vm, container-rootless, container-sysbox or container-privileged"`
	Version      string      `json:"version"`
	Arch         string      `json:"arch"`
	Os           string      `json:"os"`
	RegisteredAt jsonInstant `json:"registered_at"`
	LastSeen     jsonInstant `json:"last_seen" help:"null if never seen"`
	Busy         bool        `json:"busy"`
	Online       bool        `json:"online" help:"the server heard from it within 2 minutes by its own clock; older servers report false for all runners"`
	Priority     int32       `json:"priority" help:"-100 to 100, 0 by default; higher wins among eligible runners; 0 on servers without ci.runners.priority"`
}

func toJSONRunner(r *ermite.Runner) jsonRunner {
	labels := r.GetLabels()
	if labels == nil {
		labels = []string{}
	}
	return jsonRunner{
		ID: r.GetId(), Name: r.GetName(), Labels: labels, Isolation: isolationText(r.GetIsolation()), Version: r.GetVersion(),
		Arch: r.GetArch(), Os: r.GetOs(), RegisteredAt: jsonTime(r.GetRegisteredAt()), LastSeen: jsonTime(r.GetLastSeen()), Busy: r.GetBusy(), Online: r.GetOnline(),
		Priority: r.GetPriority(),
	}
}

func newRunnerCmd(env *cliEnv) *cobra.Command {
	runner := &cobra.Command{
		Use:   "runner",
		Short: "List, edit and remove CI runners",
		Long:  "Manage remote CI runners. Runners self-register with a token from `ermite token create --preset runner`. Access needs runner:register on a token without repository limits.",
	}
	runner.AddCommand(newRunnerListCmd(env), newRunnerEditCmd(env), newRunnerRemoveCmd(env))
	return runner
}

func newRunnerListCmd(env *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List registered runners",
		Long:  "List registered runners by name.\n" + jsonFieldsHelp("a runner", jsonRunner{}) + " --json prints an array.",
		Args:  cobra.NoArgs,
	}
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		c, err := env.client(cmd)
		if err != nil {
			return err
		}
		ctx := env.ctx(cmd)
		runners, err := collect(ctx, func(token string) ([]*ermite.Runner, string, error) {
			res, err := c.Runs().ListRunners(ctx, &ermite.ListRunnersRequest{PageToken: token})
			if err != nil {
				return nil, "", err
			}
			return res.GetRunners(), res.GetNextPageToken(), nil
		})
		if err != nil {
			return err
		}
		if *asJSON {
			out := make([]jsonRunner, 0, len(runners))
			for _, r := range runners {
				out = append(out, toJSONRunner(r))
			}
			return writeJSON(cmd.OutOrStdout(), out)
		}
		if len(runners) == 0 {
			noticef(cmd, "no runners: register one with `ermite-runner register`")
			return nil
		}
		rows := make([][]string, 0, len(runners))
		for _, r := range runners {
			state := "offline"
			if r.GetOnline() {
				state = "online"
				if r.GetBusy() {
					state = "busy"
				}
			}
			rows = append(rows, []string{
				r.GetId(), r.GetName(), state, strconv.Itoa(int(r.GetPriority())), isolationText(r.GetIsolation()), r.GetVersion(),
				strings.Join(r.GetLabels(), ","), shortTime(r.GetLastSeen(), "never"),
			})
		}
		return table(cmd.OutOrStdout(), []string{"ID", "NAME", "STATE", "PRIORITY", "ISOLATION", "VERSION", "LABELS", "LAST SEEN"}, rows)
	}
	return cmd
}

// completeRunnerID completes the runner id, the only argument.
func completeRunnerID(env *cliEnv) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		out := complete(env, cmd, prefix, func(ctx context.Context, c *client.Client) ([]*ermite.Runner, error) {
			res, err := c.Runs().ListRunners(ctx, &ermite.ListRunnersRequest{})
			if err != nil {
				return nil, err
			}
			return res.GetRunners(), nil
		}, func(r *ermite.Runner) (string, string) { return r.GetId(), r.GetName() })
		return out, cobra.ShellCompDirectiveNoFileComp
	}
}

// noRunner names the id of a not_found answer, and describes other errors.
func noRunner(c *client.Client, id string, err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) && ce.Code() == connect.CodeNotFound {
		return fmt.Errorf("no runner has the id %q", id)
	}
	return c.Describe(err)
}

func newRunnerEditCmd(env *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "edit <runner id>",
		Short: "Change the settings of a runner",
		Long: "Change the settings of a runner. Only supplied flags change; at least one is required. " +
			"--priority is from -100 to 100, 0 by default. A queued job goes to the eligible runner with the highest priority: " +
			"one that polls with a free slot and matches the job's labels and kinds. A lower-priority runner gets the job " +
			"when no eligible higher-priority runner polled recently, or once the job has waited the grace period (30 s by default). " +
			"Prints a confirmation. Needs the ci.runners.priority server feature.\n" +
			"JSON: a runner (see `ermite runner list --help`).",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeRunnerID(env),
	}
	priority := cmd.Flags().Int32("priority", 0, "scheduling priority, -100 to 100; higher wins")
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !cmd.Flags().Changed("priority") {
			return fmt.Errorf("nothing to change: pass --priority")
		}
		if *priority < -100 || *priority > 100 {
			return fmt.Errorf("--priority must be between -100 and 100, not %d", *priority)
		}
		c, err := env.client(cmd)
		if err != nil {
			return err
		}
		ctx := env.ctx(cmd)
		if err := requireFeature(ctx, c, client.FeatureCIRunnersPriority, "cannot change runner priorities (runner edit --priority)"); err != nil {
			return err
		}
		res, err := c.Runs().UpdateRunner(ctx, &ermite.UpdateRunnerRequest{RunnerId: args[0], Priority: priority})
		if err != nil {
			return noRunner(c, args[0], err)
		}
		r := res.GetRunner()
		if *asJSON {
			return writeJSON(cmd.OutOrStdout(), toJSONRunner(r))
		}
		noticef(cmd, "runner %s (%s) priority %d", clean(r.GetId()), clean(r.GetName()), r.GetPriority())
		return nil
	}
	return cmd
}

func newRunnerRemoveCmd(env *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:               "remove <runner id>",
		Short:             "Remove a runner",
		Long:              "Remove a runner. The server immediately revokes its token and stops assigning jobs. Its running job continues until completion or lost-runner failure when heartbeats stop.",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeRunnerID(env),
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		c, err := env.client(cmd)
		if err != nil {
			return err
		}
		if _, err := c.Runs().RemoveRunner(env.ctx(cmd), &ermite.RemoveRunnerRequest{RunnerId: args[0]}); err != nil {
			var ce *connect.Error
			if errors.As(err, &ce) && ce.Code() == connect.CodeNotFound {
				return fmt.Errorf("no runner has the id %q", args[0])
			}
			return err
		}
		noticef(cmd, "runner %s removed", args[0])
		return nil
	}
	return cmd
}
