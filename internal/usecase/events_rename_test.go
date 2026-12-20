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
	r.feed <- domain.RepoRenamed{RepoID: repo.ID, OldName: old, Repo: newName, At: now, Visibility: repo.Visibility, Previous: repo.Visibility, CreatedAt: repo.CreatedAt}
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

// hideAndRename makes the public live repository l private and renames it
// from old to newName in one update, and feeds what Repos.Update publishes:
// RepoUpdated under the old name, then RepoRenamed.
func (r *eventRig) hideAndRename(l *liveRepo, old, newName domain.RepoName) {
	l.set(func(repo *domain.Repo) { repo.Visibility = domain.VisibilityPrivate })
	r.feed <- domain.RepoUpdated{
		Repo: old, RepoID: l.repo.ID, At: now,
		Visibility: domain.VisibilityPrivate, Previous: domain.VisibilityPublic, CreatedAt: l.repo.CreatedAt,
	}
	r.renameLive(l, old, newName)
}

// requireHiddenNotice requires the next event of w to be the notice that the
// repository became private, under the name the watcher could read.
func requireHiddenNotice(t *testing.T, w *watcher, old domain.RepoName) {
	t.Helper()
	e := w.next(t)
	up, ok := e.Event.(domain.RepoUpdated)
	require.True(t, ok, "the notice: %+v", e.Event)
	assert.Equal(t, old, up.Repo)
	require.NotNil(t, e.Repo)
	assert.Equal(t, old, e.Repo.Name, "the name the watcher could read, not the new private one")
	assert.Equal(t, domain.VisibilityPrivate, e.Repo.Visibility)
}

// A repository made private and renamed in one update tells the watchers who
// could read it only that it became private, under its old name: never its
// new name, even when the watch lags and reads the repository once both
// updates are stored.
func TestWatchHiddenAndRenamedNeverTellsTheNewName(t *testing.T) {
	t.Parallel()
	t.Run("one update", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			l, old := r.liveRepo("old", domain.VisibilityPublic, now)
			other := r.repo("other", domain.VisibilityPublic)
			anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())

			r.hideAndRename(l, old, name(t, "new"))
			requireHiddenNotice(t, anon, old)
			anon.quiet(t, r, other)
		})
	})

	t.Run("two quick updates and a lagging watch", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			l, old := r.liveRepo("old", domain.VisibilityPublic, now)
			other := r.repo("other", domain.VisibilityPublic)
			w, blocked, release := r.laggingWatch(ctx, domain.Anonymous(), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.push(other, 1)
			<-blocked

			l.set(func(repo *domain.Repo) { repo.Visibility = domain.VisibilityPrivate })
			r.feed <- domain.RepoUpdated{
				Repo: old, RepoID: l.repo.ID, At: now,
				Visibility: domain.VisibilityPrivate, Previous: domain.VisibilityPublic, CreatedAt: now,
			}
			r.renameLive(l, old, name(t, "new")) // a second Update, before the watch reads the first
			synctest.Wait()
			close(release)
			requireHiddenNotice(t, w, old)
			w.quiet(t, r, other)
		})
	})
}

// renameWithVisibility renames the live repository l from old to newName and
// sets its visibility to vis in one update, and feeds what Repos.Update
// publishes: RepoUpdated under the old name, then RepoRenamed.
func (r *eventRig) renameWithVisibility(l *liveRepo, old, newName domain.RepoName, vis domain.Visibility) {
	before := l.repo.Visibility
	l.set(func(repo *domain.Repo) { repo.Visibility, repo.Name = vis, newName })
	r.meta.EXPECT().Get(mock.Anything, newName).RunAndReturn(func(context.Context, domain.RepoName) (domain.Repo, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.repo, nil
	}).Maybe()
	if vis != before {
		r.feed <- domain.RepoUpdated{Repo: old, RepoID: l.repo.ID, At: now, Visibility: vis, Previous: before, CreatedAt: l.repo.CreatedAt}
	}
	r.feed <- domain.RepoRenamed{
		RepoID: l.repo.ID, OldName: old, Repo: newName, At: now,
		Visibility: vis, Previous: before, CreatedAt: l.repo.CreatedAt,
	}
}

// nextRenamed requires the next event of w to be the rename to newName and
// returns it.
func nextRenamed(t *testing.T, w *watcher, newName domain.RepoName) domain.RepoRenamed {
	t.Helper()
	e := w.next(t)
	ev, ok := e.Event.(domain.RepoRenamed)
	require.True(t, ok, "the rename: %+v", e.Event)
	assert.Equal(t, newName, ev.Repo)
	require.NotNil(t, e.Repo)
	assert.Equal(t, newName, e.Repo.Name)
	return ev
}

// RepoRenamed tells the old name only to the watchers who could read the
// repository under it: a private repository made public and renamed in one
// update reaches anonymous watchers without its former, private, name.
func TestWatchRenameTellsTheOldNameToWhoCouldReadIt(t *testing.T) {
	t.Parallel()
	t.Run("public to public: the old name is told", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			l, old := r.liveRepo("old", domain.VisibilityPublic, now)
			newName := name(t, "new")
			anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
			owner := r.watch(ctx, domain.Owner(), ports.WatchParams{Topics: []string{"home"}})
			synctest.Wait()
			require.Equal(t, 2, r.events.Watchers())

			r.renameWithVisibility(l, old, newName, domain.VisibilityPublic)
			assert.Equal(t, old, nextRenamed(t, anon, newName).OldName)
			assert.Equal(t, old, nextRenamed(t, owner, newName).OldName)
			anon.quietLive(t, r, l)
		})
	})

	t.Run("private to public: the old name is told to the owner only", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			l, old := r.liveRepo("old", domain.VisibilityPrivate, now)
			newName := name(t, "new")
			anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
			owner := r.watch(ctx, domain.Owner(), ports.WatchParams{Topics: []string{"home"}})
			synctest.Wait()
			require.Equal(t, 2, r.events.Watchers())

			r.renameWithVisibility(l, old, newName, domain.VisibilityPublic)
			// The update is replayed as the repository is now: public, under
			// its new name, which anyone may read.
			for _, w := range []*watcher{anon, owner} {
				e := w.next(t)
				require.IsType(t, domain.RepoUpdated{}, e.Event)
				require.NotNil(t, e.Repo)
				assert.Equal(t, newName, e.Repo.Name)
			}
			assert.True(t, nextRenamed(t, anon, newName).OldName.IsZero(), "the private former name is withheld")
			assert.Equal(t, old, nextRenamed(t, owner, newName).OldName)
			anon.quietLive(t, r, l)
		})
	})

	t.Run("private to private: anonymous watchers get nothing", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			l, old := r.liveRepo("old", domain.VisibilityPrivate, now)
			newName := name(t, "new")
			other := r.repo("other", domain.VisibilityPublic)
			anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
			owner := r.watch(ctx, domain.Owner(), ports.WatchParams{Topics: []string{"home"}})
			synctest.Wait()
			require.Equal(t, 2, r.events.Watchers())

			r.renameWithVisibility(l, old, newName, domain.VisibilityPrivate)
			assert.Equal(t, old, nextRenamed(t, owner, newName).OldName)
			anon.quiet(t, r, other)
		})
	})
}
