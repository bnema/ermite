// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
)

func TestAutoMergePendingIndex(t *testing.T) {
	ctx := context.Background()
	name, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	repo := domain.RepoID("proj-id")
	store := mocks.NewMergeRequestStore(t)
	meta := mocks.NewRepoMetaStore(t)
	a := NewAutoMerge(ctx, AutoMergeConfig{Store: store, Meta: meta})
	defer a.Close(ctx)
	// No expectations: an unindexed kick must not read either store.
	a.OnRepoChanged(ctx, repo)
	_, found := a.next()
	require.False(t, found)
	a.OnAutoMergeEnabled(ctx, repo)
	a.OnRepoChanged(ctx, repo)
	got, found := a.next()
	require.True(t, found)
	require.Equal(t, repo, got)
	meta.EXPECT().GetByID(mock.Anything, repo).Return(domain.Repo{ID: repo, Name: name}, nil).Once()
	store.EXPECT().ListOpen(mock.Anything, repo).Return(nil, nil).Once()
	require.True(t, a.evaluate(repo))
	require.NotContains(t, a.pending, repo)
	a.mu.Lock()
	delete(a.running, repo)
	a.mu.Unlock()
	a.OnRepoChanged(ctx, repo)
	_, found = a.next()
	require.False(t, found)
}

func TestAutoMergeEnableDuringEmptyScanKeepsPending(t *testing.T) {
	ctx := context.Background()
	name, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	repo := domain.RepoID("proj-id")
	store := mocks.NewMergeRequestStore(t)
	meta := mocks.NewRepoMetaStore(t)
	a := NewAutoMerge(ctx, AutoMergeConfig{Store: store, Meta: meta})
	defer a.Close(ctx)
	a.OnAutoMergeEnabled(ctx, repo)
	_, found := a.next()
	require.True(t, found)
	meta.EXPECT().GetByID(mock.Anything, repo).Return(domain.Repo{ID: repo, Name: name}, nil).Once()
	store.EXPECT().ListOpen(mock.Anything, repo).Run(func(context.Context, domain.RepoID) {
		// The returned empty snapshot predates this newly enabled intent.
		a.OnAutoMergeEnabled(ctx, repo)
	}).Return(nil, nil).Once()
	require.True(t, a.evaluate(repo))
	require.True(t, a.pending[repo])
	require.True(t, a.again[repo])
}

func TestAutoMergeStartupFillsPendingIndex(t *testing.T) {
	ctx := context.Background()
	name, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	repo := domain.RepoID("proj-id")
	store := mocks.NewMergeRequestStore(t)
	meta := mocks.NewRepoMetaStore(t)
	// The open merge requests name their repository: discovery resolves it
	// to its ID once, and the pass that follows reads it by ID.
	store.EXPECT().ListOpenAll(mock.Anything).Return([]domain.MergeRequest{{Repo: name, AutoMerge: &domain.AutoMerge{}}, {Repo: name, AutoMerge: &domain.AutoMerge{}}}, nil).Once()
	meta.EXPECT().Get(mock.Anything, name).Return(domain.Repo{ID: repo, Name: name}, nil).Once()
	scanned := make(chan struct{})
	meta.EXPECT().GetByID(mock.Anything, repo).Run(func(context.Context, domain.RepoID) { close(scanned) }).Return(domain.Repo{}, domain.ErrNotFound).Once()
	a := NewAutoMerge(ctx, AutoMergeConfig{Store: store, Meta: meta})
	a.Start()
	defer a.Close(ctx)
	select {
	case <-scanned:
	case <-time.After(5 * time.Second):
		t.Fatal("startup did not scan the pending repository")
	}
	a.Close(ctx) // the pass is over: a repository gone has its mark dropped
	a.mu.Lock()
	pending := a.pending[repo]
	a.mu.Unlock()
	require.False(t, pending, "a repository gone keeps no mark")
}

