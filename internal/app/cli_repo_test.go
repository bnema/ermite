// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"bnema.dev/ermite-api/gen/ermite"
)

var (
	repoAlpha = &ermite.Repo{
		Id: "0123456789abcdef0123456789abcdef", Name: "alpha", Description: "The first one", Topics: []string{"cli", "go"}, Visibility: ermite.Visibility_VISIBILITY_PUBLIC,
		DefaultBranch: "main", CreatedAt: ts("2026-01-02T03:04:05Z"), PushedAt: ts("2026-03-04T05:06:07Z"),
		Settings: &ermite.RepoSettings{
			AllowedMergeModes: []ermite.MergeMode{ermite.MergeMode_MERGE_MODE_FAST_FORWARD, ermite.MergeMode_MERGE_MODE_SQUASH},
		},
		Languages: []*ermite.RepoLanguage{{Name: "Go", Bytes: 721, Percent: 72.1}, {Name: "Shell", Bytes: 279, Percent: 27.9}},
	}
	repoBeta = &ermite.Repo{
		Id: "fedcba9876543210fedcba9876543210", Name: "beta", Visibility: ermite.Visibility_VISIBILITY_PRIVATE,
		DefaultBranch: "trunk", CreatedAt: ts("2026-02-02T00:00:00Z"),
		Settings: &ermite.RepoSettings{AllowedMergeModes: []ermite.MergeMode{ermite.MergeMode_MERGE_MODE_SQUASH}},
	}
)

func envFor(url string) map[string]string {
	return map[string]string{"ERMITE_URL": url, "ERMITE_TOKEN": "ermite_tok"}
}

func TestRepoList(t *testing.T) {
	both := []*ermite.Repo{repoAlpha, repoBeta}
	tests := []struct {
		name       string
		repos      []*ermite.Repo
		args       []string
		wantStdout string
		wantJSON   bool // compare stdout as JSON rather than byte for byte
		wantStderr string
	}{
		{
			name: "table", repos: both, args: []string{"repo", "list"},
			wantStdout: "" +
				"NAME   VISIBILITY  BRANCH  LAST PUSH         DESCRIPTION\n" +
				"alpha  public      main    2026-03-04 05:06  The first one\n" +
				"beta   private     trunk   never             \n",
		},
		{
			name: "json", repos: both, args: []string{"repo", "list", "--json"}, wantJSON: true,
			wantStdout: `[
				{"id":"0123456789abcdef0123456789abcdef","name":"alpha","description":"The first one","topics":["cli","go"],"visibility":"public","default_branch":"main","created_at":"2026-01-02T03:04:05Z","pushed_at":"2026-03-04T05:06:07Z","merge_modes":["fast-forward","squash"],"allow_auto_merge":false,"ci_auto_cancel":false,"archived":false,"issues":"off","languages":[{"name":"Go","bytes":721,"percent":72.1},{"name":"Shell","bytes":279,"percent":27.9}],"languages_truncated":false},
				{"id":"fedcba9876543210fedcba9876543210","name":"beta","description":"","topics":[],"visibility":"private","default_branch":"trunk","created_at":"2026-02-02T00:00:00Z","pushed_at":null,"merge_modes":["squash"],"allow_auto_merge":false,"ci_auto_cancel":false,"archived":false,"issues":"off","languages":[],"languages_truncated":false}
			]`,
		},
		{
			name: "empty, table", args: []string{"repo", "list"},
			wantStderr: "ermite: no repositories\n",
		},
		{
			name: "empty, json is [] not null", args: []string{"repo", "list", "--json"},
			wantStdout: "[]\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeAPI{listRepos: func(*ermite.ListReposRequest) (*ermite.ListReposResponse, error) {
				return &ermite.ListReposResponse{Repos: tt.repos}, nil
			}}
			res := runCLI(t, envFor(f.serve(t)), "", tt.args...).ok(t)
			if tt.wantJSON {
				assert.JSONEq(t, tt.wantStdout, res.stdout)
			} else {
				assert.Equal(t, tt.wantStdout, res.stdout)
			}
			assert.Equal(t, tt.wantStderr, res.stderr)
			assert.Equal(t, "Bearer ermite_tok", f.header[0].Get("Authorization"))
			assert.Equal(t, "ermite/v0.0.1 (cli)", f.header[0].Get("User-Agent"))
		})
	}
}

