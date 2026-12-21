// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite-actions/expr"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
)

// stripIDs removes the numeric and node ids that are derived from a name
// (stableID of the workflow or of a merge request): they stay as stored.
func stripIDs(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if k == "id" || k == "node_id" || k == "workflow_id" {
				delete(x, k)
				continue
			}
			x[k] = stripIDs(val)
		}
	case []any:
		for i := range x {
			x[i] = stripIDs(x[i])
		}
	}
	return v
}

func decodeContext(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(s), &m))
	return stripIDs(m).(map[string]any)
}

// A github context stored under a former name of the repository, given the
// current name, is the context the run would have under that name: every
// name, URL and workflow_ref, in the event payload too. Texts that are not
// names (a description that holds the old name) are left alone.
func TestWithCurrentNameRewritesEveryNameOfTheRepository(t *testing.T) {
	t.Parallel()
	c := &CI{cfg: CIConfig{Owner: "owner", PublicURL: "https://forge.example:8443", Retention: 90 * 24 * time.Hour}}
	oldName, err := domain.ParseRepoName("old")
	require.NoError(t, err)
	newName, err := domain.ParseRepoName("fresh")
	require.NoError(t, err)
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	repoAs := func(n domain.RepoName) domain.Repo {
		return domain.Repo{ID: "0123456789abcdef0123456789abcdef", Name: n, Visibility: domain.VisibilityPrivate, Description: "the old repository", CreatedAt: at}
	}
	runAs := func(n domain.RepoName) domain.CIRun {
		return domain.CIRun{
			Repo: n, ID: 7, Number: 3, Attempt: 1, WorkflowPath: ".github/workflows/ci.yml", WorkflowName: "ci",
			Event: "pull_request", Ref: "refs/pull/2/merge", Sha: "a", Actor: "owner", CreatedAt: at,
		}
	}
	mr := domain.MergeRequest{Number: 2, Source: "feat", Target: "main", State: domain.MRStateOpen, Author: "owner", CreatedAt: at, UpdatedAt: at}
	head, err := domain.ParseObjectID(strings.Repeat("1", 40))
	require.NoError(t, err)
	base, err := domain.ParseObjectID(strings.Repeat("2", 40))
	require.NoError(t, err)
	facts := func() pushFacts {
		return pushFacts{defaultBranch: "main", pull: &pullFacts{mr: mr, action: domain.PullOpened, head: head, base: base, merge: head}}
	}
	dispatch := func() pushFacts {
		return pushFacts{defaultBranch: "main", custom: &customEvent{name: eventDispatch, inputs: map[string]string{
			"source_url": "https://forge.example:8443/owner/old/releases",
		}}}
	}
	for name, f := range map[string]func() pushFacts{"pull_request": facts, "workflow_dispatch": dispatch} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stored := c.githubJSON(t.Context(), repoAs(oldName), runAs(oldName), f())
			want := c.githubJSON(t.Context(), repoAs(newName), runAs(newName), f())
			v, err := expr.FromJSON([]byte(stored))
			require.NoError(t, err)
			got := c.withCurrentName(v.(*expr.Dictionary), newName)
			gotJSON := expr.ToJSON(got)
			assert.Equal(t, decodeContext(t, want), decodeContext(t, gotJSON))
			if name != "workflow_dispatch" {
				assert.NotContains(t, gotJSON, "owner/old")
			}
			assert.Contains(t, gotJSON, "the old repository", "a description is not a name")

			same := c.withCurrentName(v.(*expr.Dictionary), oldName)
			assert.Same(t, v, expr.Value(same), "the current name: the stored context as it is")
		})
	}
}

// A dependency run has no github.repository: its context is not touched.
func TestWithCurrentNameWithoutRepository(t *testing.T) {
	t.Parallel()
	c := &CI{cfg: CIConfig{Owner: "owner", PublicURL: "https://forge.example"}}
	n, err := domain.ParseRepoName("new")
	require.NoError(t, err)
	d := expr.NewDictionary()
	assert.Same(t, d, c.withCurrentName(d, n))
}

