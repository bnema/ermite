// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite-api/gen/ermite"
)

// The RunService calls of the `run` and `runner` commands answer with empty
// results: these tests look at which address and token reach the server, not
// at the output.
func (f *fakeAPI) ListRuns(ctx context.Context, r *ermite.ListRunsRequest) (*ermite.ListRunsResponse, error) {
	return respond(ctx, f, "ListRuns", r, func(*ermite.ListRunsRequest) (*ermite.ListRunsResponse, error) {
		return &ermite.ListRunsResponse{}, nil
	})
}

func (f *fakeAPI) CancelRun(ctx context.Context, r *ermite.CancelRunRequest) (*ermite.CancelRunResponse, error) {
	return respond(ctx, f, "CancelRun", r, func(*ermite.CancelRunRequest) (*ermite.CancelRunResponse, error) {
		return &ermite.CancelRunResponse{}, nil
	})
}

func (f *fakeAPI) RerunRun(ctx context.Context, r *ermite.RerunRunRequest) (*ermite.RerunRunResponse, error) {
	return respond(ctx, f, "RerunRun", r, func(*ermite.RerunRunRequest) (*ermite.RerunRunResponse, error) {
		return &ermite.RerunRunResponse{}, nil
	})
}

func (f *fakeAPI) ListRunners(ctx context.Context, r *ermite.ListRunnersRequest) (*ermite.ListRunnersResponse, error) {
	return respond(ctx, f, "ListRunners", r, func(*ermite.ListRunnersRequest) (*ermite.ListRunnersResponse, error) {
		if f.runners != nil {
			return &ermite.ListRunnersResponse{Runners: f.runners}, nil
		}
		return &ermite.ListRunnersResponse{Runners: []*ermite.Runner{{Id: "r1", Name: "alpha"}}}, nil
	})
}

// UpdateRunner answers the runner r1 with the priority asked, and not_found
// for any other id.
func (f *fakeAPI) UpdateRunner(ctx context.Context, r *ermite.UpdateRunnerRequest) (*ermite.UpdateRunnerResponse, error) {
	return respond(ctx, f, "UpdateRunner", r, func(r *ermite.UpdateRunnerRequest) (*ermite.UpdateRunnerResponse, error) {
		if r.GetRunnerId() != "r1" {
			return nil, connect.NewError(connect.CodeNotFound, "no such runner")
		}
		return &ermite.UpdateRunnerResponse{Runner: &ermite.Runner{Id: "r1", Name: "alpha", Priority: r.GetPriority(), Paused: r.GetPaused(), Labels: r.GetLabels()}}, nil
	})
}

func (f *fakeAPI) RemoveRunner(ctx context.Context, r *ermite.RemoveRunnerRequest) (*ermite.RemoveRunnerResponse, error) {
	return respond(ctx, f, "RemoveRunner", r, func(*ermite.RemoveRunnerRequest) (*ermite.RemoveRunnerResponse, error) {
		return &ermite.RemoveRunnerResponse{}, nil
	})
}

// The `run` and `runner` commands read the server address and the token like
// every other remote command: the config file (url, token.cmd), with
// ERMITE_URL / ERMITE_TOKEN winning, and token.cmd run once and only for the
// file's own url.
func TestCIcommandsUseTheConfigFile(t *testing.T) {
	commands := map[string][]string{
		"run list":      {"run", "list", "proj"},
		"run cancel":    {"run", "cancel", "proj", "1"},
		"run rerun":     {"run", "rerun", "proj", "1"},
		"runner list":   {"runner", "list"},
		"runner remove": {"runner", "remove", "r1"},
	}
	for name, args := range commands {
		t.Run(name, func(t *testing.T) {
			f := &fakeAPI{}
			url := f.serve(t)

			// url and token.cmd from the file
			env := testEnv(t, nil)
			writeConfigFile(t, env, "url = "+url+"\ntoken.cmd = get-token\n", 0o600)
			ran := tokenCmdStub(env, "ermite_cmd\n", nil)
			runCLIWith(t, env, "", args...).ok(t)
			assert.Equal(t, "Bearer ermite_cmd", lastAuth(f))
			assert.Len(t, *ran, 1)

			// ERMITE_TOKEN wins and token.cmd stays idle
			env = testEnv(t, map[string]string{"ERMITE_TOKEN": "ermite_env"})
			writeConfigFile(t, env, "url = "+url+"\ntoken.cmd = get-token\n", 0o600)
			ran = tokenCmdStub(env, "ermite_cmd", nil)
			runCLIWith(t, env, "", args...).ok(t)
			assert.Equal(t, "Bearer ermite_env", lastAuth(f))
			assert.Empty(t, *ran)

			// another ERMITE_URL never receives the file's token
			other := &fakeAPI{}
			env = testEnv(t, map[string]string{"ERMITE_URL": other.serve(t)})
			writeConfigFile(t, env, "url = "+url+"\ntoken.cmd = get-token\n", 0o600)
			ran = tokenCmdStub(env, "ermite_cmd", nil)
			runCLIWith(t, env, "", args...).ok(t)
			assert.Empty(t, lastAuth(other))
			assert.Empty(t, *ran)
		})
	}
}

