// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/secretbox"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// A batch of checks only is bound to the repository its scope was read from:
// staged before the repository is deleted and created again under its name,
// it fails, and leaves no check under the old ID. A new check guards the
// repository record; a stored one is required at the version read, without
// rewriting the record.
func TestCICheckOnlyBatchGuardsItsRepository(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("stored=%v", stored), func(t *testing.T) {
			ctx := context.Background()
			s := openInternal(t)
			repo := mustRepoName(t, "proj")
			old := domain.NewRepoID()
			require.NoError(t, s.Create(ctx, domain.Repo{ID: old, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
			ci := s.CI()
			sha := strings.Repeat("a", 40)
			ck := domain.CICheck{ID: "job", Repo: repo, Sha: sha, Name: "build", Status: domain.CIQueued, RunID: 1, JobID: "job", Attempt: 1, CreatedAt: rekeyCreated}
			if stored {
				_, err := ci.Apply(ctx, ports.CIWrite{RepoID: old, Checks: []domain.CICheck{ck}})
				require.NoError(t, err)
				ck.Status = domain.CIInProgress
			}

			var b kv.Batch
			scopes := newRepoScopes(s.db)
			w := ports.CIWrite{RepoID: old, Checks: []domain.CICheck{ck}}
			guarded, err := ci.stageRecords(ctx, &b, scopes, w, newRepoPin(w))
			require.NoError(t, err)
			assert.Equal(t, !stored, guarded[repo], "a new check guards the repository record")
			for r := range guarded {
				require.NoError(t, scopes.guard(ctx, &b, r))
			}

			require.NoError(t, s.DeleteNamedForTest(ctx, repo))
			require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
			_, err = s.db.Apply(ctx, &b)
			require.ErrorIs(t, err, kv.ErrConflict)
			_, ok := s.db.Get(ctx, checkKey(scopeOf(old), sha, ck.ID))
			assert.False(t, ok, "no check under the old ID")
			n := 0
			for range s.db.Snapshot(ctx).Prefix(ctx, []byte(checkPrefix)) {
				n++
			}
			assert.Zero(t, n)
		})
	}
}

// A secret sealed by secretbox for a repository and for one of its
// environments, stored by name by a schema 16 build, still opens after the
// re-key: the additional data names the repository (SettingsScope.Key), not
// the scope of the key it moved to.
func TestRekeyKeepsSealedSecretsOpenable(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	require.NoError(t, err)
	repo := mustRepoName(t, "proj")
	repoID := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: repoID, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	box, err := secretbox.New(bytes.Repeat([]byte{7}, secretbox.KeyLen))
	require.NoError(t, err)
	st := s.Settings()
	_, err = st.CreateEnvironment(ctx, repo, repoID, "Prod", rekeyCreated)
	require.NoError(t, err)
	scopes := []domain.SettingsScope{domain.RepoScope(repo), domain.EnvironmentScope(repo, "Prod")}
	for _, sc := range scopes {
		sealed := box.Seal([]byte("value of "+sc.Key()), domain.SecretAAD(sc, "TOKEN"))
		_, err = st.PutSecret(ctx, sc, repoID, "TOKEN", sealed, rekeyCreated)
		require.NoError(t, err)
	}
	unrekeyCI(t, s)
	for _, k := range []string{"secret/r/proj/TOKEN", "secret/e/proj/prod/TOKEN"} {
		_, ok := s.db.Get(ctx, []byte(k))
		require.True(t, ok, "the schema 16 store holds %q by name", k)
	}
	require.NoError(t, s.Close(ctx))

	s, err = Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close(ctx) })
	v, _ := readSchemaInternal(t, s)
	require.Equal(t, uint32(schemaDirsPending), v)
	sc := scopeOfRepo(t, s, repo)
	for _, k := range []string{"secret/r/" + string(sc) + "/TOKEN", "secret/e/" + string(sc) + "/prod/TOKEN"} {
		_, ok := s.db.Get(ctx, []byte(k))
		assert.True(t, ok, "moved to %q", k)
	}
	for _, scope := range scopes {
		sec, err := s.Settings().GetSealedSecret(ctx, scope, "TOKEN")
		require.NoError(t, err)
		plain, err := box.Open(sec.Sealed, domain.SecretAAD(scope, "TOKEN"))
		require.NoError(t, err, scope.Key())
		assert.Equal(t, "value of "+scope.Key(), string(plain))
	}
}

