// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// pinRepo is the repository of the writePinnedRepoID tests.
func pinRepo(t *testing.T) (*Store, domain.RepoName) {
	t.Helper()
	s := openInternal(t)
	n := mustRepoName(t, "proj")
	require.NoError(t, s.Create(context.Background(), domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	return s, n
}

// A write whose repository is deleted and created again under its name after
// its first attempt was staged is domain.ErrNotFound: the retry is not staged
// for the new repository, and nothing lands under either scope.
func TestWritePinnedRepoDoesNotMoveToAReplacedRepository(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	first := scopeOfRepo(t, s, n)
	var staged []repoScope
	err := writePinnedRepoID(ctx, s.db, n, first.id(), 5, "test write", func(b *kv.Batch, sc repoScope) error {
		staged = append(staged, sc)
		if len(staged) == 1 {
			require.NoError(t, s.DeleteNamedForTest(ctx, n))
			require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
		}
		b.Put(sc.key("pin/"), []byte("x"))
		return nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, []repoScope{first}, staged, "staged once, for the first repository only")
	assert.Zero(t, s.CountKeysForTest(ctx, "pin/"))
}

// A metadata write to the repository between the staging and the batch is
// retried under the same scope.
func TestWritePinnedRepoRetriesAMetadataWrite(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	sc0 := scopeOfRepo(t, s, n)
	var staged []repoScope
	err := writePinnedRepoID(ctx, s.db, n, sc0.id(), 5, "test write", func(b *kv.Batch, sc repoScope) error {
		staged = append(staged, sc)
		if len(staged) == 1 {
			_, err := s.MutateNamedForTest(ctx, n, func(r *domain.Repo) (bool, error) {
				r.ActiveAt = r.ActiveAt.Add(time.Minute)
				return true, nil
			})
			require.NoError(t, err)
		}
		b.Put(sc.key("pin/"), []byte("x"))
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []repoScope{sc0, sc0}, staged)
	_, ok := s.db.Get(ctx, sc0.key("pin/"))
	assert.True(t, ok)
}

// A repository whose record moves before every batch exhausts the budget:
// domain.ErrConflict after exactly tries attempts. A missing repository is
// domain.ErrNotFound without staging, and an error of stage stops the write.
func TestWritePinnedRepoBudgetAndErrors(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := scopeOfRepo(t, s, n).id()
	calls := 0
	err := writePinnedRepoID(ctx, s.db, n, id, 3, "test write", func(b *kv.Batch, sc repoScope) error {
		calls++
		_, err := s.MutateNamedForTest(ctx, n, func(r *domain.Repo) (bool, error) {
			r.ActiveAt = r.ActiveAt.Add(time.Minute)
			return true, nil
		})
		require.NoError(t, err)
		b.Put(sc.key("pin/"), []byte("x"))
		return nil
	})
	require.ErrorIs(t, err, domain.ErrConflict)
	assert.Equal(t, 3, calls)
	assert.Zero(t, s.CountKeysForTest(ctx, "pin/"))

	err = writePinnedRepoID(ctx, s.db, mustRepoName(t, "missing"), domain.NewRepoID(), 3, "test write", func(*kv.Batch, repoScope) error {
		t.Error("staged for a missing repository")
		return nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)

	boom := domain.ErrInvalid
	err = writePinnedRepoID(ctx, s.db, n, id, 3, "test write", func(b *kv.Batch, sc repoScope) error {
		b.Put(sc.key("pin/"), []byte("x"))
		return boom
	})
	require.ErrorIs(t, err, boom)
	assert.Zero(t, s.CountKeysForTest(ctx, "pin/"))
}

func TestSettingsWriteRetryRejectsAReplacementRepository(t *testing.T) {
	ctx := t.Context()
	s, repo := pinRepo(t)
	first := scopeOfRepo(t, s, repo)
	scope := domain.RepoScope(repo)
	attempts := 0
	err := s.Settings().write(ctx, scope, first, "store variable", func(b *kv.Batch, where string) error {
		attempts++
		if attempts == 1 {
			require.NoError(t, s.DeleteNamedForTest(ctx, repo))
			require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
		}
		b.Put(settingKey(variablePrefix, where, "LATE"), []byte("v"))
		return nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, 1, attempts, "the retry refuses before staging a write")
	assert.Zero(t, s.CountKeysForTest(ctx, variablePrefix))
}
