// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

// The pass gives an older entry the ID of the live repository of its name
// only when that repository existed at the time of the entry, then writes
// the marker; a second start reads the marker and does nothing.
func TestFillJournalRepoIDs(t *testing.T) {
	ctx := t.Context()
	store, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.WithoutCancel(ctx)) })
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	parse := func(s string) domain.RepoName {
		n, err := domain.ParseRepoName(s)
		require.NoError(t, err)
		return n
	}
	live := domain.Repo{ID: domain.NewRepoID(), Name: parse("live"), CreatedAt: at.Add(-time.Hour), Visibility: domain.VisibilityPrivate}
	again := domain.Repo{ID: domain.NewRepoID(), Name: parse("again"), CreatedAt: at.Add(time.Hour), Visibility: domain.VisibilityPrivate}
	for _, r := range []domain.Repo{live, again} {
		require.NoError(t, store.Create(ctx, r))
	}
	j := store.Journal()
	for _, e := range []domain.JournalEntry{
		{At: at, Repo: live.Name, Kind: domain.JournalTagCreated, Ref: "live"},
		{At: at.Add(-2 * time.Hour), Repo: live.Name, Kind: domain.JournalTagCreated, Ref: "before-live"},
		{At: at, Repo: again.Name, Kind: domain.JournalTagCreated, Ref: "before-again"},
		{At: at, Repo: parse("gone"), Kind: domain.JournalTagCreated, Ref: "gone"},
	} {
		require.NoError(t, j.Append(ctx, e))
	}

	require.NoError(t, fillJournalRepoIDs(ctx, j, store))
	got, err := j.ListSince(ctx, at.Add(-24*time.Hour), "", domain.RepoName{}, nil, 10)
	require.NoError(t, err)
	ids := map[string]domain.RepoID{}
	for _, e := range got.Entries {
		ids[e.Ref] = e.RepoID
	}
	assert.Equal(t, map[string]domain.RepoID{"live": live.ID, "before-live": "", "before-again": "", "gone": ""}, ids)
	ready, err := store.JournalIDsFilled(ctx)
	require.NoError(t, err)
	assert.True(t, ready)

	done := mocks.NewJournalIDFillStore(t)
	done.EXPECT().JournalIDsFilled(mock.Anything).Return(true, nil).Once()
	require.NoError(t, fillJournalRepoIDs(ctx, done, mocks.NewRepoMetaStore(t)))
}

// A pass that fails leaves the marker unset: the next start runs it again.
func TestFillJournalRepoIDsFailureLeavesTheMarker(t *testing.T) {
	ctx := t.Context()
	boom := errors.New("boom")
	meta := mocks.NewRepoMetaStore(t)
	meta.EXPECT().List(mock.Anything).Return(nil, nil)
	store := mocks.NewJournalIDFillStore(t)
	store.EXPECT().JournalIDsFilled(mock.Anything).Return(false, nil)
	store.EXPECT().FillRepoIDs(mock.Anything, mock.Anything).Return(0, boom).Once()
	require.ErrorIs(t, fillJournalRepoIDs(ctx, store, meta), boom)

	store.EXPECT().FillRepoIDs(mock.Anything, mock.Anything).Return(0, nil).Once()
	store.EXPECT().MarkJournalIDsFilled(mock.Anything).Return(boom).Once()
	require.ErrorIs(t, fillJournalRepoIDs(ctx, store, meta), boom)
}

// GO-001: Y (baz) is created, then X (foo); an entry written under foo before
// the entries carried an ID is filled with X's ID at startup. X is renamed to
// x2 and Y takes foo: the entry stays X's, under x2, and neither foo nor a
// token limited to Y reads it.
func TestJournalEntryWithoutIDStaysWithItsRepositoryAcrossRenames(t *testing.T) {
	ctx := t.Context()
	store, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.WithoutCancel(ctx)) })
	at := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	parse := func(s string) domain.RepoName {
		n, err := domain.ParseRepoName(s)
		require.NoError(t, err)
		return n
	}
	foo, baz, x2 := parse("foo"), parse("baz"), parse("x2")
	y := domain.Repo{ID: domain.NewRepoID(), Name: baz, CreatedAt: at.Add(-72 * time.Hour), Visibility: domain.VisibilityPrivate}
	x := domain.Repo{ID: domain.NewRepoID(), Name: foo, CreatedAt: at.Add(-48 * time.Hour), Visibility: domain.VisibilityPrivate}
	for _, r := range []domain.Repo{y, x} {
		require.NoError(t, store.Create(ctx, r))
	}
	j := store.Journal()
	require.NoError(t, j.Append(ctx, domain.JournalEntry{At: at.Add(-time.Hour), Repo: foo, Kind: domain.JournalTagCreated, Ref: "private"}))
	require.NoError(t, fillJournalRepoIDs(ctx, j, store))
	_, err = store.Rename(ctx, x.ID, x2)
	require.NoError(t, err)
	_, err = store.Rename(ctx, y.ID, foo)
	require.NoError(t, err)

	clock := mocks.NewClock(t)
	clock.EXPECT().Now().Return(at).Maybe()
	in := usecase.NewInbox(usecase.InboxConfig{Meta: store, MergeRequests: store.MergeRequests(), Issues: store.Issues(), Clock: clock, Journal: j})
	since := at.Add(-24 * time.Hour)
	page, err := in.ListActivity(ctx, domain.Owner(), ports.ActivityQuery{Since: since, Repo: foo})
	require.NoError(t, err)
	assert.Empty(t, page.Entries, "Y under foo does not get X's entry")
	page, err = in.ListActivity(ctx, domain.Owner(), ports.ActivityQuery{Since: since, Repo: x2})
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	assert.Equal(t, "private", page.Entries[0].Ref)
	assert.Equal(t, x2, page.Entries[0].Repo)

	onlyY := domain.TokenPrincipal(domain.Token{ID: "t", Label: "agent", Scopes: []domain.Scope{domain.ScopeJournalRead}, RepoIDs: []domain.RepoID{y.ID}, ReposRestricted: true})
	page, err = in.ListActivity(ctx, onlyY, ports.ActivityQuery{Since: since})
	require.NoError(t, err)
	assert.Empty(t, page.Entries, "a token limited to Y reads none of X's entries")
	page, err = in.ListActivity(ctx, onlyY, ports.ActivityQuery{Since: since, Repo: foo})
	require.NoError(t, err)
	assert.Empty(t, page.Entries)
}
