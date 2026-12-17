// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite-api/gen/ermite"
)

var depsAlphaUpdates = []*ermite.DependencyUpdate{
	{Ecosystem: "gomod", Name: "golang.org/x/text", Directory: "tools", Current: "v0.20.0", Latest: "v0.21.0", Kind: ermite.DependencyUpdate_KIND_MINOR, New: true},
	{Ecosystem: "github-actions", Name: "actions/checkout", Current: "v4", Latest: "v5", Kind: ermite.DependencyUpdate_KIND_MAJOR},
}

var depsAlpha = &ermite.RepoDependencyUpdates{
	Repo: "alpha", CheckedAt: ts("2026-03-04T05:06:07Z"), AutoOpen: true,
	Batches: []*ermite.DependencyBatch{{Updates: depsAlphaUpdates, State: ermite.RepoDependencyUpdates_STATE_IDLE}},
}

// depsAlphaLegacy is depsAlpha as a server without batches sends it.
//
//nolint:staticcheck // checks the deprecated base fields older servers send
var depsAlphaLegacy = &ermite.RepoDependencyUpdates{
	Repo: "alpha", CheckedAt: ts("2026-03-04T05:06:07Z"), State: ermite.RepoDependencyUpdates_STATE_IDLE, Updates: depsAlphaUpdates,
}

func TestDepsListTableAndJSON(t *testing.T) {
	f := &fakeAPI{listDeps: func(r *ermite.ListDependencyUpdatesRequest) (*ermite.ListDependencyUpdatesResponse, error) {
		return &ermite.ListDependencyUpdatesResponse{Repos: []*ermite.RepoDependencyUpdates{depsAlpha}}, nil
	}}
	res := runCLI(t, envFor(f.serve(t)), "", "deps", "list", "--repo", "alpha").ok(t)
	assert.Contains(t, res.stdout, "alpha  base   golang.org/x/text  v0.20.0  v0.21.0  minor  new  idle   -")
	_, reqs := f.snapshot()
	assert.Equal(t, "alpha", reqs[0].(*ermite.ListDependencyUpdatesRequest).GetRepo())

	res = runCLI(t, envFor(f.serve(t)), "", "deps", "list", "--json").ok(t)
	updates := `[
		{"ecosystem":"gomod","name":"golang.org/x/text","directory":"tools","current":"v0.20.0","latest":"v0.21.0","kind":"minor","new":true,"new_name":""},
		{"ecosystem":"github-actions","name":"actions/checkout","directory":"","current":"v4","latest":"v5","kind":"major","new":false,"new_name":""}]`
	assert.JSONEq(t, `[{"repo":"alpha","updates":`+updates+`,
		"checked_at":"2026-03-04T05:06:07Z","snoozed_until":null,"merge_request_number":0,"state":"idle","error":"","run_id":0,
		"batches":[{"key":"","updates":`+updates+`,"state":"idle","error":"","run_id":0,"merge_request_number":0,"outdated":false,
			"adopted":false,"queue_position":0,"branch":"","repro":[]}],
		"auto_open":true,"split_out":[]}]`, res.stdout)
	_, reqs = f.snapshot()
	assert.Nil(t, reqs[1].(*ermite.ListDependencyUpdatesRequest).Repo, "no filter without --repo")
}

func TestDepsListShowsTheRun(t *testing.T) {
	failed := &ermite.RepoDependencyUpdates{
		Repo: "beta", AutoOpen: true, Batches: []*ermite.DependencyBatch{{
			State: ermite.RepoDependencyUpdates_STATE_FAILED, Error: "the run ended: failure", RunId: 12,
			Updates: []*ermite.DependencyUpdate{{Name: "x/y", Current: "v1", Latest: "v2", Kind: ermite.DependencyUpdate_KIND_MAJOR}},
		}},
	}
	f := &fakeAPI{
		listDeps: func(*ermite.ListDependencyUpdatesRequest) (*ermite.ListDependencyUpdatesResponse, error) {
			return &ermite.ListDependencyUpdatesResponse{Repos: []*ermite.RepoDependencyUpdates{failed}}, nil
		},
		checkDeps: func(*ermite.CheckDependenciesRequest) (*ermite.CheckDependenciesResponse, error) {
			return &ermite.CheckDependenciesResponse{Updates: failed}, nil
		},
	}
	res := runCLI(t, envFor(f.serve(t)), "", "deps", "list").ok(t)
	assert.Regexp(t, `beta\s+base\s+x/y\s+v1\s+v2\s+major\s+failed\s+12\n`, res.stdout)

	res = runCLI(t, envFor(f.serve(t)), "", "deps", "list", "--json").ok(t)
	assert.Contains(t, res.stdout, `"run_id": 12`)

	res = runCLI(t, envFor(f.serve(t)), "", "deps", "check", "beta").ok(t)
	assert.Regexp(t, `run\s+12\n`, res.stdout)
	assert.NotContains(t, res.stdout, "#12")
	assert.Contains(t, res.stdout, "ermite run view beta 12 --log")
}