// Completing a repository name for `run` or a runner id for `runner remove`
// must not run token.cmd: it may prompt, and a completion script cannot answer.
func TestCICompletionNeverRunsTokenCmd(t *testing.T) {
	f := &fakeAPI{listRepos: func(*ermite.ListReposRequest) (*ermite.ListReposResponse, error) {
		return &ermite.ListReposResponse{Repos: []*ermite.Repo{repoAlpha}}, nil
	}}
	url := f.serve(t)
	for name, args := range map[string][]string{
		"run list":      {"__complete", "run", "list", ""},
		"run cancel":    {"__complete", "run", "cancel", ""},
		"runner remove": {"__complete", "runner", "remove", ""},
		"runner edit":   {"__complete", "runner", "edit", ""},
	} {
		t.Run(name, func(t *testing.T) {
			env := testEnv(t, nil)
			writeConfigFile(t, env, "url = "+url+"\ntoken.cmd = get-token\n", 0o600)
			ran := tokenCmdStub(env, "ermite_cmd", nil)
			runCLIWith(t, env, "", args...).ok(t)
			assert.Empty(t, *ran)
			assert.Empty(t, lastAuth(f))
		})
	}
}

// The CLI shows what the server decided: it never compares last_seen with its
// own clock.
func TestRunnerListShowsTheServersVerdict(t *testing.T) {
	f := &fakeAPI{}
	f.runners = []*ermite.Runner{
		{Id: "r1", Name: "up", Version: "v2", Online: true},
		{Id: "r2", Name: "busy", Online: true, Busy: true},
		{Id: "r3", Name: "down"},
	}
	env := testEnv(t, map[string]string{"ERMITE_URL": f.serve(t), "ERMITE_TOKEN": "ermite_x"})
	env.now = func() time.Time { return time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC) } // a clock that is far off
	out := runCLIWith(t, env, "", "runner", "list").ok(t).stdout
	state := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n")[1:] {
		fields := strings.Fields(line)
		state[fields[1]] = fields[2]
	}
	assert.Equal(t, map[string]string{"up": "online", "busy": "busy", "down": "offline"}, state, out)

	js := runCLIWith(t, env, "", "runner", "list", "--json").ok(t).stdout
	assert.Contains(t, js, `"online": true`)
}

func TestRunnerListShowsThePriority(t *testing.T) {
	f := &fakeAPI{runners: []*ermite.Runner{{Id: "r1", Name: "fast", Priority: 10}, {Id: "r2", Name: "slow", Priority: -5}}}
	env := testEnv(t, map[string]string{"ERMITE_URL": f.serve(t), "ERMITE_TOKEN": "ermite_x"})
	lines := strings.Split(strings.TrimSpace(runCLIWith(t, env, "", "runner", "list").ok(t).stdout), "\n")
	assert.Equal(t, []string{"ID", "NAME", "STATE", "PRIORITY"}, strings.Fields(lines[0])[:4])
	assert.Equal(t, []string{"r1", "fast", "offline", "10"}, strings.Fields(lines[1])[:4])
	assert.Equal(t, []string{"r2", "slow", "offline", "-5"}, strings.Fields(lines[2])[:4])

	js := runCLIWith(t, env, "", "runner", "list", "--json").ok(t).stdout
	assert.Contains(t, js, `"priority": 10`)
	assert.Contains(t, js, `"priority": -5`)
}

// `runner edit --priority` checks the feature, sends the priority, even 0, and
// confirms on stderr or prints the runner with --json.
func TestRunnerEditPriority(t *testing.T) {
	f := versionFake("ci.runners", "ci.runners.priority")
	env := testEnv(t, map[string]string{"ERMITE_URL": f.serve(t), "ERMITE_TOKEN": "ermite_x"})

	res := runCLIWith(t, env, "", "runner", "edit", "r1", "--priority", "10").ok(t)
	assert.Equal(t, "ermite: runner r1 (alpha) priority 10\n", res.stderr)
	assert.Empty(t, res.stdout)
	req := lastRequest[ermite.UpdateRunnerRequest](t, f, "UpdateRunner")
	assert.Equal(t, "r1", req.GetRunnerId())
	require.NotNil(t, req.Priority)
	assert.EqualValues(t, 10, req.GetPriority())

	runCLIWith(t, env, "", "runner", "edit", "r1", "--priority", "0").ok(t)
	req = lastRequest[ermite.UpdateRunnerRequest](t, f, "UpdateRunner")
	require.NotNil(t, req.Priority, "0 is a value, not unset")

	js := runCLIWith(t, env, "", "runner", "edit", "r1", "--priority=-100", "--json").ok(t).stdout
	assert.Contains(t, js, `"priority": -100`)
	assert.Contains(t, js, `"id": "r1"`)

	res = runCLIWith(t, env, "", "runner", "edit", "gone", "--priority", "1")
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), `no runner has the id or name "gone"`)
}