// A trigger of a repository renamed between the push and its planning still
// runs, under the name the repository has now; one deleted meanwhile (another
// created under its name has another ID) does not.
func TestTriggerOfARenamedRepositoryIsKept(t *testing.T) {
	t.Parallel()
	oldName, err := domain.ParseRepoName("old")
	require.NoError(t, err)
	newName, err := domain.ParseRepoName("fresh")
	require.NoError(t, err)
	meta := mocks.NewRepoMetaStore(t)
	meta.EXPECT().GetByID(mock.Anything, domain.RepoID("id-1")).Return(domain.Repo{ID: "id-1", Name: newName}, nil).Once()
	meta.EXPECT().GetByID(mock.Anything, domain.RepoID("id-gone")).Return(domain.Repo{}, domain.ErrNotFound).Once()
	c := &CI{cfg: CIConfig{Meta: meta}}

	repo, ok := c.triggerRepo(t.Context(), ciTrigger{repo: oldName, repoID: "id-1"})
	require.True(t, ok, "renamed since the push: the same repository")
	assert.Equal(t, newName, repo.Name)

	_, ok = c.triggerRepo(t.Context(), ciTrigger{repo: oldName, repoID: "id-gone"})
	assert.False(t, ok)
}

// A reference to a former name of a repository of the server finds that
// repository by the ID the rename record holds; a stored resolution of this
// server is served from the repository of its ID, never from the name.
func TestErmiteRepoOfFollowsTheRenameRecord(t *testing.T) {
	t.Parallel()
	oldName, err := domain.ParseRepoName("shared")
	require.NoError(t, err)
	newName, err := domain.ParseRepoName("shared2")
	require.NoError(t, err)
	renamed := domain.Repo{ID: "id-1", Name: newName}
	ref := actionRef{owner: "Owner", repo: "Shared", ref: "main"}

	t.Run("a former name", func(t *testing.T) {
		t.Parallel()
		meta := mocks.NewRepoMetaStore(t)
		meta.EXPECT().Get(mock.Anything, oldName).Return(domain.Repo{}, domain.ErrNotFound).Once()
		meta.EXPECT().LookupFormerName(mock.Anything, oldName).Return(renamed.ID, nil).Once()
		meta.EXPECT().GetByID(mock.Anything, renamed.ID).Return(renamed, nil).Once()
		c := &CI{cfg: CIConfig{Owner: "owner", Meta: meta}}
		repo, ok, err := c.ermiteRepoOf(t.Context(), ref)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, renamed, repo)
	})
	t.Run("no record", func(t *testing.T) {
		t.Parallel()
		meta := mocks.NewRepoMetaStore(t)
		meta.EXPECT().Get(mock.Anything, oldName).Return(domain.Repo{}, domain.ErrNotFound).Once()
		meta.EXPECT().LookupFormerName(mock.Anything, oldName).Return("", domain.ErrNotFound).Once()
		c := &CI{cfg: CIConfig{Owner: "owner", Meta: meta}}
		_, ok, err := c.ermiteRepoOf(t.Context(), ref)
		require.NoError(t, err)
		assert.False(t, ok, "github.com serves it")
	})
	t.Run("a stored resolution", func(t *testing.T) {
		t.Parallel()
		meta := mocks.NewRepoMetaStore(t)
		meta.EXPECT().GetByID(mock.Anything, domain.RepoID("id-gone")).Return(domain.Repo{}, domain.ErrNotFound).Once()
		c := &CI{cfg: CIConfig{Owner: "owner", Meta: meta}}
		_, ok, err := c.resolvedRepoOf(t.Context(), ref, domain.CIActionResolution{Source: domain.CIActionErmite, RepoID: "id-gone"})
		require.NoError(t, err)
		assert.False(t, ok, "its repository is gone: the name is not looked up")
	})
}