func TestDepsCheck(t *testing.T) {
	f := &fakeAPI{checkDeps: func(r *ermite.CheckDependenciesRequest) (*ermite.CheckDependenciesResponse, error) {
		return &ermite.CheckDependenciesResponse{Updates: depsAlpha}, nil
	}}
	res := runCLI(t, envFor(f.serve(t)), "", "deps", "check", "alpha", "--json").ok(t)
	assert.Contains(t, res.stdout, `"latest": "v0.21.0"`)
	res = runCLI(t, envFor(f.serve(t)), "", "deps", "check", "alpha").ok(t)
	assert.Contains(t, res.stdout, "state")
	assert.Contains(t, res.stdout, "golang.org/x/text")
	require.Error(t, runCLI(t, envFor(f.serve(t)), "", "deps", "check").err)
}

func TestDepsOpenAndIgnoreSendTheListedVersions(t *testing.T) {
	want := []*ermite.DependencyVersion{
		{Ecosystem: "gomod", Directory: "tools", Name: "golang.org/x/text", Version: "v0.21.0"},
		{Ecosystem: "github-actions", Name: "actions/checkout", Version: "v5"},
	}
	f := &fakeAPI{
		listDeps: func(*ermite.ListDependencyUpdatesRequest) (*ermite.ListDependencyUpdatesResponse, error) {
			return &ermite.ListDependencyUpdatesResponse{Repos: []*ermite.RepoDependencyUpdates{depsAlpha}}, nil
		},
		openDeps: func(*ermite.OpenDependencyUpdatesRequest) (*ermite.OpenDependencyUpdatesResponse, error) {
			return &ermite.OpenDependencyUpdatesResponse{Updates: depsAlpha}, nil
		},
		ignoreDeps: func(*ermite.IgnoreDependencyUpdatesRequest) (*ermite.IgnoreDependencyUpdatesResponse, error) {
			return &ermite.IgnoreDependencyUpdatesResponse{Updates: &ermite.RepoDependencyUpdates{Repo: "alpha"}}, nil
		},
	}
	url := f.serve(t)
	res := runCLI(t, envFor(url), "", "deps", "open", "alpha").ok(t)
	assert.Equal(t, "ermite: open: alpha\n", res.stderr)
	res = runCLI(t, envFor(url), "", "deps", "ignore", "alpha", "--json").ok(t)
	assert.Contains(t, res.stdout, `"repo": "alpha"`)

	calls, reqs := f.snapshot()
	require.Equal(t, []string{"ListDependencyUpdates", "OpenDependencyUpdates", "ListDependencyUpdates", "IgnoreDependencyUpdates"}, calls)
	assert.Equal(t, "alpha", reqs[0].(*ermite.ListDependencyUpdatesRequest).GetRepo())
	open := reqs[1].(*ermite.OpenDependencyUpdatesRequest)
	require.Len(t, open.ExpectedVersions, 2)
	for i, w := range want {
		assert.Equal(t, w.Ecosystem, open.ExpectedVersions[i].Ecosystem)
		assert.Equal(t, w.Directory, open.ExpectedVersions[i].Directory)
		assert.Equal(t, w.Name, open.ExpectedVersions[i].Name)
		assert.Equal(t, w.Version, open.ExpectedVersions[i].Version)
	}
	assert.Len(t, reqs[3].(*ermite.IgnoreDependencyUpdatesRequest).ExpectedVersions, 2)
}