func TestRepoListFollowsPages(t *testing.T) {
	f := &fakeAPI{listRepos: func(r *ermite.ListReposRequest) (*ermite.ListReposResponse, error) {
		if r.GetPageToken() == "" {
			return &ermite.ListReposResponse{Repos: []*ermite.Repo{repoAlpha}, NextPageToken: "p2"}, nil
		}
		return &ermite.ListReposResponse{Repos: []*ermite.Repo{repoBeta}}, nil
	}}
	res := runCLI(t, envFor(f.serve(t)), "", "repo", "list", "--json").ok(t)
	assert.Contains(t, res.stdout, `"alpha"`)
	assert.Contains(t, res.stdout, `"beta"`)
	_, reqs := f.snapshot()
	require.Len(t, reqs, 2)
	assert.Equal(t, "p2", reqs[1].(*ermite.ListReposRequest).GetPageToken())
}

func TestRepoShow(t *testing.T) {
	f := &fakeAPI{getRepo: func(r *ermite.GetRepoRequest) (*ermite.GetRepoResponse, error) {
		return &ermite.GetRepoResponse{Repo: repoAlpha}, nil
	}}
	url := f.serve(t)
	res := runCLI(t, envFor(url), "", "repo", "show", "alpha").ok(t)
	assert.Equal(t, ""+
		"name              alpha\n"+
		"visibility        public\n"+
		"default branch    main\n"+
		"description       The first one\n"+
		"topics            cli, go\n"+
		"created           2026-01-02 03:04\n"+
		"last push         2026-03-04 05:06\n"+
		"merge modes       fast-forward, squash\n"+
		"allow auto-merge  false\n"+
		"CI auto-cancel    false\n"+
		"issues            off\n"+
		"archived          false\n"+
		"languages         Go 72.1%, Shell 27.9%\n", res.stdout)
	_, reqs := f.snapshot()
	assert.Equal(t, "alpha", reqs[0].(*ermite.GetRepoRequest).GetRepo())

	res = runCLI(t, envFor(url), "", "repo", "show", "alpha", "--json").ok(t)
	assert.JSONEq(t, `{"id":"0123456789abcdef0123456789abcdef","name":"alpha","description":"The first one","topics":["cli","go"],"visibility":"public","default_branch":"main","created_at":"2026-01-02T03:04:05Z","pushed_at":"2026-03-04T05:06:07Z","merge_modes":["fast-forward","squash"],"allow_auto_merge":false,"ci_auto_cancel":false,"archived":false,"issues":"off","languages":[{"name":"Go","bytes":721,"percent":72.1},{"name":"Shell","bytes":279,"percent":27.9}],"languages_truncated":false}`, res.stdout)
}

func TestRepoHelpListsID(t *testing.T) {
	res := runCLI(t, envFor("http://127.0.0.1:1"), "", "repo", "--help").ok(t)
	assert.Contains(t, res.stdout, "--json): id (never changes, rename included), name,")
	res = runCLI(t, envFor("http://127.0.0.1:1"), "", "repo", "show", "--help").ok(t)
	assert.Contains(t, res.stdout, "see `ermite repo --help`")
}

func TestLanguagesLine(t *testing.T) {
	assert.Empty(t, languagesLine(nil))
	var many []jsonLanguage
	for _, n := range []string{"A", "B", "C", "D", "E"} {
		many = append(many, jsonLanguage{Name: n, Percent: 10})
	}
	assert.Equal(t, "A 10.0%, B 10.0%, C 10.0%, D 10.0%, E 10.0%", languagesLine(many))
	many = append(many, jsonLanguage{Name: "F", Percent: 1})
	assert.Equal(t, "A 10.0%, B 10.0%, C 10.0%, D 10.0%, E 10.0%, …", languagesLine(many))
}

