// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"strings"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// pinLanguages is a language record of the repository n.
func pinLanguages(t *testing.T, n domain.RepoName) domain.RepoLanguages {
	t.Helper()
	commit, err := domain.ParseObjectID(strings.Repeat("ab", 20))
	require.NoError(t, err)
	return domain.RepoLanguages{Repo: n, RepoCreatedAt: rekeyCreated, Commit: commit, Version: domain.LanguagesVersion, ComputedAt: rekeyCreated,
		Languages: []domain.LanguageBytes{{Name: "Go", Bytes: 1}}}
}

// MutateForRepo on a repository replaced before its first attempt is
// domain.ErrNotFound: fn never runs and the replacement is not touched.
func TestMutateForRepoRefusesAReplacementBeforeTheFirstAttempt(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	old := scopeOfRepo(t, s, n).id()
	replaceRepo(t, s, n)
	_, err := s.MutateForRepo(ctx, n, old, func(r *domain.Repo) (bool, error) {
		t.Error("mutated the replacement")
		r.Description = "stale"
		return true, nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.MutateForRepo(ctx, n, "", func(*domain.Repo) (bool, error) {
		t.Error("mutated without an ID")
		return true, nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	got, err := s.Get(ctx, n)
	require.NoError(t, err)
	assert.Empty(t, got.Description)
	assert.NotEqual(t, old, got.ID)
}

// A repository replaced between the first attempt of MutateForRepo and its
// batch makes the retry domain.ErrNotFound: fn runs once, on the repository
// authorized, and the replacement is not touched.
func TestMutateForRepoRefusesAReplacementBetweenRetries(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	old := scopeOfRepo(t, s, n).id()
	calls := 0
	_, err := s.MutateForRepo(ctx, n, old, func(r *domain.Repo) (bool, error) {
		calls++
		assert.Equal(t, old, r.ID)
		if calls == 1 {
			replaceRepo(t, s, n)
		}
		r.Description = "stale"
		return true, nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, 1, calls)
	got, err := s.Get(ctx, n)
	require.NoError(t, err)
	assert.Empty(t, got.Description)
	assert.NotEqual(t, old, got.ID)
}

// A repository fenced for deletion is domain.ErrNotFound to MutateForRepo,
// and one fenced between the read and the batch makes the batch fail.
func TestMutateForRepoRefusesAFencedRepository(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	id := scopeOfRepo(t, s, n).id()
	_, err := s.MutateForRepo(ctx, n, id, func(r *domain.Repo) (bool, error) {
		if _, err := s.fenceRepo(ctx, n, id); err != nil {
			return false, err
		}
		r.Description = "late"
		return true, nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.MutateForRepo(ctx, n, id, func(*domain.Repo) (bool, error) {
		t.Error("mutated a fenced repository")
		return true, nil
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
}

// Delete of a repository replaced before it starts is domain.ErrNotFound and
// deletes nothing: the replacement keeps its record and its data. A missing
// repository is not an error.
func TestDeleteLeavesAReplacementBeforeTheFirstAttempt(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	old := scopeOfRepo(t, s, n).id()
	replaceRepo(t, s, n)
	cur := scopeOfRepo(t, s, n)
	require.NoError(t, s.Languages().Put(ctx, cur.id(), pinLanguages(t, n)))

	require.ErrorIs(t, s.Delete(ctx, n, old), domain.ErrNotFound)
	got, err := s.Get(ctx, n)
	require.NoError(t, err)
	assert.Equal(t, cur.id(), got.ID)
	assert.False(t, repoFenced(ctx, s.db, cur), "the replacement is not fenced")
	require.NoError(t, s.Delete(ctx, mustRepoName(t, "missing"), old))
	_, ok, err := s.Languages().Get(ctx, scopeOfRepo(t, s, n).id())
	require.NoError(t, err)
	assert.True(t, ok, "the data of the replacement is kept")

	require.ErrorIs(t, s.Delete(ctx, n, ""), domain.ErrInvalid)
}

// A repository replaced after Delete fenced it, before its listing, makes
// the listing conflict (deleteFenced); the next attempt of Delete (fenceRepo)
// finds the replacement and stops there with domain.ErrNotFound: it never
// fences or deletes it.
func TestDeleteLeavesAReplacementBetweenRetries(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	old := scopeOfRepo(t, s, n)
	sc, err := s.fenceRepo(ctx, n, old.id())
	require.NoError(t, err)
	require.Equal(t, old, sc)
	replaceRepo(t, s, n) // another delete finishes the fenced one; the name is taken again
	cur := scopeOfRepo(t, s, n)
	require.NoError(t, s.Languages().Put(ctx, cur.id(), pinLanguages(t, n)))

	require.ErrorIs(t, s.deleteFenced(ctx, n, sc), kv.ErrConflict)
	sc, err = s.fenceRepo(ctx, n, old.id())
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Empty(t, sc, "the replacement is not fenced")
	require.ErrorIs(t, s.Delete(ctx, n, old.id()), domain.ErrNotFound)

	got, err := s.Get(ctx, n)
	require.NoError(t, err)
	assert.Equal(t, cur.id(), got.ID)
	assert.False(t, repoFenced(ctx, s.db, cur))
	_, ok, err := s.Languages().Get(ctx, scopeOfRepo(t, s, n).id())
	require.NoError(t, err)
	assert.True(t, ok)
}

// Languages.Put and Languages.Delete authorized on a repository replaced
// before their first attempt write nothing under either scope.
func TestLanguagesRefuseAReplacementBeforeTheFirstAttempt(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	old := scopeOfRepo(t, s, n).id()
	replaceRepo(t, s, n)
	require.ErrorIs(t, s.Languages().Put(ctx, old, pinLanguages(t, n)), domain.ErrNotFound)
	assert.Zero(t, s.CountKeysForTest(ctx, languagesPrefix))

	cur := scopeOfRepo(t, s, n).id()
	require.NoError(t, s.Languages().Put(ctx, cur, pinLanguages(t, n)))
	require.NoError(t, s.Languages().Delete(ctx, n, old))
	assert.Equal(t, 1, s.CountKeysForTest(ctx, languagesPrefix), "the record of the replacement is kept")
}

// The staging of Languages.Put and Languages.Delete, retried after the
// repository was replaced, is domain.ErrNotFound: nothing lands on the
// replacement, and its record is not deleted.
func TestLanguagesRefuseAReplacementBetweenRetries(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	old := scopeOfRepo(t, s, n).id()
	val, err := encodeRepoLanguages(pinLanguages(t, n))
	require.NoError(t, err)
	staged := 0
	err = writePinnedRepoID(ctx, s.db, n, old, repoMutationTries, "store languages", func(b *kv.Batch, sc repoScope) error {
		staged++
		if staged == 1 {
			replaceRepo(t, s, n)
		}
		return stagePutLanguages(val)(b, sc)
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, 1, staged)
	assert.Zero(t, s.CountKeysForTest(ctx, languagesPrefix))

	cur := scopeOfRepo(t, s, n).id()
	require.NoError(t, s.Languages().Put(ctx, cur, pinLanguages(t, n)))
	staged = 0
	err = writePinnedRepoID(ctx, s.db, n, cur, repoMutationTries, "delete languages", func(b *kv.Batch, sc repoScope) error {
		staged++
		if staged == 1 {
			replaceRepo(t, s, n)
			require.NoError(t, s.Languages().Put(ctx, scopeOfRepo(t, s, n).id(), pinLanguages(t, n)))
		}
		return stageDeleteLanguages(b, sc)
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, 1, staged)
	assert.Equal(t, 1, s.CountKeysForTest(ctx, languagesPrefix), "the record of the replacement is kept")
}