func TestDepsActionWithoutPendingUpdates(t *testing.T) {
	generatorOnly := &ermite.RepoDependencyUpdates{
		Repo: "alpha", Generate: &ermite.DependencyGenerate{Command: "make generate", Paths: []string{"docs/*.md"}},
		Batches: []*ermite.DependencyBatch{{}},
	}
	for _, tc := range []struct {
		name  string
		repos []*ermite.RepoDependencyUpdates
	}{
		{name: "absent"},
		{name: "generator only", repos: []*ermite.RepoDependencyUpdates{generatorOnly}},
	} {
		for _, action := range []string{"open", "ignore"} {
			t.Run(tc.name+"/"+action, func(t *testing.T) {
				f := &fakeAPI{listDeps: func(*ermite.ListDependencyUpdatesRequest) (*ermite.ListDependencyUpdatesResponse, error) {
					return &ermite.ListDependencyUpdatesResponse{Repos: tc.repos}, nil
				}}
				res := runCLI(t, envFor(f.serve(t)), "", "deps", action, "alpha")
				require.ErrorContains(t, res.err, "no pending dependency updates for alpha")
				calls, _ := f.snapshot()
				assert.Equal(t, []string{"ListDependencyUpdates"}, calls)
			})
		}
	}
}

func TestDepsSnooze(t *testing.T) {
	f := &fakeAPI{snoozeDeps: func(*ermite.SnoozeDependencyUpdatesRequest) (*ermite.SnoozeDependencyUpdatesResponse, error) {
		return &ermite.SnoozeDependencyUpdatesResponse{Updates: depsAlpha}, nil
	}}
	res := runCLI(t, envFor(f.serve(t)), "", "deps", "snooze", "alpha").ok(t)
	assert.Equal(t, "ermite: snooze: alpha\n", res.stderr)
	calls, _ := f.snapshot()
	assert.Equal(t, []string{"SnoozeDependencyUpdates"}, calls)
}

func TestDepsMultilineError(t *testing.T) {
	r := &ermite.RepoDependencyUpdates{Repo: "alpha", Batches: []*ermite.DependencyBatch{{State: ermite.RepoDependencyUpdates_STATE_FAILED, Error: "command failed\ngo: requires newer Go"}}}
	f := &fakeAPI{checkDeps: func(_ *ermite.CheckDependenciesRequest) (*ermite.CheckDependenciesResponse, error) {
		return &ermite.CheckDependenciesResponse{Updates: r}, nil
	}}
	res := runCLI(t, envFor(f.serve(t)), "", "deps", "check", "alpha").ok(t)
	assert.Contains(t, res.stdout, "error          command failed\n               go: requires newer Go")
	assert.Equal(t, r.Batches[0].Error, toJSONDepsRepo(r).Error)
}

func TestDepsSelectBatch(t *testing.T) {
	key := "npm/web/react@v19"
	major := &ermite.DependencyBatch{Key: key, Updates: []*ermite.DependencyUpdate{{Name: "react", Latest: "v19.0.0", NewName: "new-react"}}, RunId: 8, State: ermite.RepoDependencyUpdates_STATE_APPLYING, Outdated: true}
	repo := &ermite.RepoDependencyUpdates{Repo: "alpha", Batches: []*ermite.DependencyBatch{{Updates: depsAlphaUpdates}, major}}
	f := &fakeAPI{
		listDeps: func(*ermite.ListDependencyUpdatesRequest) (*ermite.ListDependencyUpdatesResponse, error) {
			return &ermite.ListDependencyUpdatesResponse{Repos: []*ermite.RepoDependencyUpdates{repo}}, nil
		},
		openDeps: func(r *ermite.OpenDependencyUpdatesRequest) (*ermite.OpenDependencyUpdatesResponse, error) {
			require.Equal(t, key, r.Batch)
			require.Len(t, r.ExpectedVersions, 1)
			require.Equal(t, "react", r.ExpectedVersions[0].Name)
			return &ermite.OpenDependencyUpdatesResponse{Updates: repo}, nil
		},
		ignoreDeps: func(r *ermite.IgnoreDependencyUpdatesRequest) (*ermite.IgnoreDependencyUpdatesResponse, error) {
			require.Equal(t, key, r.Batch)
			require.Len(t, r.ExpectedVersions, 1)
			return &ermite.IgnoreDependencyUpdatesResponse{Updates: repo}, nil
		},
	}
	url := f.serve(t)
	out := runCLI(t, envFor(url), "", "deps", "list").ok(t)
	assert.Contains(t, out.stdout, "BATCH")
	assert.Contains(t, out.stdout, key)
	runCLI(t, envFor(url), "", "deps", "open", "alpha", "--batch", key).ok(t)
	runCLI(t, envFor(url), "", "deps", "ignore", "alpha", "--batch", key).ok(t)
	require.Error(t, runCLI(t, envFor(url), "", "deps", "open", "alpha", "--batch", "missing").err)
	json := toJSONDepsRepo(repo)
	require.Len(t, json.Batches, 2)
	assert.Equal(t, key, json.Batches[1].Key)
	assert.True(t, json.Batches[1].Outdated)
	assert.Equal(t, "new-react", json.Batches[1].Updates[0].NewName)
}