func TestRepoShowNeedsOneArg(t *testing.T) {
	res := runCLI(t, envFor("http://127.0.0.1:1"), "", "repo", "show")
	require.Error(t, res.err)
}

func TestRepoCreateMapsFlags(t *testing.T) {
	tests := []struct {
		name   string
		args   []string
		want   ermite.Visibility
		desc   string
		topics []string
	}{
		{"default is private", []string{"x"}, ermite.Visibility_VISIBILITY_PRIVATE, "", nil},
		{"--visibility public", []string{"x", "--visibility", "public", "--description", "d d"}, ermite.Visibility_VISIBILITY_PUBLIC, "d d", nil},
		{"case insensitive", []string{"x", "--visibility", "Public"}, ermite.Visibility_VISIBILITY_PUBLIC, "", nil},
		{"--topics", []string{"x", "--topics", "go,cli"}, ermite.Visibility_VISIBILITY_PRIVATE, "", []string{"go", "cli"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeAPI{createRepo: func(r *ermite.CreateRepoRequest) (*ermite.CreateRepoResponse, error) {
				return &ermite.CreateRepoResponse{Repo: repoAlpha}, nil
			}}
			runCLI(t, envFor(f.serve(t)), "", append([]string{"repo", "create"}, tt.args...)...).ok(t)
			_, reqs := f.snapshot()
			require.Len(t, reqs, 1)
			got := reqs[0].(*ermite.CreateRepoRequest)
			assert.Equal(t, "x", got.GetName())
			assert.Equal(t, tt.want, got.GetVisibility())
			assert.Equal(t, tt.desc, got.GetDescription())
			assert.Equal(t, tt.topics, got.GetTopics())
		})
	}
}

func TestRepoCreateRejectsBadFlagsWithoutCalling(t *testing.T) {
	f := &fakeAPI{}
	url := f.serve(t)
	for _, args := range [][]string{
		{"repo", "create", "x", "--visibility", "secret"},
	} {
		res := runCLI(t, envFor(url), "", args...)
		require.Error(t, res.err, "%v", args)
	}
	calls, _ := f.snapshot()
	assert.Empty(t, calls)
}

func TestRepoCreateJSON(t *testing.T) {
	f := &fakeAPI{createRepo: func(r *ermite.CreateRepoRequest) (*ermite.CreateRepoResponse, error) {
		return &ermite.CreateRepoResponse{Repo: repoBeta}, nil
	}}
	res := runCLI(t, envFor(f.serve(t)), "", "repo", "create", "beta", "--json").ok(t)
	assert.JSONEq(t, `{"id":"fedcba9876543210fedcba9876543210","name":"beta","description":"","topics":[],"visibility":"private","default_branch":"trunk","created_at":"2026-02-02T00:00:00Z","pushed_at":null,"merge_modes":["squash"],"allow_auto_merge":false,"ci_auto_cancel":false,"archived":false,"issues":"off","languages":[],"languages_truncated":false}`, res.stdout)
}

