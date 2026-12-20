// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// A repository deleted and created again under its name has another ID: it
// shares no merge lock with the old one, while one ID stays serialized.
func TestRecreatedRepositoryHasItsOwnMergeLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		old, cur := domain.RepoID("old-id"), domain.RepoID("new-id")
		m := NewMergeRequests(MergeRequestsConfig{})
		// tryLock takes the lock of id, giving up once the fake clock passes a
		// second: only a lock that is held makes it wait that long.
		tryLock := func(id domain.RepoID) error {
			wait, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			return m.WithMergeLock(wait, id, func() error { return nil })
		}
		require.NoError(t, m.WithMergeLock(ctx, old, func() error {
			assert.NoError(t, tryLock(cur), "the replacement takes its own lock")
			assert.ErrorIs(t, tryLock(old), context.DeadlineExceeded, "the old repository stays locked")
			return nil
		}))
		m.mu.Lock()
		defer m.mu.Unlock()
		assert.Len(t, m.locks, 2)
	})
}

// The auto-merge evaluator keeps an entry per ID: the intent of the old
// repository neither covers nor drops the one of its replacement.
func TestRecreatedRepositoryHasItsOwnAutoMergeEntry(t *testing.T) {
	ctx := context.Background()
	old, cur := domain.RepoID("old-id"), domain.RepoID("new-id")
	a := NewAutoMerge(ctx, AutoMergeConfig{})
	defer a.Close(ctx)

	a.OnAutoMergeEnabled(ctx, old)
	got, found := a.next()
	require.True(t, found)
	require.Equal(t, old, got) // running

	a.OnAutoMergeEnabled(ctx, cur)
	assert.Empty(t, a.again, "not a second pass of the old repository")
	got, found = a.next()
	require.True(t, found)
	assert.Equal(t, cur, got, "queued on its own")

	a.forget(old) // the old repository is gone
	assert.True(t, a.pending[cur], "the replacement keeps its intent")
	assert.False(t, a.pending[old])
}

// The mergeability reconciler queues each ID on its own.
func TestRecreatedRepositoryHasItsOwnMergeabilityEntry(t *testing.T) {
	ctx := context.Background()
	old, cur := domain.RepoID("old-id"), domain.RepoID("new-id")
	s := NewMergeability(ctx, MergeabilityConfig{})
	defer s.Close(ctx)

	s.OnOpened(ctx, old, domain.MergeRequest{Number: 1})
	got, found := s.next()
	require.True(t, found)
	require.Equal(t, old, got) // running

	s.OnOpened(ctx, cur, domain.MergeRequest{Number: 1})
	assert.Empty(t, s.again, "not a second pass of the old repository")
	got, found = s.next()
	require.True(t, found)
	assert.Equal(t, cur, got, "queued on its own")

	s.OnOpened(ctx, old, domain.MergeRequest{Number: 2})
	assert.True(t, s.again[old], "the old repository is asked again")
	assert.False(t, s.again[cur])
}