func TestDepsCheckPrintsEveryBatch(t *testing.T) {
	key := "npm/web/react@v19"
	repo := &ermite.RepoDependencyUpdates{Repo: "alpha", Batches: []*ermite.DependencyBatch{
		{Updates: depsAlphaUpdates[:1], State: ermite.RepoDependencyUpdates_STATE_IDLE},
		{Key: key, Updates: []*ermite.DependencyUpdate{{Name: "react", Directory: "web", Current: "v18.3.1", Latest: "v19.0.0", Kind: ermite.DependencyUpdate_KIND_MAJOR}},
			State: ermite.RepoDependencyUpdates_STATE_FAILED, Error: "no runner supports deps.npm updates", MergeRequestNumber: 4, Outdated: true},
	}}
	f := &fakeAPI{checkDeps: func(*ermite.CheckDependenciesRequest) (*ermite.CheckDependenciesResponse, error) {
		return &ermite.CheckDependenciesResponse{Updates: repo}, nil
	}}
	res := runCLI(t, envFor(f.serve(t)), "", "deps", "check", "alpha").ok(t)
	assert.Contains(t, res.stdout, "BATCH")
	assert.Regexp(t, `base\s+golang.org/x/text\s+v0.20.0\s+v0.21.0\s+minor\s+tools\s+new\s+idle\s+-\n`, res.stdout)
	assert.Regexp(t, `npm/web/react@v19\s+react\s+v18.3.1\s+v19.0.0\s+major\s+web\s+failed\s+-\n`, res.stdout)
	assert.Regexp(t, `batch\s+npm/web/react@v19\nstate\s+failed\nerror\s+no runner supports deps.npm updates\nmerge request\s+#4 \(outdated\)\n`, res.stdout)

	// A server without batches: the legacy fields form the base batch.
	f.checkDeps = func(*ermite.CheckDependenciesRequest) (*ermite.CheckDependenciesResponse, error) {
		return &ermite.CheckDependenciesResponse{Updates: depsAlphaLegacy}, nil
	}
	res = runCLI(t, envFor(f.serve(t)), "", "deps", "check", "alpha").ok(t)
	assert.Regexp(t, `base\s+actions/checkout\s+v4\s+v5\s+major\s+idle\s+-\n`, res.stdout)
}

func TestDepsBaseBatchAlias(t *testing.T) {
	repo := &ermite.RepoDependencyUpdates{Repo: "alpha", Batches: []*ermite.DependencyBatch{{Updates: depsAlphaUpdates}}}
	var batches []string
	f := &fakeAPI{
		listDeps: func(*ermite.ListDependencyUpdatesRequest) (*ermite.ListDependencyUpdatesResponse, error) {
			return &ermite.ListDependencyUpdatesResponse{Repos: []*ermite.RepoDependencyUpdates{repo}}, nil
		},
		openDeps: func(r *ermite.OpenDependencyUpdatesRequest) (*ermite.OpenDependencyUpdatesResponse, error) {
			batches = append(batches, r.Batch)
			require.Len(t, r.ExpectedVersions, 2)
			return &ermite.OpenDependencyUpdatesResponse{Updates: repo}, nil
		},
		ignoreDeps: func(r *ermite.IgnoreDependencyUpdatesRequest) (*ermite.IgnoreDependencyUpdatesResponse, error) {
			batches = append(batches, r.Batch)
			return &ermite.IgnoreDependencyUpdatesResponse{Updates: repo}, nil
		},
	}
	url := f.serve(t)
	runCLI(t, envFor(url), "", "deps", "open", "alpha", "--batch", "base").ok(t)
	runCLI(t, envFor(url), "", "deps", "open", "alpha").ok(t)
	runCLI(t, envFor(url), "", "deps", "ignore", "alpha", "--batch", "base").ok(t)
	assert.Equal(t, []string{"", "", ""}, batches)
	err := runCLI(t, envFor(url), "", "deps", "open", "alpha", "--batch", "go/x@v2").err
	require.ErrorContains(t, err, `no dependency batch "go/x@v2" for alpha`)
}