func TestRepoEditMask(t *testing.T) {
	tests := []struct {
		name  string
		args  []string
		paths []string
		check func(*testing.T, *ermite.UpdateRepoRequest)
	}{
		{"description only", []string{"--description", "new"}, []string{"description"}, func(t *testing.T, r *ermite.UpdateRepoRequest) {
			assert.Equal(t, "new", r.GetDescription())
		}},
		{"clear description", []string{"--description", ""}, []string{"description"}, func(t *testing.T, r *ermite.UpdateRepoRequest) {
			assert.Empty(t, r.GetDescription())
		}},
		{"topics", []string{"--topics", "Go,cli"}, []string{"topics"}, func(t *testing.T, r *ermite.UpdateRepoRequest) {
			assert.Equal(t, []string{"Go", "cli"}, r.GetTopics())
		}},
		{"clear topics", []string{"--topics", ""}, []string{"topics"}, func(t *testing.T, r *ermite.UpdateRepoRequest) {
			assert.Empty(t, r.GetTopics())
		}},
		{"visibility", []string{"--visibility", "public"}, []string{"visibility"}, func(t *testing.T, r *ermite.UpdateRepoRequest) {
			assert.Equal(t, ermite.Visibility_VISIBILITY_PUBLIC, r.GetVisibility())
		}},
		{"default branch", []string{"--default-branch", "refs/heads/dev"}, []string{"default_branch"}, func(t *testing.T, r *ermite.UpdateRepoRequest) {
			assert.Equal(t, "dev", r.GetDefaultBranch())
		}},
		{"merge modes", []string{"--merge-modes", "squash,ff"}, []string{"settings.allowed_merge_modes"}, func(t *testing.T, r *ermite.UpdateRepoRequest) {
			assert.Equal(t, []ermite.MergeMode{ermite.MergeMode_MERGE_MODE_SQUASH, ermite.MergeMode_MERGE_MODE_FAST_FORWARD}, r.GetSettings().GetAllowedMergeModes())
		}},
		{"disable CI auto-cancel", []string{"--ci-auto-cancel=false"}, nil, func(t *testing.T, r *ermite.UpdateRepoRequest) {
			require.NotNil(t, r.CiAutoCancel)
			assert.False(t, r.GetCiAutoCancel())
		}},
		{"enable CI auto-cancel", []string{"--ci-auto-cancel=true"}, nil, func(t *testing.T, r *ermite.UpdateRepoRequest) {
			require.NotNil(t, r.CiAutoCancel)
			assert.True(t, r.GetCiAutoCancel())
		}},
		{"allow auto-merge", []string{"--allow-auto-merge"}, []string{"settings.allow_auto_merge"}, func(t *testing.T, r *ermite.UpdateRepoRequest) {
			assert.True(t, r.GetSettings().GetAllowAutoMerge())
		}},
		{"forbid auto-merge", []string{"--allow-auto-merge=false"}, []string{"settings.allow_auto_merge"}, func(t *testing.T, r *ermite.UpdateRepoRequest) {
			assert.False(t, r.GetSettings().GetAllowAutoMerge())
		}},
		{"all", []string{"--default-branch", "dev", "--visibility", "private", "--description", "d"},
			[]string{"description", "visibility", "default_branch"}, func(t *testing.T, r *ermite.UpdateRepoRequest) {}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeAPI{updateRepo: func(r *ermite.UpdateRepoRequest) (*ermite.UpdateRepoResponse, error) {
				return &ermite.UpdateRepoResponse{Repo: repoAlpha}, nil
			}}
			runCLI(t, envFor(f.serve(t)), "", append([]string{"repo", "edit", "alpha"}, tt.args...)...).ok(t)
			_, reqs := f.snapshot()
			require.Len(t, reqs, 1)
			got := reqs[0].(*ermite.UpdateRepoRequest)
			assert.Equal(t, "alpha", got.GetRepo())
			assert.ElementsMatch(t, tt.paths, got.GetUpdateMask().GetPaths())
			assert.Nil(t, got.Archived, "an omitted flag leaves archived unchanged")
			tt.check(t, got)
		})
	}
}

func TestRepoEditName(t *testing.T) {
	t.Run("renames on a server with repo.rename", func(t *testing.T) {
		f := versionFake("repo.rename")
		f.updateRepo = func(*ermite.UpdateRepoRequest) (*ermite.UpdateRepoResponse, error) {
			return &ermite.UpdateRepoResponse{Repo: repoAlpha}, nil
		}
		runCLI(t, envFor(f.serve(t)), "", "repo", "edit", "alpha", "--name", "beta").ok(t)
		calls, reqs := f.snapshot()
		require.Equal(t, []string{"GetVersion", "UpdateRepo"}, calls)
		got := reqs[1].(*ermite.UpdateRepoRequest)
		assert.Equal(t, "alpha", got.GetRepo())
		assert.Equal(t, "beta", got.GetNewName())
	})
	t.Run("refused before the call on an older server", func(t *testing.T) {
		f := versionFake()
		res := runCLI(t, envFor(f.serve(t)), "", "repo", "edit", "alpha", "--name", "beta")
		require.Error(t, res.err)
		assert.Contains(t, res.err.Error(), "repo.rename")
		calls, _ := f.snapshot()
		assert.Equal(t, []string{"GetVersion"}, calls, "nothing is sent to rename")
	})
}