// The contexts of a job planned before a rename are given under the current
// name: the github context and the job keys of the run's repository, in their
// order; the job keys of a workflow of another repository are left alone.
func TestContextsWithCurrentName(t *testing.T) {
	t.Parallel()
	c := &CI{cfg: CIConfig{Owner: "owner", PublicURL: "https://forge.example"}}
	cur, err := domain.ParseRepoName("fresh")
	require.NoError(t, err)
	const own = `{"github":{"repository":"owner/old","workflow_ref":"owner/old/.github/workflows/a.yml@refs/heads/main"},` +
		`"job":{"check_run_id":5,"workflow_ref":"owner/old/.github/workflows/a.yml@refs/heads/main","workflow_sha":"s","workflow_repository":"owner/old","workflow_file_path":".github/workflows/a.yml"},"vars":{}}`
	got := c.contextsWithCurrentName(own, cur)
	assert.JSONEq(t, `{"github":{"repository":"owner/fresh","workflow_ref":"owner/fresh/.github/workflows/a.yml@refs/heads/main"},`+
		`"job":{"check_run_id":5,"workflow_ref":"owner/fresh/.github/workflows/a.yml@refs/heads/main","workflow_sha":"s","workflow_repository":"owner/fresh","workflow_file_path":".github/workflows/a.yml"},"vars":{}}`, got)
	assert.Contains(t, got, `"job":{"check_run_id":5,"workflow_ref"`, "the order of the job keys is kept")

	const callee = `{"github":{"repository":"owner/old"},"job":{"workflow_ref":"owner/lib/.github/workflows/l.yml@v1","workflow_repository":"owner/lib"}}`
	got = c.contextsWithCurrentName(callee, cur)
	assert.JSONEq(t, `{"github":{"repository":"owner/fresh"},"job":{"workflow_ref":"owner/lib/.github/workflows/l.yml@v1","workflow_repository":"owner/lib"}}`, got)

	same := `{"github":{"repository":"owner/fresh"}}`
	assert.Equal(t, same, c.contextsWithCurrentName(same, cur), "not renamed: as stored")
	assert.Equal(t, "not json", c.contextsWithCurrentName("not json", cur))
}