// Inspect the actual Connect timeout header, after the client interceptor runs.
func TestDepsCallTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		timeout time.Duration
	}{
		{"check", []string{"deps", "check", "alpha", "--json"}, 90 * time.Second},
		{"list", []string{"deps", "list", "--json"}, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timeouts := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				timeouts <- r.Header.Get("Connect-Timeout-Ms")
				w.Header().Set("Content-Type", "application/proto")
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			// runCLI adds a 20-second parent deadline, which would mask both timeouts.
			root := newRootCmdWith(testEnv(t, envFor(server.URL)))
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			root.SetArgs(tc.args)
			require.NoError(t, root.ExecuteContext(t.Context()))
			millis, err := strconv.ParseInt(<-timeouts, 10, 64)
			require.NoError(t, err)
			assert.InDelta(t, tc.timeout.Milliseconds(), millis, 1000)
		})
	}
}

func TestDepsAuto(t *testing.T) {
	var got []*ermite.SetDependencyAutoOpenRequest
	f := &fakeAPI{autoDeps: func(r *ermite.SetDependencyAutoOpenRequest) (*ermite.SetDependencyAutoOpenResponse, error) {
		got = append(got, r)
		return &ermite.SetDependencyAutoOpenResponse{Updates: &ermite.RepoDependencyUpdates{Repo: "alpha", AutoOpen: r.GetEnabled()}}, nil
	}}
	url := f.serve(t)
	res := runCLI(t, envFor(url), "", "deps", "auto", "alpha", "off").ok(t)
	assert.Equal(t, "ermite: auto open off: alpha\n", res.stderr)
	res = runCLI(t, envFor(url), "", "deps", "auto", "alpha", "on", "--json").ok(t)
	assert.Contains(t, res.stdout, `"auto_open": true`)
	require.Len(t, got, 2)
	assert.Equal(t, "alpha", got[0].GetRepo())
	assert.False(t, got[0].GetEnabled())
	assert.True(t, got[1].GetEnabled())
	assert.ErrorContains(t, runCLI(t, envFor(url), "", "deps", "auto", "alpha", "maybe").err, `auto takes on or off, not "maybe"`)
	require.Error(t, runCLI(t, envFor(url), "", "deps", "auto", "alpha").err)
	calls, _ := f.snapshot()
	assert.Len(t, calls, 2, "a bad argument sends nothing")

	// deps list marks a repository with auto open off.
	f.listDeps = func(*ermite.ListDependencyUpdatesRequest) (*ermite.ListDependencyUpdatesResponse, error) {
		r := &ermite.RepoDependencyUpdates{Repo: "beta", Batches: []*ermite.DependencyBatch{
			{Updates: depsAlphaUpdates[:1], State: ermite.RepoDependencyUpdates_STATE_QUEUED, QueuePosition: 2},
			{Key: "major:gomod:x", Updates: depsAlphaUpdates[1:], State: ermite.RepoDependencyUpdates_STATE_IDLE, Adopted: true, Branch: "bernard/x"},
		}}
		return &ermite.ListDependencyUpdatesResponse{Repos: []*ermite.RepoDependencyUpdates{r}}, nil
	}
	res = runCLI(t, envFor(f.serve(t)), "", "deps", "list").ok(t)
	assert.Regexp(t, `beta \(auto off\)\s+base\s+golang.org/x/text .*queued #2\s+-\n`, res.stdout)
	assert.Regexp(t, `major:gomod:x\s+actions/checkout .*idle adopted\s+-\n`, res.stdout)
}