func TestRepoEditRejects(t *testing.T) {
	f := &fakeAPI{}
	url := f.serve(t)
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"repo", "edit", "alpha"}, "nothing to change"},
		{[]string{"repo", "edit", "alpha", "--visibility", "x"}, "invalid visibility"},
		{[]string{"repo", "edit", "alpha", "--default-branch", " "}, "must not be empty"},
		{[]string{"repo", "edit", "alpha", "--merge-modes", "rebase"}, "invalid merge mode"},
		{[]string{"repo", "edit", "alpha", "--merge-modes", ""}, "at least one mode"},
	} {
		res := runCLI(t, envFor(url), "", tt.args...)
		require.Error(t, res.err)
		assert.Contains(t, res.err.Error(), tt.want)
	}
	calls, _ := f.snapshot()
	assert.Empty(t, calls)
}

func TestRepoDeleteConfirmation(t *testing.T) {
	newFake := func() *fakeAPI {
		return &fakeAPI{deleteRepo: func(*ermite.DeleteRepoRequest) (*ermite.DeleteRepoResponse, error) {
			return &ermite.DeleteRepoResponse{}, nil
		}}
	}
	t.Run("typed name deletes", func(t *testing.T) {
		f := newFake()
		res := runCLI(t, envFor(f.serve(t)), "alpha\n", "repo", "delete", "alpha").ok(t)
		assert.Equal(t, "deleted alpha\n", res.stdout)
		assert.Contains(t, res.stderr, "Type its name to confirm")
		calls, reqs := f.snapshot()
		assert.Equal(t, []string{"DeleteRepo"}, calls)
		assert.Equal(t, "alpha", reqs[0].(*ermite.DeleteRepoRequest).GetRepo())
	})
	t.Run("last line without newline is accepted", func(t *testing.T) {
		f := newFake()
		runCLI(t, envFor(f.serve(t)), "alpha", "repo", "delete", "alpha").ok(t)
		calls, _ := f.snapshot()
		assert.Equal(t, []string{"DeleteRepo"}, calls)
	})
	t.Run("wrong name aborts", func(t *testing.T) {
		f := newFake()
		res := runCLI(t, envFor(f.serve(t)), "beta\n", "repo", "delete", "alpha")
		require.Error(t, res.err)
		assert.Contains(t, res.err.Error(), "did not match")
		calls, _ := f.snapshot()
		assert.Empty(t, calls)
	})
	t.Run("empty stdin aborts", func(t *testing.T) {
		f := newFake()
		res := runCLI(t, envFor(f.serve(t)), "", "repo", "delete", "alpha")
		require.Error(t, res.err)
		assert.Contains(t, res.err.Error(), "--yes")
		calls, _ := f.snapshot()
		assert.Empty(t, calls)
	})
	t.Run("--yes skips the question", func(t *testing.T) {
		f := newFake()
		res := runCLI(t, envFor(f.serve(t)), "", "repo", "delete", "alpha", "--yes").ok(t)
		assert.Equal(t, "deleted alpha\n", res.stdout)
		assert.NotContains(t, res.stderr, "confirm")
	})
	t.Run("-y", func(t *testing.T) {
		f := newFake()
		runCLI(t, envFor(f.serve(t)), "", "repo", "delete", "alpha", "-y").ok(t)
	})
}

func TestRepoErrorsAreFriendly(t *testing.T) {
	f := &fakeAPI{getRepo: func(*ermite.GetRepoRequest) (*ermite.GetRepoResponse, error) {
		return nil, connect.NewError(connect.CodeNotFound, "repository \"nope\" not found")
	}}
	res := runCLI(t, envFor(f.serve(t)), "", "repo", "show", "nope")
	require.Error(t, res.err)
	assert.Equal(t, "not found: repository \"nope\" not found", res.err.Error())
}