// A repository that cannot be read at startup is not skipped: discovery is
// tried again, and the intent is picked up once the read succeeds.
func TestAutoMergeStartupRetriesARepositoryReadFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		name, err := domain.ParseRepoName("proj")
		require.NoError(t, err)
		repo := domain.RepoID("proj-id")
		store := mocks.NewMergeRequestStore(t)
		meta := mocks.NewRepoMetaStore(t)
		store.EXPECT().ListOpenAll(mock.Anything).Return([]domain.MergeRequest{{Repo: name, AutoMerge: &domain.AutoMerge{}}}, nil).Times(2)
		meta.EXPECT().Get(mock.Anything, name).Return(domain.Repo{}, domain.ErrUnavailable).Once()
		meta.EXPECT().Get(mock.Anything, name).Return(domain.Repo{ID: repo, Name: name}, nil).Once()
		scanned := make(chan struct{})
		meta.EXPECT().GetByID(mock.Anything, repo).Run(func(context.Context, domain.RepoID) { close(scanned) }).Return(domain.Repo{}, domain.ErrNotFound).Once()
		a := NewAutoMerge(ctx, AutoMergeConfig{Store: store, Meta: meta})
		a.Start()
		defer a.Close(ctx)
		<-scanned // the fake clock runs the backoff; a missed intent blocks the bubble
	})
}

// Close during the backoff of the startup discovery returns at once: the wait
// for the next attempt follows the evaluator's context.
func TestAutoMergeCloseDuringStartupBackoffReturnsPromptly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		name, err := domain.ParseRepoName("proj")
		require.NoError(t, err)
		store := mocks.NewMergeRequestStore(t)
		meta := mocks.NewRepoMetaStore(t)
		store.EXPECT().ListOpenAll(mock.Anything).Return([]domain.MergeRequest{{Repo: name, AutoMerge: &domain.AutoMerge{}}}, nil).Once()
		meta.EXPECT().Get(mock.Anything, name).Return(domain.Repo{}, domain.ErrUnavailable).Once()
		a := NewAutoMerge(ctx, AutoMergeConfig{Store: store, Meta: meta})
		a.Start()
		synctest.Wait() // the first attempt failed: discovery waits for its backoff
		start := time.Now()
		a.Close(ctx)
		require.Zero(t, time.Since(start), "Close waited for the backoff")
	})
}

// A repository that can never be read stops the startup discovery after its
// bounded attempts, each but the last followed by a backoff.
func TestAutoMergeStartupGivesUpAfterBoundedAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		name, err := domain.ParseRepoName("proj")
		require.NoError(t, err)
		store := mocks.NewMergeRequestStore(t)
		meta := mocks.NewRepoMetaStore(t)
		attempts := mergeabilityRetries + 1
		store.EXPECT().ListOpenAll(mock.Anything).Return([]domain.MergeRequest{{Repo: name, AutoMerge: &domain.AutoMerge{}}}, nil).Times(attempts)
		meta.EXPECT().Get(mock.Anything, name).Return(domain.Repo{}, domain.ErrUnavailable).Times(attempts)
		var waits []time.Duration // only the discovery goroutine arms them
		after := func(d time.Duration) <-chan time.Time {
			waits = append(waits, d)
			ch := make(chan time.Time, 1)
			ch <- time.Now()
			return ch
		}
		a := NewAutoMerge(ctx, AutoMergeConfig{Store: store, Meta: meta, After: after})
		a.Start()
		defer a.Close(ctx)
		synctest.Wait() // discovery ran every attempt and returned
		require.Len(t, waits, mergeabilityRetries)
		for i, d := range waits {
			require.Equal(t, mergeBackoff(i+1), d)
		}
	})
}

func TestManualPendingChecksMessage(t *testing.T) {
	err := checksPolicy([]domain.CICheck{{Name: "build", Status: domain.CIQueued}})
	require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	require.EqualError(t, err, "failed precondition: checks have not finished: build")
	require.NotContains(t, err.Error(), "auto-merge")
	require.NotErrorIs(t, err, errAutoMergeWait)
	require.NoError(t, checksPolicy(nil))
}
