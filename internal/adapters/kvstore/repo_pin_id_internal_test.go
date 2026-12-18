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

// replaceRepo deletes the repository n and creates another one under its name.
func replaceRepo(t *testing.T, s *Store, n domain.RepoName) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.DeleteNamedForTest(ctx, n))
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
}

// A write authorized on a repository that was replaced before its first
// attempt is domain.ErrNotFound and is never staged.
func TestWritePinnedRepoIDRefusesAReplacementBeforeTheFirstAttempt(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := scopeOfRepo(t, s, n).id()
	replaceRepo(t, s, n)
	err := writePinnedRepoID(ctx, s.db, n, id, 5, "test write", func(*kv.Batch, repoScope) error {
		t.Error("staged for the replacement")
		return nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Zero(t, s.CountKeysForTest(ctx, "pin/"))

	err = writePinnedRepoID(ctx, s.db, n, "", 5, "test write", func(*kv.Batch, repoScope) error {
		t.Error("staged without an ID")
		return nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
}

// A repository replaced between the staging and the batch makes the retry
// domain.ErrNotFound: nothing lands under either scope.
func TestWritePinnedRepoIDRefusesAReplacementBetweenRetries(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	first := scopeOfRepo(t, s, n)
	var staged []repoScope
	err := writePinnedRepoID(ctx, s.db, n, first.id(), 5, "test write", func(b *kv.Batch, sc repoScope) error {
		staged = append(staged, sc)
		if len(staged) == 1 {
			replaceRepo(t, s, n)
		}
		b.Put(sc.key("pin/"), []byte("x"))
		return nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, []repoScope{first}, staged)
	assert.Zero(t, s.CountKeysForTest(ctx, "pin/"))
}

// A metadata write to the repository is retried under the same scope; a
// record that moves before every batch exhausts the budget; an error of stage
// stops the write.
func TestWritePinnedRepoIDRetriesAndBudget(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	sc0 := scopeOfRepo(t, s, n)
	touch := func() {
		_, err := s.MutateNamedForTest(ctx, n, func(r *domain.Repo) (bool, error) {
			r.ActiveAt = r.ActiveAt.Add(time.Minute)
			return true, nil
		})
		require.NoError(t, err)
	}

	calls := 0
	err := writePinnedRepoID(ctx, s.db, n, sc0.id(), 5, "test write", func(b *kv.Batch, sc repoScope) error {
		calls++
		if calls == 1 {
			touch()
		}
		b.Put(sc.key("pin/"), []byte("x"))
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	_, ok := s.db.Get(ctx, sc0.key("pin/"))
	assert.True(t, ok)

	calls = 0
	err = writePinnedRepoID(ctx, s.db, n, sc0.id(), 3, "test write", func(b *kv.Batch, sc repoScope) error {
		calls++
		touch()
		b.Put(sc.key("pin2/"), []byte("x"))
		return nil
	})
	require.ErrorIs(t, err, domain.ErrConflict)
	assert.Equal(t, 3, calls)
	assert.Zero(t, s.CountKeysForTest(ctx, "pin2/"))

	err = writePinnedRepoID(ctx, s.db, n, sc0.id(), 3, "test write", func(b *kv.Batch, sc repoScope) error {
		b.Put(sc.key("pin3/"), []byte("x"))
		return domain.ErrInvalid
	})
	require.ErrorIs(t, err, domain.ErrInvalid)
	assert.Zero(t, s.CountKeysForTest(ctx, "pin3/"))
}