func TestDepsSplit(t *testing.T) {
	var got []*ermite.SplitDependencyRequest
	f := &fakeAPI{splitDeps: func(r *ermite.SplitDependencyRequest) (*ermite.SplitDependencyResponse, error) {
		got = append(got, r)
		out := &ermite.RepoDependencyUpdates{Repo: "alpha", AutoOpen: true}
		if r.GetSplit() {
			out.SplitOut = []*ermite.DependencyName{{Ecosystem: r.GetEcosystem(), Name: r.GetName()}}
		}
		return &ermite.SplitDependencyResponse{Updates: out}, nil
	}}
	url := f.serve(t)
	res := runCLI(t, envFor(url), "", "deps", "split", "alpha", "gomod", "golang.org/x/text", "--json").ok(t)
	assert.Contains(t, res.stdout, `"split_out": [`)
	assert.Contains(t, res.stdout, `"name": "golang.org/x/text"`)
	res = runCLI(t, envFor(url), "", "deps", "split", "alpha", "gomod", "golang.org/x/text", "--join").ok(t)
	assert.Equal(t, "ermite: join: alpha gomod golang.org/x/text\n", res.stderr)
	require.Len(t, got, 2)
	assert.Equal(t, "alpha", got[0].GetRepo())
	assert.Equal(t, "gomod", got[0].GetEcosystem())
	assert.Equal(t, "golang.org/x/text", got[0].GetName())
	assert.True(t, got[0].GetSplit())
	assert.False(t, got[1].GetSplit())
	require.Error(t, runCLI(t, envFor(url), "", "deps", "split", "alpha", "gomod").err)
}

func TestDepsGenerate(t *testing.T) {
	var setting *ermite.DependencyGenerate
	f := &fakeAPI{
		getVersion: func(*ermite.GetVersionRequest) (*ermite.GetVersionResponse, error) {
			return &ermite.GetVersionResponse{Features: []string{"deps", "deps.generate"}}, nil
		},
		generateDeps: func(r *ermite.SetDependencyGenerateRequest) (*ermite.SetDependencyGenerateResponse, error) {
			setting = r.GetGenerate()
			return &ermite.SetDependencyGenerateResponse{}, nil
		},
		listDeps: func(r *ermite.ListDependencyUpdatesRequest) (*ermite.ListDependencyUpdatesResponse, error) {
			return &ermite.ListDependencyUpdatesResponse{Repos: []*ermite.RepoDependencyUpdates{{Repo: r.GetRepo(), Generate: setting}}}, nil
		},
	}
	env := envFor(f.serve(t))
	runCLI(t, env, "", "deps", "generate", "alpha", "--cmd", "make generate", "--paths", "**/*_templ.go", "--paths", "docs/a,b.md").ok(t)
	res := runCLI(t, env, "", "deps", "list", "--repo", "alpha", "--json").ok(t)
	assert.Contains(t, res.stdout, `"command": "make generate"`)
	assert.Contains(t, res.stdout, `"**/*_templ.go"`)
	assert.Contains(t, res.stdout, `"docs/a,b.md"`)
	res = runCLI(t, env, "", "deps", "generate", "alpha", "--clear", "--json").ok(t)
	assert.Equal(t, "{}\n", res.stdout)
	res = runCLI(t, env, "", "deps", "list", "--repo", "alpha", "--json").ok(t)
	assert.NotContains(t, res.stdout, `"generate":`)
}

func TestDepsGenerateFeatureGateAndFlags(t *testing.T) {
	f := &fakeAPI{getVersion: func(*ermite.GetVersionRequest) (*ermite.GetVersionResponse, error) {
		return &ermite.GetVersionResponse{Features: []string{"deps"}}, nil
	}}
	env := envFor(f.serve(t))
	require.Error(t, runCLI(t, env, "", "deps", "generate", "alpha", "--cmd", "make").err)
	require.Error(t, runCLI(t, env, "", "deps", "generate", "alpha", "--clear", "--paths", "a").err)
	require.ErrorContains(t, runCLI(t, env, "", "deps", "generate", "alpha", "--clear").err, "does not support deps.generate")
	calls, _ := f.snapshot()
	require.Len(t, calls, 1, "only the feature check should reach the server")
}

func TestDepsAutoReportsReplacementConflict(t *testing.T) {
	f := &fakeAPI{autoDeps: func(*ermite.SetDependencyAutoOpenRequest) (*ermite.SetDependencyAutoOpenResponse, error) {
		return nil, connect.NewError(connect.CodeAborted, `set the automatic merge requests: repository "alpha" was replaced: conflict`)
	}}
	res := runCLI(t, envFor(f.serve(t)), "", "deps", "auto", "alpha", "off")
	require.EqualError(t, res.err, `the repository changed or was replaced during the operation; try again: set the automatic merge requests: repository "alpha" was replaced: conflict`)
	assert.Equal(t, connect.CodeAborted, connect.CodeOf(res.err))
}