func TestUnauthenticatedHintsAtToken(t *testing.T) {
	f := &fakeAPI{listRepos: func(*ermite.ListReposRequest) (*ermite.ListReposResponse, error) {
		return nil, connect.NewError(connect.CodeUnauthenticated, "invalid token")
	}}
	res := runCLI(t, map[string]string{"ERMITE_URL": f.serve(t)}, "", "repo", "list")
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "ERMITE_TOKEN")
}

func TestMissingURL(t *testing.T) {
	res := runCLI(t, nil, "", "repo", "list")
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "ERMITE_URL is not set")
}

func TestInvalidURL(t *testing.T) {
	res := runCLI(t, map[string]string{"ERMITE_URL": "git.example.com"}, "", "repo", "list")
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "ERMITE_URL")
	assert.Contains(t, res.err.Error(), "http")
}

func TestUnreachableServer(t *testing.T) {
	res := runCLI(t, envFor("http://127.0.0.1:1"), "", "repo", "list")
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "cannot reach the server at http://127.0.0.1:1")
	assert.NotContains(t, res.err.Error(), "\n")
}

func TestInsecureTokenWarningOnStderr(t *testing.T) {
	// A non-loopback http URL: nothing listens there, the warning comes first.
	res := runCLI(t, map[string]string{"ERMITE_URL": "http://ermite.invalid:1", "ERMITE_TOKEN": "ermite_tok"}, "", "repo", "list")
	require.Error(t, res.err)
	assert.Contains(t, res.stderr, "ermite: warning: ERMITE_TOKEN is sent over plain http to ermite.invalid")
	assert.NotContains(t, res.stderr, "ermite_tok")
}

func TestLoopbackHTTPDoesNotWarn(t *testing.T) {
	f := &fakeAPI{listRepos: func(*ermite.ListReposRequest) (*ermite.ListReposResponse, error) {
		return &ermite.ListReposResponse{Repos: []*ermite.Repo{repoAlpha}}, nil
	}}
	res := runCLI(t, envFor(f.serve(t)), "", "repo", "list").ok(t)
	assert.Empty(t, res.stderr)
}

func TestTerminalControlCharactersAreNeutralised(t *testing.T) {
	evil := &ermite.Repo{Name: "x", Description: "a\x1b[31mred\nline", Visibility: ermite.Visibility_VISIBILITY_PUBLIC}
	f := &fakeAPI{listRepos: func(*ermite.ListReposRequest) (*ermite.ListReposResponse, error) {
		return &ermite.ListReposResponse{Repos: []*ermite.Repo{evil}}, nil
	}}
	res := runCLI(t, envFor(f.serve(t)), "", "repo", "list").ok(t)
	assert.NotContains(t, res.stdout, "\x1b")
	assert.Equal(t, 2, len(splitLines(res.stdout)), "header and one row")
}

