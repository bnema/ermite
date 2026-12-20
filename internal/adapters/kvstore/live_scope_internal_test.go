// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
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