// A URL is rewritten only where it names the whole former repository path:
// not a repository whose name starts with it, not the former path inside
// another path, not a suffix that is not ".git". A query, a fragment and the
// case of the stored names do not stop it.
func TestRenamedURLsMatchWholePaths(t *testing.T) {
	t.Parallel()
	c := &CI{cfg: CIConfig{Owner: "owner", PublicURL: "https://forge.example"}}
	cur, err := domain.ParseRepoName("fresh")
	require.NoError(t, err)
	r, ok := c.renamedURLs("owner/old", cur)
	require.True(t, ok)
	for in, want := range map[string]string{
		"https://forge.example/owner/old":                        "https://forge.example/owner/fresh",
		"https://forge.example/owner/old/commit/abc":             "https://forge.example/owner/fresh/commit/abc",
		"https://forge.example/owner/old.git":                    "https://forge.example/owner/fresh.git",
		"https://forge.example/owner/old?tab=ci":                 "https://forge.example/owner/fresh?tab=ci",
		"https://forge.example/owner/old#readme":                 "https://forge.example/owner/fresh#readme",
		"https://forge.example/owner/old.git?x=1":                "https://forge.example/owner/fresh.git?x=1",
		"https://forge.example/-/github/api/repos/owner/old{/x}": "https://forge.example/-/github/api/repos/owner/fresh{/x}",
		"git://forge.example/owner/old.git":                      "git://forge.example/owner/fresh.git",
		"git@forge.example:owner/old.git":                        "git@forge.example:owner/fresh.git",
		// Left alone.
		"https://forge.example/owner/oldx":                    "https://forge.example/owner/oldx",
		"https://forge.example/owner/old.gitx":                "https://forge.example/owner/old.gitx",
		"https://forge.example/owner/old-two/commit/abc":      "https://forge.example/owner/old-two/commit/abc",
		"https://forge.example/owner/other/owner/old":         "https://forge.example/owner/other/owner/old",
		"https://elsewhere.example/owner/old":                 "https://elsewhere.example/owner/old",
		"https://forge.example/-/github/api/repos/owner/oldx": "https://forge.example/-/github/api/repos/owner/oldx",
	} {
		assert.Equal(t, want, r.url(in), in)
	}

	// The names of a repository object, whatever their case; another
	// repository object (a name that starts with the former one) is kept.
	obj := func(name, full string) *expr.Dictionary {
		d := expr.NewDictionary()
		d.Add("name", expr.String(name))
		d.Add("full_name", expr.String(full))
		return d
	}
	got := r.value(obj("Old", "Owner/Old")).(*expr.Dictionary)
	n, _ := got.Get("name")
	f, _ := got.Get("full_name")
	assert.Equal(t, expr.String("fresh"), n)
	assert.Equal(t, expr.String("owner/fresh"), f)
	got = r.value(obj("oldx", "owner/oldx")).(*expr.Dictionary)
	n, _ = got.Get("name")
	assert.Equal(t, expr.String("oldx"), n)

	// The job keys too, whatever their case, and only for the whole name.
	ctxs := `{"github":{"repository":"owner/old"},"job":{"workflow_ref":"Owner/Old/.github/workflows/a.yml@main","workflow_repository":"Owner/Old"}}`
	assert.JSONEq(t, `{"github":{"repository":"owner/fresh"},"job":{"workflow_ref":"owner/fresh/.github/workflows/a.yml@main","workflow_repository":"owner/fresh"}}`,
		c.contextsWithCurrentName(ctxs, cur))
	ctxs = `{"github":{"repository":"owner/old"},"job":{"workflow_ref":"owner/oldx/.github/workflows/a.yml@main","workflow_repository":"owner/oldx"}}`
	assert.JSONEq(t, `{"github":{"repository":"owner/fresh"},"job":{"workflow_ref":"owner/oldx/.github/workflows/a.yml@main","workflow_repository":"owner/oldx"}}`,
		c.contextsWithCurrentName(ctxs, cur))
}

// A store error while following a rename record is returned: the reference is
// neither served by this server nor sent to github.com.
func TestErmiteRepoOfReturnsStoreErrors(t *testing.T) {
	t.Parallel()
	name, err := domain.ParseRepoName("shared")
	require.NoError(t, err)
	ref := actionRef{owner: "owner", repo: "shared", ref: "main", uses: "owner/shared@main"}
	boom := errors.New("store unavailable")
	// Each case is asked twice: ermiteRepoOf, then resolveAction.
	for _, tt := range []struct {
		name   string
		expect func(meta *mocks.RepoMetaStore)
	}{
		{"LookupFormerName", func(meta *mocks.RepoMetaStore) {
			meta.EXPECT().LookupFormerName(mock.Anything, name).Return("", boom).Times(2)
		}},
		{"GetByID", func(meta *mocks.RepoMetaStore) {
			meta.EXPECT().LookupFormerName(mock.Anything, name).Return("id-1", nil).Times(2)
			meta.EXPECT().GetByID(mock.Anything, domain.RepoID("id-1")).Return(domain.Repo{}, boom).Times(2)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			meta := mocks.NewRepoMetaStore(t)
			meta.EXPECT().Get(mock.Anything, name).Return(domain.Repo{}, domain.ErrNotFound)
			tt.expect(meta)
			remote := mocks.NewGitRemote(t) // github.com: no call expected
			c := &CI{cfg: CIConfig{Owner: "owner", Meta: meta, Remote: remote}, remoteSlots: make(chan struct{}, 1), remoteCache: newRefsCache()}

			_, _, err := c.ermiteRepoOf(t.Context(), ref)
			require.ErrorIs(t, err, boom)
			_, msg, err := c.resolveAction(t.Context(), domain.CIJob{RunID: 1, RunAttempt: 1}, ref, c.newRemoteRefs(1), pusherAccess{})
			require.ErrorIs(t, err, boom)
			assert.Empty(t, msg)
		})
	}
}
