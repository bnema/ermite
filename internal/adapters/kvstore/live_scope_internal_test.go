// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// An ID whose reservation still names a name that now holds another ID reads
// nothing: the languages, releases and traffic of A, all still stored under
// its scope, are not served once repo/<name> holds B.
func TestReadsByIDSkipANameHoldingAnotherID(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	n := mustRepoName(t, "proj")
	a := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: a, Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	require.NoError(t, s.Languages().Put(ctx, a, pinLanguages(t, n)))
	fillReleases(t, s, n)
	hit := domain.TrafficHit{Repo: n, Kind: domain.TrafficView, At: rekeyCreated}
	require.NoError(t, s.Traffic().Record(ctx, []domain.TrafficHit{hit}))
	from, to := rekeyCreated.Truncate(24*time.Hour), rekeyCreated.Add(24*time.Hour)

	// A reads its data while the name holds it.
	_, ok, err := s.Languages().Get(ctx, a)
	require.NoError(t, err)
	require.True(t, ok)
	rels, err := s.Releases().ListReleases(ctx, a)
	require.NoError(t, err)
	require.NotEmpty(t, rels)
	days, err := s.Traffic().Daily(ctx, a, from, to)
	require.NoError(t, err)
	require.NotEmpty(t, days)

	// repo/<name> now holds B; A's reservation is left in place.
	b := domain.NewRepoID()
	rec, err := encodeRepo(domain.Repo{ID: b, Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated})
	require.NoError(t, err)
	require.NoError(t, s.PutRawForTest(ctx, string(repoKey(n)), rec))
	_, ok = s.db.Get(ctx, repoIDKey(scopeOf(a)))
	require.True(t, ok, "A keeps its reservation")

	_, ok, err = s.Languages().Get(ctx, a)
	require.NoError(t, err)
	assert.False(t, ok)
	rels, err = s.Releases().ListReleases(ctx, a)
	require.NoError(t, err)
	assert.Empty(t, rels)
	days, err = s.Traffic().Daily(ctx, a, from, to)
	require.NoError(t, err)
	assert.Empty(t, days)
}

// The same for the reads of CI and of the dependency records: A's ref tip and
// dependency record, still stored under its scope, read domain.ErrNotFound
// once repo/<name> holds B.
func TestCIAndDepsReadsByIDSkipANameHoldingAnotherID(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	n := mustRepoName(t, "proj")
	a := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: a, Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	const ref = "refs/heads/main"
	sha := strings.Repeat("a", 40)
	require.NoError(t, s.CI().WriteRefTips(ctx, n, a, []domain.CIRefTip{{Repo: n, RepoID: a, Ref: ref, Sha: sha, Actor: "root"}}, nil))
	_, err := s.Deps().MutateForRepo(ctx, n, a, func(r *domain.RepoDeps) (bool, error) { r.Base().MR = 7; return true, nil })
	require.NoError(t, err)

	// A reads its data while the name holds it.
	tip, err := s.CI().GetRefTip(ctx, a, ref)
	require.NoError(t, err)
	require.Equal(t, sha, tip.Sha)
	deps, err := s.Deps().Get(ctx, a)
	require.NoError(t, err)
	require.Equal(t, int64(7), deps.Base().MR)

	// repo/<name> now holds B; A's reservation is left in place.
	b := domain.NewRepoID()
	rec, err := encodeRepo(domain.Repo{ID: b, Name: n, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated})
	require.NoError(t, err)
	require.NoError(t, s.PutRawForTest(ctx, string(repoKey(n)), rec))
	_, ok := s.db.Get(ctx, repoIDKey(scopeOf(a)))
	require.True(t, ok, "A keeps its reservation")

	_, err = s.CI().GetRefTip(ctx, a, ref)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.Deps().Get(ctx, a)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}
