// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// renameLive renames the live repository l from old to newName as the store
// would, makes the new name resolve to it, and feeds RepoRenamed.
func (r *eventRig) renameLive(l *liveRepo, old, newName domain.RepoName) {
	l.set(func(repo *domain.Repo) { repo.Name = newName })
	r.meta.EXPECT().Get(mock.Anything, newName).RunAndReturn(func(context.Context, domain.RepoName) (domain.Repo, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.repo, nil
	}).Maybe()
	repo := l.repo
	r.feed <- domain.RepoRenamed{RepoID: repo.ID, OldName: old, Repo: newName, At: now, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt}
}

// pushLive feeds a push to the live repository l under its current name; a
// sentinel push proves, like quiet, that nothing came before it.
func (r *eventRig) pushLive(l *liveRepo, oid string) {
	l.mu.Lock()
	repo := l.repo
	l.mu.Unlock()
	r.feed <- domain.PushEvent{
		Repo: repo.Name, Updates: []domain.RefUpdate{{Old: domain.ZeroOID, New: oid, Ref: "refs/heads/main"}}, At: now,
		RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt,
	}
}

// quietLive is quiet for a live repository, whatever its name now.
func (w *watcher) quietLive(t *testing.T, r *eventRig, l *liveRepo) {
	t.Helper()
	r.pushLive(l, sentinelOID)
	e := w.next(t)
	push, ok := e.Event.(domain.PushEvent)
	if !ok || push.Updates[0].New != sentinelOID {
		t.Fatalf("expected nothing before the sentinel, got %+v", e)
	}
}

// expectRenamedThenEnded requires w to have received exactly the rename and then to have
// ended with domain.ErrNotFound; it returns that error.
func expectRenamedThenEnded(t *testing.T, w *watcher, newName domain.RepoName) error {
	t.Helper()
	synctest.Wait()
	require.Len(t, w.got, 1, "the rename, then nothing")
	e := <-w.got
	ev, ok := e.Event.(domain.RepoRenamed)
	require.True(t, ok, "the rename is delivered: %+v", e.Event)
	assert.Equal(t, newName, ev.Repo)
	require.NotNil(t, e.Repo, "with the repository as it is now")
	assert.Equal(t, newName, e.Repo.Name)
	select {
	case err := <-w.done:
		require.ErrorIs(t, err, domain.ErrNotFound)
		return err
	default:
		t.Fatal("the watch did not end")
	}
	return nil
}

// A watch of "repo:<old>" receives the rename, then ends, whatever its other
// topics; "home" and "owner" receive it and carry on.
func TestWatchRepoTopicEndsAfterTheRename(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		p      domain.Principal
		topics []string
	}{
		{"repository topic", domain.Root(), []string{"repo:old"}},
		{"repository and home topics", tokenPrincipal(domain.ScopeRepoRead), []string{"repo:old", "home"}},
		{"repository and owner topics", domain.Owner(), []string{"repo:old", "owner"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r := newEventRig(t, 0)
				l, old := r.liveRepo("old", domain.VisibilityPublic, now)
				newName := name(t, "new")
				w := r.watch(ctx, tc.p, ports.WatchParams{Topics: tc.topics})
				home := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
				owner := r.watch(ctx, domain.Owner(), ports.WatchParams{Topics: []string{"owner"}})
				synctest.Wait()
				require.Equal(t, 3, r.events.Watchers())

				r.renameLive(l, old, newName)
				err := expectRenamedThenEnded(t, w, newName)
				assert.Contains(t, err.Error(), `repository "old" was renamed to "new"`)
				assert.Equal(t, 2, r.events.Watchers(), "its slot is released")

				for _, other := range []*watcher{home, owner} {
					ev, ok := other.next(t).Event.(domain.RepoRenamed)
					require.True(t, ok)
					assert.Equal(t, old, ev.OldName)
				}
				home.quietLive(t, r, l)
			})
		})
	}
}

// Who may not read the repository is told nothing of its rename on home.
func TestWatchRenameFollowsVisibility(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := newEventRig(t, 0)
		l, old := r.liveRepo("old", domain.VisibilityPrivate, now)
		newName := name(t, "new")
		other := r.repo("other", domain.VisibilityPublic)
		anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
		limited := r.watch(ctx, tokenPrincipal(domain.ScopeRepoRead, "other"), ports.WatchParams{})
		root := r.watch(ctx, domain.Root(), ports.WatchParams{})
		synctest.Wait()
		require.Equal(t, 3, r.events.Watchers())

		r.renameLive(l, old, newName)
		require.IsType(t, domain.RepoRenamed{}, root.next(t).Event)
		anon.quiet(t, r, other)
		limited.quiet(t, r, other)
	})
}

// A watch that follows the repository by its new name, resumed before the
// rename, gets the rename replayed and goes on; a watch of a repository
// renamed while it lagged ends after its gap.
func TestWatchRenameReplayAndGap(t *testing.T) {
	t.Parallel()
	t.Run("replayed to a watch of the new name", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			l, old := r.liveRepo("old", domain.VisibilityPublic, now)
			newName := name(t, "new")
			first := r.watch(ctx, domain.Root(), ports.WatchParams{})
			synctest.Wait()
			r.pushLive(l, oidA)
			mark := first.next(t).ID
			r.renameLive(l, old, newName)
			require.IsType(t, domain.RepoRenamed{}, first.next(t).Event)

			w := r.watch(ctx, domain.Root(), ports.WatchParams{Topics: []string{"repo:new"}, ResumeAfter: mark})
			require.IsType(t, domain.RepoRenamed{}, w.next(t).Event)
			w.quietLive(t, r, l)
		})
	})

	t.Run("renamed while lagging", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 1)
			l, old := r.liveRepo("old", domain.VisibilityPublic, now)
			w, blocked, release := r.laggingWatch(ctx, domain.Root(), ports.WatchParams{Topics: []string{"repo:old"}})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.pushLive(l, oidA)
			<-blocked
			r.renameLive(l, old, name(t, "new"))
			r.pushLive(l, oidA)
			synctest.Wait()
			close(release)
			synctest.Wait()
			require.Len(t, w.got, 1, "the gap, then nothing")
			assert.True(t, (<-w.got).Gap)
			select {
			case err := <-w.done:
				require.ErrorIs(t, err, domain.ErrNotFound)
			default:
				t.Fatal("the watch did not end")
			}
		})
	})
}