func TestRunnerEditRefusals(t *testing.T) {
	f := versionFake("ci.runners")
	env := testEnv(t, map[string]string{"ERMITE_URL": f.serve(t), "ERMITE_TOKEN": "ermite_x"})
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no flag":     {[]string{"runner", "edit", "r1"}, "nothing to change: pass --priority"},
		"above range": {[]string{"runner", "edit", "r1", "--priority", "101"}, "--priority must be between -100 and 100"},
		"below range": {[]string{"runner", "edit", "r1", "--priority=-101"}, "--priority must be between -100 and 100"},
		"old server":  {[]string{"runner", "edit", "r1", "--priority", "1"}, "does not support ci.runners.priority"},
	} {
		t.Run(name, func(t *testing.T) {
			res := runCLIWith(t, env, "", tc.args...)
			require.Error(t, res.err)
			assert.Contains(t, res.err.Error(), tc.want)
		})
	}
	calls, _ := f.snapshot()
	assert.NotContains(t, calls, "UpdateRunner")
}

func TestRunnerShowPauseResumeAndLabels(t *testing.T) {
	f := versionFake("ci.runners", "ci.runners.priority", "ci.runners.manage")
	f.runners = []*ermite.Runner{
		{Id: "r1", Name: "alpha", Online: true, Priority: 5, Paused: false, Labels: []string{"linux", "self-hosted", "x64"}, Os: "linux", Arch: "x64", Version: "v0.12.0"},
	}
	env := testEnv(t, map[string]string{"ERMITE_URL": f.serve(t), "ERMITE_TOKEN": "ermite_x"})

	show := runCLIWith(t, env, "", "runner", "show", "alpha").ok(t).stdout
	assert.Contains(t, show, "r1")
	assert.Contains(t, show, "alpha")
	assert.Contains(t, show, "online")

	res := runCLIWith(t, env, "", "runner", "pause", "alpha").ok(t)
	assert.Equal(t, "ermite: runner r1 (alpha) paused\n", res.stderr)
	req := lastRequest[ermite.UpdateRunnerRequest](t, f, "UpdateRunner")
	assert.Equal(t, "r1", req.GetRunnerId())
	require.NotNil(t, req.Paused)
	assert.True(t, req.GetPaused())

	res = runCLIWith(t, env, "", "runner", "resume", "r1").ok(t)
	assert.Equal(t, "ermite: runner r1 (alpha) resumed\n", res.stderr)
	req = lastRequest[ermite.UpdateRunnerRequest](t, f, "UpdateRunner")
	require.NotNil(t, req.Paused)
	assert.False(t, req.GetPaused())

	res = runCLIWith(t, env, "", "runner", "edit", "alpha", "--labels", "gpu,fast").ok(t)
	assert.Contains(t, res.stderr, "labels gpu,fast")
	req = lastRequest[ermite.UpdateRunnerRequest](t, f, "UpdateRunner")
	assert.Equal(t, "r1", req.GetRunnerId())
	assert.True(t, req.GetSetLabels())
	assert.Equal(t, []string{"gpu", "fast"}, req.GetLabels())

	// Clear custom labels with --labels "" and combine --priority + --labels by name.
	runCLIWith(t, env, "", "runner", "edit", "ALPHA", "--labels", "").ok(t)
	req = lastRequest[ermite.UpdateRunnerRequest](t, f, "UpdateRunner")
	assert.Equal(t, "r1", req.GetRunnerId())
	assert.True(t, req.GetSetLabels())
	assert.Empty(t, req.GetLabels())

	res = runCLIWith(t, env, "", "runner", "edit", "alpha", "--priority", "5", "--labels", "gpu").ok(t)
	assert.Contains(t, res.stderr, "priority 5, labels gpu")

	// Old server without ci.runners.manage refuses pause/resume/edit --labels.
	old := versionFake("ci.runners", "ci.runners.priority")
	oldEnv := testEnv(t, map[string]string{"ERMITE_URL": old.serve(t), "ERMITE_TOKEN": "ermite_x"})
	for _, args := range [][]string{
		{"runner", "pause", "r1"},
		{"runner", "resume", "r1"},
		{"runner", "edit", "r1", "--labels", "gpu"},
	} {
		err := runCLIWith(t, oldEnv, "", args...).err
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not support ci.runners.manage")
	}
}