// A ciopen/ entry left behind by a repository deleted and created again under
// its name names the run by the name only: ListOpenRuns reads it under the
// scope of the new repository, finds no run there and skips it, while the
// runs of the new repository are listed.
func TestListOpenRunsSkipsAnEntryOfARecreatedRepository(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, "proj")
	old := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: old, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	ci := s.CI()
	draft := func(id, number int64) ports.CIRunDraft {
		return ports.CIRunDraft{Run: domain.CIRun{Repo: repo, ID: id, Number: number, Attempt: 1, WorkflowPath: "w.yml", Status: domain.CIQueued, CreatedAt: rekeyCreated}}
	}
	stale, err := ci.CreateRun(ctx, repo, ci.RepoIDForTest(t, repo), "w.yml", draft)
	require.NoError(t, err)
	staleRun, ok := s.db.Get(ctx, runKey(scopeOf(old), stale.Run.ID))
	require.True(t, ok)

	require.NoError(t, s.DeleteNamedForTest(ctx, repo))
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	// What a delete that missed them would leave: the index entry naming the
	// old scope, and the run under the old ID.
	var b kv.Batch
	b.Put(openKey(stale.Run.ID), []byte(scopeOf(old)))
	b.Put(runKey(scopeOf(old), stale.Run.ID), staleRun.Value)
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)
	fresh, err := ci.CreateRun(ctx, repo, ci.RepoIDForTest(t, repo), "w.yml", draft)
	require.NoError(t, err)

	open, err := ci.ListOpenRuns(ctx)
	require.NoError(t, err)
	var ids []string
	for _, r := range open {
		ids = append(ids, fmt.Sprint(r.ID))
	}
	assert.Equal(t, []string{fmt.Sprint(fresh.Run.ID)}, ids)
}

// A repository replaced under its name while CreateRun builds the draft of
// its first attempt fails the run with domain.ErrNotFound: the retry does not
// move it to the new repository, no run id is taken, and the run numbers of
// the new repository's workflow do not start.
func TestCreateRunDoesNotMoveToAReplacedRepository(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, "proj")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	ci := s.CI()
	seq, seqOK := s.db.Get(ctx, []byte(runSeqKey))
	calls := 0
	_, err := ci.CreateRun(ctx, repo, ci.RepoIDForTest(t, repo), "w.yml", func(id, number int64) ports.CIRunDraft {
		calls++
		if calls == 1 {
			require.NoError(t, s.DeleteNamedForTest(ctx, repo))
			require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
		}
		return ports.CIRunDraft{Run: domain.CIRun{Repo: repo, ID: id, Number: number, Attempt: 1, WorkflowPath: "w.yml", Status: domain.CIQueued, CreatedAt: rekeyCreated}}
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, 1, calls, "no draft for the new repository")

	after, afterOK := s.db.Get(ctx, []byte(runSeqKey))
	assert.Equal(t, seqOK, afterOK)
	assert.Equal(t, seq.Version, after.Version, "no run id taken")
	sc := scopeOfRepo(t, s, repo)
	_, ok := s.db.Get(ctx, runNumKey(sc, "w.yml"))
	assert.False(t, ok, "the workflow of the new repository has no run number")
	ids, err := ci.RunIDs(ctx, scopeOfRepo(t, s, repo).id())
	require.NoError(t, err)
	assert.Empty(t, ids)
	n := 0
	for range s.db.Snapshot(ctx).Prefix(ctx, []byte(runPrefix)) {
		n++
	}
	assert.Zero(t, n)
}

// A repository replaced under its name before CreateRun is called is
// domain.ErrNotFound: the run of the old one is not stored in the new one,
// and build is never called.
func TestCreateRunRefusesARepositoryReplacedBeforeTheCall(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, "proj")
	old := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: old, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	require.NoError(t, s.DeleteNamedForTest(ctx, repo))
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	ci := s.CI()
	_, err := ci.CreateRun(ctx, repo, old, "w.yml", func(id, number int64) ports.CIRunDraft {
		t.Fatal("build called for a replaced repository")
		return ports.CIRunDraft{}
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	ids, err := ci.RunIDs(ctx, scopeOfRepo(t, s, repo).id())
	require.NoError(t, err)
	assert.Empty(t, ids)
	_, ok := s.db.Get(ctx, []byte(runSeqKey))
	assert.False(t, ok, "no run id taken")
}