func splitLines(s string) []string {
	var out []string
	cur := ""
	for _, r := range s {
		if r == '\n' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func TestRepoNameCompletion(t *testing.T) {
	f := &fakeAPI{listRepos: func(*ermite.ListReposRequest) (*ermite.ListReposResponse, error) {
		return &ermite.ListReposResponse{Repos: []*ermite.Repo{repoAlpha, repoBeta}}, nil
	}}
	vars := envFor(f.serve(t))
	res := runCLI(t, vars, "", "__complete", "repo", "show", "a").ok(t)
	assert.Contains(t, res.stdout, "alpha\tpublic, The first one")
	assert.NotContains(t, res.stdout, "beta")

	res = runCLI(t, vars, "", "__complete", "repo", "delete", "").ok(t)
	assert.Contains(t, res.stdout, "alpha")
	assert.Contains(t, res.stdout, "beta")

	// A second argument gets no repository names.
	res = runCLI(t, vars, "", "__complete", "repo", "show", "alpha", "").ok(t)
	assert.NotContains(t, res.stdout, "beta")

	res = runCLI(t, vars, "", "__complete", "watch", "").ok(t)
	assert.Contains(t, res.stdout, "alpha")
}

func TestCompletionIsSilentOnErrors(t *testing.T) {
	denied := &fakeAPI{listRepos: func(*ermite.ListReposRequest) (*ermite.ListReposResponse, error) {
		return nil, connect.NewError(connect.CodeUnauthenticated, "")
	}}
	for name, vars := range map[string]map[string]string{
		"no config":   nil,
		"bad url":     {"ERMITE_URL": "nope"},
		"unreachable": envFor("http://ermite.invalid:1"),
		"rejected":    envFor(denied.serve(t)),
	} {
		t.Run(name, func(t *testing.T) {
			res := runCLI(t, vars, "", "__complete", "repo", "show", "").ok(t)
			assert.NotContains(t, res.stdout, "alpha")
			assert.NotContains(t, res.stderr, "warning", "completion must not print warnings")
			assert.Contains(t, res.stdout, ":4", "cobra's no-file-completion directive")
		})
	}
}

func TestShellCompletionScriptIsAvailable(t *testing.T) {
	res := runCLI(t, nil, "", "completion", "bash").ok(t)
	assert.Contains(t, res.stdout, "bash completion")
}

func TestToJSONRepoFromProto(t *testing.T) {
	r := toJSONRepo(proto.Clone(repoBeta).(*ermite.Repo))
	assert.Nil(t, r.PushedAt)
	assert.Equal(t, "private", r.Visibility)
	assert.Equal(t, "unknown", toJSONRepo(&ermite.Repo{}).Visibility)
}

func TestRepoEditAllowAutoMerge(t *testing.T) {
	updated := &ermite.Repo{Name: "alpha", Visibility: ermite.Visibility_VISIBILITY_PUBLIC, DefaultBranch: "main",
		Settings: &ermite.RepoSettings{AllowAutoMerge: true}}
	f := &fakeAPI{updateRepo: func(*ermite.UpdateRepoRequest) (*ermite.UpdateRepoResponse, error) {
		return &ermite.UpdateRepoResponse{Repo: updated}, nil
	}}
	url := f.serve(t)

	res := runCLI(t, envFor(url), "", "repo", "edit", "alpha", "--allow-auto-merge").ok(t)
	assert.Regexp(t, `(?m)^allow auto-merge\s+true$`, res.stdout)
	_, reqs := f.snapshot()
	got := reqs[0].(*ermite.UpdateRepoRequest)
	assert.Equal(t, []string{"settings.allow_auto_merge"}, got.GetUpdateMask().GetPaths())
	assert.True(t, got.GetSettings().GetAllowAutoMerge())

	res = runCLI(t, envFor(url), "", "repo", "edit", "alpha", "--allow-auto-merge", "--json").ok(t)
	assert.Contains(t, res.stdout, `"allow_auto_merge": true`)
	_, reqs = f.snapshot()
	got = reqs[1].(*ermite.UpdateRepoRequest)
	assert.ElementsMatch(t, []string{"settings.allow_auto_merge"}, got.GetUpdateMask().GetPaths())
}

func TestRepoEditArchived(t *testing.T) {
	for _, tc := range []struct {
		flag string
		want bool
	}{{"--archived", true}, {"--archived=false", false}} {
		t.Run(tc.flag, func(t *testing.T) {
			f := &fakeAPI{updateRepo: func(r *ermite.UpdateRepoRequest) (*ermite.UpdateRepoResponse, error) {
				return &ermite.UpdateRepoResponse{Repo: &ermite.Repo{Name: "alpha", Archived: r.GetArchived()}}, nil
			}}
			res := runCLI(t, envFor(f.serve(t)), "", "repo", "edit", "alpha", tc.flag, "--json").ok(t)
			_, reqs := f.snapshot()
			got := reqs[0].(*ermite.UpdateRepoRequest)
			require.NotNil(t, got.Archived)
			assert.Equal(t, tc.want, got.GetArchived())
			assert.Equal(t, []string{"archived"}, got.GetUpdateMask().GetPaths())
			assert.Equal(t, tc.want, toJSONRepo(&ermite.Repo{Archived: tc.want}).Archived)
			assert.Contains(t, res.stdout, `"archived":`)
		})
	}
}
