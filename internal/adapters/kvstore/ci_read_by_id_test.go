// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// The reads of CI and of the dependency records go by repository ID: once a
// repository is deleted and another is created under its name, the old ID
// reads domain.ErrNotFound everywhere, and the new one sees none of the old
// records.
func TestCIAndDepsReadsByIDDoNotCrossARecreatedName(t *testing.T) {
	ctx := context.Background()
	s, ci, n := ciRepo(t)
	old := ci.RepoIDForTest(t, n)
	const wf = ".github/workflows/ci.yml"
	d, err := ci.CreateRun(ctx, n, old, wf, draftOf(n, wf, 1))
	require.NoError(t, err)
	sha := d.Run.Sha
	ref := "refs/heads/main"
	require.NoError(t, ci.WriteRefTips(ctx, n, old, []domain.CIRefTip{{Repo: n, RepoID: old, Ref: ref, Sha: sha, Actor: "root"}}, nil))
	require.NoError(t, ci.DisableWorkflow(ctx, n, old, ".github/workflows/off.yml", created))
	_, err = s.Settings().CreateEnvironment(ctx, n, old, "prod", created)
	require.NoError(t, err)
	dep := domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "a/b", Version: "v1.0.0"}
	_, err = s.Deps().MutateForRepo(ctx, n, old, func(r *domain.RepoDeps) (bool, error) { r.Base().MR = 7; return true, nil })
	require.NoError(t, err)
	require.NoError(t, s.Deps().IgnoreForRepo(ctx, n, old, []domain.DepRef{dep}))
	art := domain.CIArtifact{ID: 1, Repo: n, RepoID: old, RunID: d.Run.ID, Attempt: 1, JobID: d.Jobs[0].ID, Name: "dist", MediaType: domain.CIArtifactZip, State: domain.CIArtifactPending, CreatedAt: created, ExpiresAt: created.Add(time.Hour)}
	require.NoError(t, s.Artifacts().ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: n, RepoID: old, Used: 3, Put: []domain.CIArtifact{art}}))

	require.NoError(t, s.DeleteNamedForTest(ctx, n))
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	fresh := ci.RepoIDForTest(t, n)
	require.NotEqual(t, old, fresh)

	// The old ID names nothing.
	_, err = ci.GetRun(ctx, old, d.Run.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = ci.ListRuns(ctx, old, 0, 10)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = ci.RunIDs(ctx, old)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, _, err = ci.ListChecks(ctx, old, sha, 10)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = ci.GetRefTip(ctx, old, ref)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = ci.DisabledWorkflows(ctx, old)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.Settings().ListEnvironments(ctx, old)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, _, err = s.Artifacts().ArtifactUsage(ctx, old)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.Artifacts().RunArtifacts(ctx, old, d.Run.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.Deps().Get(ctx, old)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.Deps().IsIgnored(ctx, old, dep)
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// The new repository starts empty.
	_, err = ci.GetRun(ctx, fresh, d.Run.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	runs, err := ci.ListRuns(ctx, fresh, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, runs)
	checks, _, err := ci.ListChecks(ctx, fresh, sha, 10)
	require.NoError(t, err)
	assert.Empty(t, checks)
	_, err = ci.GetRefTip(ctx, fresh, ref)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	off, err := ci.DisabledWorkflows(ctx, fresh)
	require.NoError(t, err)
	assert.Empty(t, off)
	envs, err := s.Settings().ListEnvironments(ctx, fresh)
	require.NoError(t, err)
	assert.Empty(t, envs)
	used, _, err := s.Artifacts().ArtifactUsage(ctx, fresh)
	require.NoError(t, err)
	assert.Zero(t, used)
	rec, err := s.Deps().Get(ctx, fresh)
	require.NoError(t, err)
	assert.Zero(t, rec.Base().MR)
	assert.Equal(t, fresh, rec.RepoID)
	ignored, err := s.Deps().IsIgnored(ctx, fresh, dep)
	require.NoError(t, err)
	assert.False(t, ignored)
}
