// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
)

// FillRepoIDs gives the entries without an ID the one resolve returns for
// their name and time, keeps every other field, leaves the entries with an
// ID and those resolve gives none as they are, and fills nothing the second
// time.
func TestJournalFillRepoIDs(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	j := s.Journal()
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	a, b := name(t, "alpha"), name(t, "beta")
	idA, idOther := domain.NewRepoID(), domain.NewRepoID()
	head, err := domain.ParseObjectID("abababababababababababababababababababab")
	require.NoError(t, err)
	legacy := domain.JournalEntry{At: base, Repo: a, Kind: domain.JournalDefaultBranchPush, Actor: "owner", Ref: "main", Commits: 3, More: true, Commit: head, Summary: "s", Title: "legacy"}
	for _, e := range []domain.JournalEntry{
		legacy,
		{At: base.Add(time.Hour), Repo: a, RepoID: idOther, Kind: domain.JournalTagCreated, Title: "has-id"},
		{At: base.Add(2 * time.Hour), Repo: b, Kind: domain.JournalTagCreated, Title: "unresolved"},
	} {
		require.NoError(t, j.Append(ctx, e))
	}
	filled, err := j.JournalIDsFilled(ctx)
	require.NoError(t, err)
	assert.False(t, filled)

	type call struct {
		name domain.RepoName
		at   time.Time
	}
	var calls []call
	resolve := func(n domain.RepoName, at time.Time) domain.RepoID {
		calls = append(calls, call{n, at})
		if n == a {
			return idA
		}
		return ""
	}
	n, err := j.FillRepoIDs(ctx, resolve)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []call{{a, base}, {b, base.Add(2 * time.Hour)}}, calls, "only the entries without an ID are resolved")

	got := list(t, j, base, domain.RepoName{}, 10)
	require.Len(t, got, 3)
	want := legacy
	want.RepoID, want.ID = idA, got[2].ID
	assert.Equal(t, want, got[2], "only the ID changes")
	assert.Equal(t, idOther, got[1].RepoID, "an entry with an ID keeps it")
	assert.Empty(t, got[0].RepoID, "an entry resolve gives no ID keeps none")

	calls = nil
	n, err = j.FillRepoIDs(ctx, resolve)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, []call{{b, base.Add(2 * time.Hour)}}, calls)

	require.NoError(t, j.MarkJournalIDsFilled(ctx))
	for _, f := range []func(context.Context) (bool, error){j.JournalIDsFilled, s.JournalIDsFilled} {
		filled, err = f(ctx)
		require.NoError(t, err)
		assert.True(t, filled)
	}
}

// FillRepoIDs writes in batches, each durable: a pass stopped midway keeps
// what it wrote, and the next one fills the rest.
func TestJournalFillRepoIDsResumes(t *testing.T) {
	t.Cleanup(kvstore.SetUpgradeLimitsForTest(64<<10, 16<<10)) // about 250 entries a batch
	s := openStore(t, t.TempDir())
	j := s.Journal()
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	a := name(t, "alpha")
	id := domain.NewRepoID()
	const total = 2500
	for i := range total {
		require.NoError(t, j.Append(context.Background(), domain.JournalEntry{At: base.Add(time.Duration(i) * time.Second), Repo: a, Kind: domain.JournalTagCreated}))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seen := 0
	first, err := j.FillRepoIDs(ctx, func(domain.RepoName, time.Time) domain.RepoID {
		if seen++; seen == 1500 {
			cancel() // stopped after the first chunk was written
		}
		return id
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Positive(t, first)
	assert.Less(t, first, total)

	rest, err := j.FillRepoIDs(context.Background(), func(domain.RepoName, time.Time) domain.RepoID { return id })
	require.NoError(t, err)
	assert.Equal(t, total, first+rest)
	for _, e := range list(t, j, base, domain.RepoName{}, total) {
		assert.Equal(t, id, e.RepoID)
	}
}
