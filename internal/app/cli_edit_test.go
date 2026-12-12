// SPDX-License-Identifier: AGPL-3.0-or-later
package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bnema.dev/ermite-api/gen/ermite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEditCLI(t *testing.T) {
	for _, kind := range []string{"issue", "mr"} {
		t.Run(kind, func(t *testing.T) {
			field := "body"
			if kind == "mr" {
				field = "description"
			}
			f := &fakeAPI{getVersion: func(*ermite.GetVersionRequest) (*ermite.GetVersionResponse, error) {
				return &ermite.GetVersionResponse{Features: []string{"issues.edit", "merge_requests.edit"}}, nil
			}, editIssue: func(r *ermite.EditIssueRequest) (*ermite.EditIssueResponse, error) {
				return &ermite.EditIssueResponse{Issue: &ermite.Issue{Repo: r.Repo, Number: r.Number, Title: r.GetTitle(), Body: r.GetBody()}}, nil
			}, editMR: func(r *ermite.EditMergeRequestRequest) (*ermite.EditMergeRequestResponse, error) {
				return &ermite.EditMergeRequestResponse{MergeRequest: &ermite.MergeRequest{Repo: r.Repo, Number: r.Number, Title: r.GetTitle(), Description: r.GetDescription()}}, nil
			}}
			url := f.serve(t)
			res := runCLI(t, envFor(url), "", kind, "edit", "alpha", "2", "--title", "new").ok(t)
			assert.Contains(t, res.stdout, "Edited")
			file := filepath.Join(t.TempDir(), "text.md")
			require.NoError(t, os.WriteFile(file, []byte("file\n"), 0600))
			runCLI(t, envFor(url), "", kind, "edit", "alpha", "2", "--"+field+"-file", file, "--json").ok(t)
			runCLI(t, envFor(url), "", kind, "edit", "alpha", "2", "--"+field+"-file", "-").ok(t)
			calls, reqs := f.snapshot()
			var edits []any
			for i, call := range calls {
				if call == "EditIssue" || call == "EditMergeRequest" {
					edits = append(edits, reqs[i])
				}
			}
			require.Len(t, edits, 3)
			if kind == "issue" {
				a := edits[0].(*ermite.EditIssueRequest)
				require.NotNil(t, a.Title)
				assert.Nil(t, a.Body)
				a = edits[1].(*ermite.EditIssueRequest)
				assert.Nil(t, a.Title)
				assert.Equal(t, "file", a.GetBody())
				a = edits[2].(*ermite.EditIssueRequest)
				require.NotNil(t, a.Body)
				assert.Empty(t, *a.Body)
			} else {
				a := edits[0].(*ermite.EditMergeRequestRequest)
				require.NotNil(t, a.Title)
				assert.Nil(t, a.Description)
				a = edits[1].(*ermite.EditMergeRequestRequest)
				assert.Nil(t, a.Title)
				assert.Equal(t, "file", a.GetDescription())
				a = edits[2].(*ermite.EditMergeRequestRequest)
				require.NotNil(t, a.Description)
				assert.Empty(t, *a.Description)
			}
			for _, flags := range [][]string{nil, {"--" + field, "inline"}, {"--" + field + "-file", filepath.Join(t.TempDir(), "missing")}} {
				args := append([]string{kind, "edit", "alpha", "2"}, flags...)
				require.Error(t, runCLI(t, envFor(url), "", args...).err)
			}
			require.Error(t, runCLI(t, envFor(url), strings.Repeat("x", (1<<20)+1), kind, "edit", "alpha", "2", "--"+field+"-file", "-").err)
			old := versionFake()
			require.Error(t, runCLI(t, envFor(old.serve(t)), "", kind, "edit", "alpha", "2", "--title", "new").err)
		})
	}
}

