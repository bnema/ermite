// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

// Over the real store: after a rename, the journal shows the entries the
// repository wrote under its old name under its new name, filtered by the
// new name too. An entry without an ID belongs to no repository, not even the
// one of its name. A repository that takes the old name gets none of them.
func TestInboxJournalKeepsTheEntriesOfARenamedRepository(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close(ctx)) })
	at := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().Return(at).Maybe()
	old, renamed := name(t, "proj"), name(t, "proj-renamed")
	id, newcomer := domain.NewRepoID(), domain.NewRepoID()
	require.NoError(t, db.Create(ctx, domain.Repo{ID: id, Name: old, CreatedAt: at.Add(-48 * time.Hour), Visibility: domain.VisibilityPrivate}))
	journal := db.Journal()
	for _, e := range []domain.JournalEntry{
		{At: at.Add(-3 * time.Hour), Repo: old, Kind: domain.JournalTagCreated, Ref: "no-id"},
		{At: at.Add(-2 * time.Hour), Repo: old, RepoID: id, Kind: domain.JournalTagCreated, Ref: "v2"},
	} {
		require.NoError(t, journal.Append(ctx, e))
	}
	in := usecase.NewInbox(usecase.InboxConfig{Meta: db, MergeRequests: db.MergeRequests(), Issues: db.Issues(), Clock: clock, Journal: journal})
	refs := func(want domain.RepoName, entries []domain.JournalEntry) []string {
		var out []string
		for _, e := range entries {
			assert.Equal(t, want, e.Repo, "shown under the current name")
			out = append(out, e.Ref)
		}
		return out
	}
	page, err := in.ListActivity(ctx, domain.Owner(), ports.ActivityQuery{Since: at.Add(-24 * time.Hour), Repo: old})
	require.NoError(t, err)
	assert.Equal(t, []string{"v2"}, refs(old, page.Entries), "an entry without an ID matches no repository by its name")

	_, err = db.Rename(ctx, id, old, renamed)
	require.NoError(t, err)
	j, err := in.Journal(ctx, domain.Owner(), 24*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, []string{"v2"}, refs(renamed, j.Entries))
	page, err = in.ListActivity(ctx, domain.Owner(), ports.ActivityQuery{Since: at.Add(-24 * time.Hour), Repo: renamed})
	require.NoError(t, err)
	assert.Equal(t, []string{"v2"}, refs(renamed, page.Entries))

	require.NoError(t, db.Create(ctx, domain.Repo{ID: newcomer, Name: old, CreatedAt: at.Add(-time.Hour), Visibility: domain.VisibilityPrivate}))
	page, err = in.ListActivity(ctx, domain.Owner(), ports.ActivityQuery{Since: at.Add(-24 * time.Hour), Repo: old})
	require.NoError(t, err)
	assert.Empty(t, page.Entries, "the newcomer under the old name gets none")
}