func TestCreateFileOnlyText(t *testing.T) {
	for _, kind := range []string{"issue", "mr"} {
		t.Run(kind, func(t *testing.T) {
			field := "body"
			if kind == "mr" {
				field = "description"
			}
			var texts []string
			f := &fakeAPI{getVersion: withIssues,
				createIssue: func(r *ermite.CreateIssueRequest) (*ermite.CreateIssueResponse, error) {
					texts = append(texts, r.GetBody())
					return &ermite.CreateIssueResponse{Issue: issueOne}, nil
				},
				createMR: func(r *ermite.CreateMergeRequestRequest) (*ermite.CreateMergeRequestResponse, error) {
					texts = append(texts, r.GetDescription())
					return &ermite.CreateMergeRequestResponse{MergeRequest: mrOne}, nil
				},
			}
			url := f.serve(t)
			args := []string{kind, "create", "alpha", "--title", "title"}
			if kind == "mr" {
				args = append(args, "--source", "feat")
			}
			call := func(input string, flags ...string) result {
				a := append(append([]string{}, args...), flags...)
				return runCLI(t, envFor(url), input, a...)
			}
			call("ignored stdin").ok(t)
			file := filepath.Join(t.TempDir(), "text.md")
			require.NoError(t, os.WriteFile(file, []byte("from file\n"), 0600))
			call("", "--"+field+"-file", file).ok(t)
			call("from stdin\n", "--"+field+"-file", "-").ok(t)
			require.NoError(t, os.WriteFile(file, nil, 0600))
			call("", "--"+field+"-file", file).ok(t)
			assert.Equal(t, []string{"", "from file", "from stdin", ""}, texts)
			require.ErrorContains(t, call("", "--"+field, "inline").err, "unknown flag")
			require.Error(t, call("", "--"+field+"-file", filepath.Join(t.TempDir(), "missing")).err)
			require.ErrorContains(t, call(strings.Repeat("x", (1<<20)+1), "--"+field+"-file", "-").err, "1 MiB")
			require.NoError(t, os.WriteFile(file, []byte(strings.Repeat("x", (1<<20)+1)), 0600))
			require.ErrorContains(t, call("", "--"+field+"-file", file).err, "1 MiB")
		})
	}
}

func TestIssueEditRejectsTarget(t *testing.T) {
	f := versionFake("issues.edit")
	require.ErrorContains(t, runCLI(t, envFor(f.serve(t)), "", "issue", "edit", "alpha", "2", "--target", "main").err, "unknown flag: --target")
	calls, _ := f.snapshot()
	assert.NotContains(t, calls, "EditIssue")
}

func TestMREditTargetCLI(t *testing.T) {
	args := []string{"mr", "edit", "alpha", "2", "--target", "main", "--title", "new title"}
	t.Run("supported", func(t *testing.T) {
		f := versionFake("merge_requests.edit", "merge_requests.retarget")
		f.editMR = func(r *ermite.EditMergeRequestRequest) (*ermite.EditMergeRequestResponse, error) {
			return &ermite.EditMergeRequestResponse{MergeRequest: &ermite.MergeRequest{Repo: r.Repo, Number: r.Number, TargetBranch: r.GetTargetBranch()}}, nil
		}
		runCLI(t, envFor(f.serve(t)), "", args...).ok(t)
		calls, reqs := f.snapshot()
		assert.Equal(t, []string{"GetVersion", "EditMergeRequest"}, calls)
		var edits []*ermite.EditMergeRequestRequest
		for _, req := range reqs {
			if edit, ok := req.(*ermite.EditMergeRequestRequest); ok {
				edits = append(edits, edit)
			}
		}
		require.Len(t, edits, 1)
		req := edits[0]
		assert.Equal(t, "alpha", req.GetRepo())
		assert.EqualValues(t, 2, req.GetNumber())
		assert.Equal(t, "main", req.GetTargetBranch())
		assert.Equal(t, "new title", req.GetTitle())
		assert.Nil(t, req.Description)
	})
	for _, tc := range []struct{ feature, message string }{
		{"merge_requests.edit", "cannot change the target of merge requests"},
		{"merge_requests.retarget", "cannot edit merge requests"},
	} {
		t.Run("only "+tc.feature, func(t *testing.T) {
			f := versionFake(tc.feature)
			require.ErrorContains(t, runCLI(t, envFor(f.serve(t)), "", args...).err, tc.message)
			calls, _ := f.snapshot()
			assert.NotContains(t, calls, "EditMergeRequest")
			assert.Equal(t, []string{"GetVersion"}, calls)
		})
	}
}
