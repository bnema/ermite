// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

// eventRig is an Events use case fed by a channel the test writes to.
type eventRig struct {
	t             *testing.T
	meta          *mocks.RepoMetaStore
	git           *mocks.GitRepos
	feed          chan domain.Event
	auth          *mocks.Revalidator
	revoked       sync.Map     // token IDs revoked by the test
	revalidations atomic.Int32 // calls to auth.Revalidate
	events        *usecase.Events
}

func newEventRig(t *testing.T, size int) *eventRig {
	t.Helper()
	return newEventRigConfig(t, usecase.EventsConfig{Size: size})
}

func newEventRigConfig(t *testing.T, cfg usecase.EventsConfig) *eventRig {
	t.Helper()
	r := &eventRig{
		t:    t,
		meta: mocks.NewRepoMetaStore(t),
		git:  mocks.NewGitRepos(t),
		feed: make(chan domain.Event, 4096),
		auth: mocks.NewRevalidator(t),
	}
	// Tokens are valid until the test revokes them.
	r.auth.EXPECT().Revalidate(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, p domain.Principal) error {
		r.revalidations.Add(1)
		if _, gone := r.revoked.Load(p.TokenID()); gone {
			return domain.ErrUnauthenticated
		}
		return nil
	}).Maybe()
	cfg.Auth = r.auth
	bus := mocks.NewEventBus(t)
	bus.EXPECT().Subscribe(mock.Anything).RunAndReturn(func(ctx context.Context) <-chan domain.Event {
		go func() { <-ctx.Done(); close(r.feed) }()
		return r.feed
	})
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().Return(now).Maybe()
	r.git.EXPECT().HeadBranch(mock.Anything, mock.Anything).Return("main", nil).Maybe()
	repos := usecase.NewRepos(r.meta, r.git, bus, clock)
	r.events = usecase.NewEvents(context.Background(), repos, bus, clock, cfg)
	t.Cleanup(func() { r.events.Close(context.Background()) })
	return r
}

// repo declares a repository the rig knows.
func (r *eventRig) repo(s string, vis domain.Visibility) domain.RepoName {
	n := name(r.t, s)
	repo := domain.Repo{ID: testRepoID(s), Name: n, Visibility: vis, CreatedAt: now}
	r.meta.EXPECT().Get(mock.Anything, n).Return(repo, nil).Maybe() // repository topics
	r.meta.EXPECT().GetByID(mock.Anything, repo.ID).Return(repo, nil).Maybe()
	return n
}

// eventRepoID is the ID of the repository named n in the rig.
func eventRepoID(n domain.RepoName) domain.RepoID { return testRepoID(n.String()) }

// pushEvent builds the PushEvent the Pushes use case would publish now: it
// carries the repository as the store answers at this moment.
func (r *eventRig) pushEvent(n domain.RepoName, oid, ref string) domain.PushEvent {
	repo, err := r.meta.GetByID(context.Background(), eventRepoID(n))
	require.NoError(r.t, err)
	return domain.PushEvent{
		Repo: n, Updates: []domain.RefUpdate{{Old: domain.ZeroOID, New: oid, Ref: ref}}, At: now,
		RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt,
	}
}

func (r *eventRig) push(n domain.RepoName, i int) {
	r.feed <- r.pushEvent(n, fmt.Sprintf("%040x", i+1), "refs/heads/main")
}

// watcher is a running Watch.
type watcher struct {
	got  chan ports.WatchEvent
	done chan error
}

func (r *eventRig) watch(ctx context.Context, p domain.Principal, params ports.WatchParams) *watcher {
	w := &watcher{got: make(chan ports.WatchEvent, 4096), done: make(chan error, 1)}
	go func() {
		w.done <- r.events.Watch(ctx, p, params, func(e ports.WatchEvent) error {
			w.got <- e
			return nil
		})
	}()
	return w
}

func (w *watcher) next(t *testing.T) ports.WatchEvent {
	t.Helper()
	synctest.Wait() // everything the event can reach has run
	select {
	case e := <-w.got:
		return e
	case err := <-w.done:
		t.Fatalf("watch ended: %v", err)
	default:
		t.Fatal("no event")
	}
	return ports.WatchEvent{}
}

// sentinelOID marks the push events that only prove the ones before them were
// handled.
var sentinelOID = fmt.Sprintf("%040x", 0xfeed)

// quiet proves that the watcher got nothing since its last read: it pushes an
// event on n, which the watcher may see, and requires it to be the next one.
// Events reach a watcher in order, so anything sent before would show up first.
func (w *watcher) quiet(t *testing.T, r *eventRig, n domain.RepoName) {
	t.Helper()
	r.feed <- r.pushEvent(n, sentinelOID, "refs/heads/sentinel")
	e := w.next(t)
	push, ok := e.Event.(domain.PushEvent)
	if !ok || len(push.Updates) != 1 || push.Updates[0].New != sentinelOID {
		t.Fatalf("expected nothing before the sentinel, got %+v", e)
	}
}

func TestWatchLiveAndFiltered(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newEventRig(t, 0)
		pub := r.repo("pub", domain.VisibilityPublic)
		priv := r.repo("priv", domain.VisibilityPrivate)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
		root := r.watch(ctx, domain.Root(), ports.WatchParams{Topics: []string{"home"}})
		scoped := r.watch(ctx, tokenPrincipal(domain.ScopeRepoRead, "other"), ports.WatchParams{})
		onlyPriv := r.watch(ctx, domain.Root(), ports.WatchParams{Topics: []string{"repo:priv"}})
		synctest.Wait()
		require.Equal(t, 4, r.events.Watchers())

		r.push(priv, 1)
		r.push(pub, 2)

		// Anonymous and a token limited to another repository never see priv.
		for name, w := range map[string]*watcher{"anonymous": anon, "scoped": scoped} {
			e := w.next(t)
			assert.Equal(t, pub, e.Event.(domain.PushEvent).Repo, name)
			w.quiet(t, r, pub)
		}
		first, second := root.next(t), root.next(t)
		assert.Equal(t, priv, first.Event.(domain.PushEvent).Repo)
		assert.Equal(t, pub, second.Event.(domain.PushEvent).Repo)
		assert.NotEmpty(t, first.ID)
		assert.NotEqual(t, first.ID, second.ID)

		assert.Equal(t, priv, onlyPriv.next(t).Event.(domain.PushEvent).Repo)
		onlyPriv.quiet(t, r, priv)
	})
}

func TestWatchRechecksAccessPerEvent(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newEventRig(t, 0)
		n := name(t, "flip")
		vis := domain.VisibilityPublic
		var mu sync.Mutex
		r.meta.EXPECT().GetByID(mock.Anything, eventRepoID(n)).RunAndReturn(func(context.Context, domain.RepoID) (domain.Repo, error) {
			mu.Lock()
			defer mu.Unlock()
			return domain.Repo{ID: eventRepoID(n), Name: n, Visibility: vis, CreatedAt: now}, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
		synctest.Wait()
		require.Equal(t, 1, r.events.Watchers())

		r.push(n, 1)
		w.next(t)

		mu.Lock()
		vis = domain.VisibilityPrivate
		mu.Unlock()
		r.push(n, 2)
		w.quiet(t, r, r.repo("open", domain.VisibilityPublic)) // push 2 is not delivered to anonymous
	})
}

func TestWatchDropsIssueEventsOnceIssuesAreOff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newEventRig(t, 16)
		n := name(t, "iss")
		var mu sync.Mutex
		mode := domain.IssuesOwner
		r.meta.EXPECT().GetByID(mock.Anything, eventRepoID(n)).RunAndReturn(func(context.Context, domain.RepoID) (domain.Repo, error) {
			mu.Lock()
			defer mu.Unlock()
			st := domain.DefaultRepoSettings()
			st.Issues = mode
			return domain.Repo{ID: eventRepoID(n), Name: n, Visibility: domain.VisibilityPublic, CreatedAt: now, Settings: st}, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		first := r.watch(ctx, domain.Root(), ports.WatchParams{})
		synctest.Wait()

		r.push(n, 1)
		pushID := first.next(t).ID
		r.feed <- domain.IssueResolved{Issue: domain.Issue{Repo: n, Number: 1}, At: now, RepoID: eventRepoID(n), Visibility: domain.VisibilityPublic, CreatedAt: now}
		_, ok := first.next(t).Event.(domain.IssueResolved)
		require.True(t, ok, "delivered while issues are on")
		r.push(n, 2)
		first.next(t)

		mu.Lock()
		mode = domain.IssuesOff
		mu.Unlock()

		// The replay holds the issue event: it is dropped, the other ones stay.
		w := r.watch(ctx, domain.Root(), ports.WatchParams{ResumeAfter: pushID})
		e := w.next(t)
		_, isPush := e.Event.(domain.PushEvent)
		require.True(t, isPush, "got %T", e.Event)
		w.quiet(t, r, n)

		r.feed <- domain.IssueResolved{Issue: domain.Issue{Repo: n, Number: 2}, At: now, RepoID: eventRepoID(n), Visibility: domain.VisibilityPublic, CreatedAt: now}
		w.quiet(t, r, n)
	})
}

func TestWatchResumeAndGap(t *testing.T) {
	t.Parallel()
	const size = 8
	// Each subtest gets its own bubble and a fresh run of 20 events recorded
	// through a first watcher; the ring then holds the last 8.
	setup := func(t *testing.T) (r *eventRig, n domain.RepoName, ctx context.Context, ids []string) {
		r = newEventRig(t, size)
		n = r.repo("pub", domain.VisibilityPublic)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		first := r.watch(ctx, domain.Root(), ports.WatchParams{})
		synctest.Wait()
		require.Equal(t, 1, r.events.Watchers())
		// One at a time: this watcher must not fall behind the small ring.
		for i := range 20 {
			r.push(n, i)
			ids = append(ids, first.next(t).ID)
		}
		require.Len(t, ids, 20)
		return r, n, ctx, ids
	}

	t.Run("an id that fell out of the buffer gives a gap, then the oldest buffered event", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r, _, ctx, ids := setup(t)
			// 20 events were taken, the buffer holds the last 8: ids[12] is the
			// oldest still present; ids[0] is long gone.
			w := r.watch(ctx, domain.Root(), ports.WatchParams{ResumeAfter: ids[0]})
			gap := w.next(t)
			assert.True(t, gap.Gap)
			assert.Empty(t, gap.ID)
			oldest := w.next(t)
			assert.False(t, oldest.Gap)
			assert.Equal(t, ids[12], oldest.ID)
		})
	})

	t.Run("an unknown id gives a gap", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r, _, ctx, _ := setup(t)
			for _, id := range []string{"nonsense", "zz-1", "-", "0-0"} {
				w := r.watch(ctx, domain.Root(), ports.WatchParams{ResumeAfter: id})
				assert.True(t, w.next(t).Gap, id)
			}
		})
	})

	t.Run("an id of a later run is a gap, not a newer event", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r, _, ctx, _ := setup(t)
			w := r.watch(ctx, domain.Root(), ports.WatchParams{ResumeAfter: "otherboot-999"})
			assert.True(t, w.next(t).Gap)
		})
	})

	t.Run("resume replays the buffered events after the id, then goes live", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r, n, ctx, ids := setup(t)
			w := r.watch(ctx, domain.Root(), ports.WatchParams{ResumeAfter: ids[16]})
			for _, want := range ids[17:] {
				e := w.next(t)
				assert.False(t, e.Gap)
				assert.Equal(t, want, e.ID)
			}
			// Nothing else was replayed: the next event is the one pushed now.
			r.push(n, 98)
			live := w.next(t)
			assert.False(t, live.Gap)
			assert.NotContains(t, ids, live.ID)
		})
	})

	t.Run("resume at the last event replays nothing, then goes live", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r, n, ctx, ids := setup(t)
			w := r.watch(ctx, domain.Root(), ports.WatchParams{ResumeAfter: ids[len(ids)-1]})
			r.push(n, 99)
			e := w.next(t)
			assert.False(t, e.Gap)
			assert.NotContains(t, ids, e.ID, "the first event is the new one, nothing was replayed")
		})
	})
}

func TestWatchTopicErrors(t *testing.T) {
	t.Parallel()
	r := newEventRig(t, 0)
	r.repo("pub", domain.VisibilityPublic)
	r.repo("priv", domain.VisibilityPrivate)
	r.meta.EXPECT().Get(mock.Anything, name(t, "gone")).Return(domain.Repo{}, domain.ErrNotFound).Maybe()
	noop := func(ports.WatchEvent) error { return nil }
	ctx := context.Background()

	for topic, want := range map[string]error{
		"nope":         domain.ErrInvalid,
		"repo:Bad":     domain.ErrInvalidName,
		"repo:":        domain.ErrInvalidName,
		"repo:gone":    domain.ErrNotFound,
		"repo:priv":    domain.ErrNotFound, // hidden from anonymous
		"repo:pub:foo": domain.ErrInvalidName,
	} {
		err := r.events.Watch(ctx, domain.Anonymous(), ports.WatchParams{Topics: []string{topic}}, noop)
		assert.ErrorIs(t, err, want, topic)
	}
}

func TestWatchEndsCleanly(t *testing.T) {
	t.Parallel()
	t.Run("on context cancellation", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := newEventRig(t, 0)
			ctx, cancel := context.WithCancel(context.Background())
			w := r.watch(ctx, domain.Root(), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			cancel()
			synctest.Wait()
			select {
			case err := <-w.done:
				assert.NoError(t, err)
			default:
				t.Fatal("watch did not end")
			}
			assert.Zero(t, r.events.Watchers())
		})
	})

	t.Run("on Close", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := newEventRig(t, 0)
			w := r.watch(context.Background(), domain.Root(), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.events.Close(context.Background())
			r.events.Close(context.Background()) // twice is fine
			synctest.Wait()
			select {
			case err := <-w.done:
				assert.NoError(t, err)
			default:
				t.Fatal("watch did not end")
			}
		})
	})

	t.Run("a failing send ends the watch with its error", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := newEventRig(t, 0)
			n := r.repo("pub", domain.VisibilityPublic)
			boom := errors.New("client went away")
			done := make(chan error, 1)
			go func() {
				done <- r.events.Watch(context.Background(), domain.Root(), ports.WatchParams{}, func(ports.WatchEvent) error { return boom })
			}()
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.push(n, 1)
			assert.ErrorIs(t, <-done, boom)
		})
	})
}

func TestWatchSlowWatcherGetsAGap(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const size = 4
		r := newEventRig(t, size)
		n := r.repo("pub", domain.VisibilityPublic)

		release := make(chan struct{})
		var mu sync.Mutex
		var got []ports.WatchEvent
		done := make(chan error, 1)
		blocked := make(chan struct{})
		first := true
		go func() {
			done <- r.events.Watch(context.Background(), domain.Root(), ports.WatchParams{}, func(e ports.WatchEvent) error {
				if first { // block on the first event while the ring turns over
					first = false
					close(blocked)
					<-release
				}
				mu.Lock()
				got = append(got, e)
				mu.Unlock()
				return nil
			})
		}()
		// A second, fast watcher tells when the use case has taken every event:
		// it receives them in order.
		fast := r.watch(context.Background(), domain.Root(), ports.WatchParams{})
		synctest.Wait()
		require.Equal(t, 2, r.events.Watchers())
		r.push(n, 0)
		<-blocked
		for i := 1; i < 30; i++ {
			r.push(n, i)
		}
		// The ring holds four events: the fast watcher may get a gap, but it ends
		// on the last push, which proves the use case took all of them.
		last := fmt.Sprintf("%040x", 29+1)
		for {
			e := fast.next(t)
			if p, ok := e.Event.(domain.PushEvent); ok && p.Updates[0].New == last {
				break
			}
		}
		close(release)

		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		require.GreaterOrEqual(t, len(got), 2)
		hasGap := false
		for _, e := range got[1:] {
			hasGap = hasGap || e.Gap
		}
		assert.True(t, hasGap, "events were lost while the watcher was blocked: %+v", got)
	})
}

func TestEventsRepoPayloads(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newEventRig(t, 0)
		pub := r.repo("pub", domain.VisibilityPublic)
		priv := r.repo("priv", domain.VisibilityPrivate)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
		root := r.watch(ctx, domain.Root(), ports.WatchParams{})
		synctest.Wait()
		require.Equal(t, 2, r.events.Watchers())

		r.feed <- domain.RepoCreated{Repo: pub, RepoID: eventRepoID(pub), Visibility: domain.VisibilityPublic, At: now}
		r.feed <- domain.RepoUpdated{Repo: pub, RepoID: eventRepoID(pub), At: now, Visibility: domain.VisibilityPublic, Previous: domain.VisibilityPublic, CreatedAt: now}
		// A deleted repository cannot be read any more: its visibility decides.
		r.feed <- domain.RepoDeleted{Repo: priv, RepoID: eventRepoID(priv), Visibility: domain.VisibilityPrivate, At: now}
		r.feed <- domain.RepoDeleted{Repo: pub, RepoID: eventRepoID(pub), Visibility: domain.VisibilityPublic, At: now}

		for _, w := range []*watcher{anon, root} {
			created := w.next(t)
			require.NotNil(t, created.Repo)
			assert.Equal(t, "main", created.Repo.DefaultBranch)
			assert.Equal(t, pub, created.Repo.Name)
			require.NotNil(t, w.next(t).Repo)
		}
		assert.Equal(t, priv, root.next(t).Event.(domain.RepoDeleted).Repo)
		assert.Equal(t, pub, root.next(t).Event.(domain.RepoDeleted).Repo)
		assert.Equal(t, pub, anon.next(t).Event.(domain.RepoDeleted).Repo, "the private deletion was skipped")
		anon.quiet(t, r, pub)
	})
}

// tokenWith builds the principal of a stored token with an id and an expiry.
func tokenWith(id string, expires time.Time, repos ...string) domain.Principal {
	tok := domain.Token{ID: id, Scopes: []domain.Scope{domain.ScopeRepoRead}, ExpiresAt: expires}
	for _, r := range repos {
		n, err := domain.ParseRepoName(r)
		if err != nil {
			panic(err)
		}
		tok.Repos = append(tok.Repos, n)
	}
	return domain.TokenPrincipal(tok)
}

func TestWatchEndsWhenTheTokenIsRevoked(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Asking at every turn keeps the test independent of the clock.
		r := newEventRigConfig(t, usecase.EventsConfig{RevalidateEvery: -1})
		pub := r.repo("pub", domain.VisibilityPublic)
		priv := r.repo("priv", domain.VisibilityPrivate)
		p := tokenWith("tok", time.Time{})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		w := r.watch(ctx, p, ports.WatchParams{})
		synctest.Wait()
		require.Equal(t, 1, r.events.Watchers())
		r.push(pub, 1)
		w.next(t)

		r.revoked.Store("tok", true)
		r.push(priv, 2) // would be delivered to a token that may read priv
		synctest.Wait()
		select {
		case err := <-w.done:
			assert.ErrorIs(t, err, domain.ErrUnauthenticated)
		default:
			t.Fatal("the watch of a revoked token did not end")
		}
		select {
		case e := <-w.got:
			t.Fatalf("an event was sent after the revocation: %+v", e)
		default:
		}
	})
}

func TestWatchEndsWhenTheTokenExpires(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newEventRig(t, 0)
		pub := r.repo("pub", domain.VisibilityPublic)
		// The rig's clock stands at now: this token expired at now.
		p := tokenWith("tok", now)
		w := r.watch(context.Background(), p, ports.WatchParams{})
		r.push(pub, 1) // whether or not the watch had started, it ends unauthenticated
		synctest.Wait()
		select {
		case err := <-w.done:
			assert.ErrorIs(t, err, domain.ErrUnauthenticated)
		default:
			t.Fatal("the watch of an expired token did not end")
		}
		assert.Empty(t, w.got)
	})
}

func TestWatchRevalidatesIdleWatchersAndCachesTheAnswer(t *testing.T) {
	t.Parallel()
	t.Run("a quiet forge still notices a revocation", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := newEventRigConfig(t, usecase.EventsConfig{}) // the production default interval
			w := r.watch(context.Background(), tokenWith("tok", time.Time{}), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.revoked.Store("tok", true)
			synctest.Sleep(usecase.DefaultRevalidateEvery - time.Nanosecond)
			select {
			case err := <-w.done:
				t.Fatalf("the watch ended before the interval: %v", err)
			default:
			}
			assert.Zero(t, r.revalidations.Load(), "no store lookup before the interval")
			synctest.Sleep(time.Nanosecond)
			select {
			case err := <-w.done:
				assert.ErrorIs(t, err, domain.ErrUnauthenticated)
			default:
				t.Fatal("an idle watch of a revoked token did not end at the interval")
			}
			assert.Equal(t, int32(1), r.revalidations.Load())
		})
	})

	t.Run("the answer is kept between checks", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := newEventRigConfig(t, usecase.EventsConfig{RevalidateEvery: time.Hour})
			pub := r.repo("pub", domain.VisibilityPublic)
			w := r.watch(context.Background(), tokenWith("tok", time.Time{}), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			for i := range 20 {
				r.push(pub, i)
			}
			for range 20 {
				w.next(t)
			}
			// Idle, the watcher wakes up every few seconds but keeps its answer
			// until the interval is over.
			synctest.Sleep(time.Hour - time.Nanosecond)
			assert.Zero(t, r.revalidations.Load(), "no store lookup within the interval")
			synctest.Sleep(time.Nanosecond)
			assert.Equal(t, int32(1), r.revalidations.Load(), "one lookup when the interval is over")
		})
	})

	t.Run("root and anonymous never ask", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := newEventRigConfig(t, usecase.EventsConfig{RevalidateEvery: -1})
			pub := r.repo("pub", domain.VisibilityPublic)
			a := r.watch(context.Background(), domain.Anonymous(), ports.WatchParams{})
			b := r.watch(context.Background(), domain.Root(), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 2, r.events.Watchers())
			r.push(pub, 1)
			a.next(t)
			b.next(t)
			r.auth.AssertNotCalled(t, "Revalidate", mock.Anything, mock.Anything)
		})
	})
}

func TestWatchLimits(t *testing.T) {
	t.Parallel()
	noop := func(ports.WatchEvent) error { return nil }

	t.Run("too many topics", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := newEventRig(t, 0)
			r.repo("pub", domain.VisibilityPublic)
			ok := make([]string, usecase.MaxWatchTopics)
			for i := range ok {
				ok[i] = "home"
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel() // returns at once once the topics are accepted
			assert.NoError(t, r.events.Watch(ctx, domain.Root(), ports.WatchParams{Topics: ok}, noop))
			err := r.events.Watch(context.Background(), domain.Root(), ports.WatchParams{Topics: append(ok, "home")}, noop)
			assert.ErrorIs(t, err, domain.ErrInvalid)
		})
	})

	t.Run("total watchers", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := newEventRig(t, 0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			for range usecase.MaxWatchers {
				r.watch(ctx, domain.Root(), ports.WatchParams{})
			}
			synctest.Wait()
			require.Equal(t, usecase.MaxWatchers, r.events.Watchers())
			err := r.events.Watch(ctx, domain.Root(), ports.WatchParams{}, noop)
			assert.ErrorIs(t, err, domain.ErrResourceExhausted)
			assert.Equal(t, usecase.MaxWatchers, r.events.Watchers(), "a refused watch is not counted")

			cancel() // all end; a new one is accepted again
			synctest.Wait()
			require.Equal(t, 0, r.events.Watchers())
			again, stop := context.WithCancel(context.Background())
			stop()
			assert.NoError(t, r.events.Watch(again, domain.Root(), ports.WatchParams{}, noop))
		})
	})

	t.Run("watchers per client", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			r := newEventRig(t, 0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			for range usecase.MaxWatchersPerClient {
				r.watch(ctx, domain.Root(), ports.WatchParams{Client: "198.51.100.1"})
			}
			synctest.Wait()
			require.Equal(t, usecase.MaxWatchersPerClient, r.events.Watchers())

			err := r.events.Watch(ctx, domain.Root(), ports.WatchParams{Client: "198.51.100.1"}, noop)
			assert.ErrorIs(t, err, domain.ErrResourceExhausted)

			// Another client, and callers in process, are not affected.
			r.watch(ctx, domain.Root(), ports.WatchParams{Client: "198.51.100.2"})
			r.watch(ctx, domain.Root(), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, usecase.MaxWatchersPerClient+2, r.events.Watchers())

			cancel()
			synctest.Wait()
			require.Equal(t, 0, r.events.Watchers())
			again, stop := context.WithCancel(context.Background())
			stop()
			assert.NoError(t, r.events.Watch(again, domain.Root(), ports.WatchParams{Client: "198.51.100.1"}, noop), "the slots were released")
		})
	})
}

// repoAt declares a repository whose metadata the test changes.
type liveRepo struct {
	mu   sync.Mutex
	repo domain.Repo
}

func (l *liveRepo) set(f func(*domain.Repo)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f(&l.repo)
}

func (r *eventRig) liveRepo(s string, vis domain.Visibility, created time.Time) (*liveRepo, domain.RepoName) {
	n := name(r.t, s)
	l := &liveRepo{repo: domain.Repo{ID: testRepoID(s), Name: n, Visibility: vis, CreatedAt: created}}
	current := func() domain.Repo {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.repo
	}
	r.meta.EXPECT().Get(mock.Anything, n).RunAndReturn(func(context.Context, domain.RepoName) (domain.Repo, error) {
		return current(), nil
	}).Maybe() // repository topics
	r.meta.EXPECT().GetByID(mock.Anything, l.repo.ID).RunAndReturn(func(context.Context, domain.RepoID) (domain.Repo, error) {
		return current(), nil
	}).Maybe()
	return l, n
}

func TestEventsKeepTheVisibilityOfTheirTime(t *testing.T) {
	t.Parallel()
	t.Run("a repository made public does not reveal what happened while it was private", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			l, n := r.liveRepo("secret", domain.VisibilityPrivate, now)
			root := r.watch(ctx, domain.Root(), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.push(n, 1)
			r.push(n, 2)
			root.next(t)
			root.next(t) // both are buffered now

			l.set(func(repo *domain.Repo) { repo.Visibility = domain.VisibilityPublic })
			r.feed <- domain.RepoUpdated{Repo: n, RepoID: eventRepoID(n), At: now, Visibility: domain.VisibilityPublic, Previous: domain.VisibilityPrivate, CreatedAt: now}
			root.next(t)
			r.push(n, 3) // public era

			// An anonymous caller that resumes with an id nobody issued gets what
			// is buffered, filtered: the public update and the public push, not the
			// pushes of the private era.
			anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{ResumeAfter: "bogus"})
			assert.True(t, anon.next(t).Gap)
			upd := anon.next(t)
			require.IsType(t, domain.RepoUpdated{}, upd.Event)
			push := anon.next(t)
			require.IsType(t, domain.PushEvent{}, push.Event)
			assert.Equal(t, fmt.Sprintf("%040x", 3+1), push.Event.(domain.PushEvent).Updates[0].New)
			anon.quiet(t, r, n)
		})
	})

	t.Run("a repository deleted and created again does not inherit old events", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			first := now.Add(-time.Hour)
			l, n := r.liveRepo("again", domain.VisibilityPublic, first)
			root := r.watch(ctx, domain.Root(), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.push(n, 1)
			root.next(t)

			l.set(func(repo *domain.Repo) { repo.CreatedAt = now }) // deleted, created again
			r.push(n, 2)
			root.next(t)

			anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{ResumeAfter: "bogus"})
			assert.True(t, anon.next(t).Gap)
			e := anon.next(t)
			require.IsType(t, domain.PushEvent{}, e.Event)
			assert.Equal(t, fmt.Sprintf("%040x", 2+1), e.Event.(domain.PushEvent).Updates[0].New, "only the push to the new repository")
			anon.quiet(t, r, n)
		})
	})

	t.Run("a repository made private tells those who could read it, once", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			l, n := r.liveRepo("hide", domain.VisibilityPublic, now)
			anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
			reader := r.watch(ctx, tokenPrincipal(domain.ScopeRepoRead, "hide"), ports.WatchParams{})
			other := r.watch(ctx, tokenPrincipal(domain.ScopeRepoRead, "elsewhere"), ports.WatchParams{})
			root := r.watch(ctx, domain.Root(), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 4, r.events.Watchers())

			l.set(func(repo *domain.Repo) { repo.Visibility = domain.VisibilityPrivate })
			r.feed <- domain.RepoUpdated{Repo: n, RepoID: eventRepoID(n), At: now, Visibility: domain.VisibilityPrivate, Previous: domain.VisibilityPublic, CreatedAt: now}

			for name, w := range map[string]*watcher{"anonymous": anon, "reader": reader, "other": other, "root": root} {
				e := w.next(t)
				up, ok := e.Event.(domain.RepoUpdated)
				require.True(t, ok, name)
				assert.Equal(t, n, up.Repo, name)
				require.NotNil(t, e.Repo, name)
				assert.Equal(t, domain.VisibilityPrivate, e.Repo.Visibility, name)
				assert.Equal(t, testRepoID("hide"), e.Repo.ID, name)
				assert.Empty(t, e.Repo.Description, "nothing but the ID, the name and the visibility", name)
			}

			// Later events of the repository reach those who may read it now, only.
			r.push(n, 1)
			assert.IsType(t, domain.PushEvent{}, reader.next(t).Event)
			assert.IsType(t, domain.PushEvent{}, root.next(t).Event)
			anon.quiet(t, r, r.repo("open", domain.VisibilityPublic))
			other.quiet(t, r, r.repo("open2", domain.VisibilityPublic))
		})
	})

	t.Run("a private repository that never was public stays hidden", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			_, n := r.liveRepo("closed", domain.VisibilityPrivate, now)
			anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.feed <- domain.RepoUpdated{Repo: n, RepoID: eventRepoID(n), At: now, Visibility: domain.VisibilityPrivate, Previous: domain.VisibilityPrivate, CreatedAt: now}
			r.push(n, 1)
			anon.quiet(t, r, r.repo("open", domain.VisibilityPublic))
		})
	})
}

// TestPushEventsKeepTheirSnapshot: a push is told by the repository as it was
// when published, not as the store says when the feeder gets to it.
func TestPushEventsKeepTheirSnapshot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		swap     func(repo *domain.Repo)
		rootSees bool // the repository is still the one the push is about
	}{
		{"made public before the feeder appends", func(repo *domain.Repo) { repo.Visibility = domain.VisibilityPublic }, true},
		{"recreated before the feeder appends", func(repo *domain.Repo) {
			repo.Visibility = domain.VisibilityPublic
			repo.CreatedAt = now.Add(time.Hour)
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r := newEventRig(t, 0)
				l, n := r.liveRepo("secret", domain.VisibilityPrivate, now)
				anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
				root := r.watch(ctx, domain.Root(), ports.WatchParams{})
				synctest.Wait()
				require.Equal(t, 2, r.events.Watchers())

				// Published while private; the store changes before the feeder
				// can have looked at it: the event is built, then the state is
				// swapped, and only then is it handed to the feeder.
				ev := r.pushEvent(n, fmt.Sprintf("%040x", 1), "refs/heads/main")
				l.set(tt.swap)
				r.feed <- ev
				if tt.rootSees {
					root.next(t)
				}

				anon.quiet(t, r, r.repo("open", domain.VisibilityPublic))

				late := r.watch(ctx, domain.Anonymous(), ports.WatchParams{ResumeAfter: "bogus"})
				assert.True(t, late.next(t).Gap)
				late.quiet(t, r, r.repo("open2", domain.VisibilityPublic))
			})
		})
	}

	t.Run("a push of an unknown repository is told to nobody", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			n := r.repo("ghost", domain.VisibilityPublic)
			root := r.watch(ctx, domain.Root(), ports.WatchParams{})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.feed <- domain.PushEvent{Repo: n, RepoID: eventRepoID(n), Visibility: domain.VisibilityPublic, At: now}
			root.quiet(t, r, n)
		})
	})
}

// Home shows the CI state of each repository: a run update reaches it, for the
// watchers who may read the repository, and so does a job that ended; the
// progress of a job stays on the repository topic.
func TestWatchHomeGetsRunUpdates(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newEventRig(t, 0)
		pub := r.repo("pub", domain.VisibilityPublic)
		priv := r.repo("priv", domain.VisibilityPrivate)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{Topics: []string{"home"}})
		root := r.watch(ctx, domain.Root(), ports.WatchParams{Topics: []string{"home"}})
		synctest.Wait()
		require.Equal(t, 2, r.events.Watchers())

		run := func(n domain.RepoName, vis domain.Visibility) domain.RunUpdated {
			return domain.RunUpdated{Run: domain.CIRun{Repo: n, ID: 1}, At: now, RepoID: eventRepoID(n), Visibility: vis, CreatedAt: now}
		}
		job := func(n domain.RepoName, vis domain.Visibility, phase domain.CIJobPhase) domain.JobUpdated {
			return domain.JobUpdated{Job: domain.CIJob{Repo: n, Phase: phase}, At: now, RepoID: eventRepoID(n), Visibility: vis, CreatedAt: now}
		}
		r.feed <- job(pub, domain.VisibilityPublic, domain.CIPhaseRunning)
		r.feed <- run(priv, domain.VisibilityPrivate)
		r.feed <- job(priv, domain.VisibilityPrivate, domain.CIPhaseEnded)
		r.feed <- run(pub, domain.VisibilityPublic)
		r.feed <- job(pub, domain.VisibilityPublic, domain.CIPhaseEnded)

		assert.Equal(t, pub, anon.next(t).Event.(domain.RunUpdated).Run.Repo, "anonymous: no private run, no running job")
		assert.Equal(t, pub, anon.next(t).Event.(domain.JobUpdated).Job.Repo)
		anon.quiet(t, r, pub)

		assert.Equal(t, priv, root.next(t).Event.(domain.RunUpdated).Run.Repo)
		assert.Equal(t, priv, root.next(t).Event.(domain.JobUpdated).Job.Repo)
		assert.Equal(t, pub, root.next(t).Event.(domain.RunUpdated).Run.Repo)
		assert.Equal(t, pub, root.next(t).Event.(domain.JobUpdated).Job.Repo)
		root.quiet(t, r, pub)
	})
}

func TestNoteMutationEventVisibility(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newEventRig(t, 0)
		pub := r.repo("pub", domain.VisibilityPublic)
		priv := r.repo("priv", domain.VisibilityPrivate)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		anon := r.watch(ctx, domain.Anonymous(), ports.WatchParams{})
		owner := r.watch(ctx, domain.Root(), ports.WatchParams{Topics: []string{"repo:priv"}})
		synctest.Wait()
		for _, kind := range []string{"edited", "deleted", "resolved"} {
			for _, n := range []domain.RepoName{priv, pub} {
				vis := domain.VisibilityPublic
				if n == priv {
					vis = domain.VisibilityPrivate
				}
				switch kind {
				case "edited":
					r.feed <- domain.CommentEdited{Repo: n, RepoID: eventRepoID(n), Visibility: vis, CreatedAt: now, At: now}
				case "deleted":
					r.feed <- domain.CommentDeleted{Repo: n, RepoID: eventRepoID(n), Visibility: vis, CreatedAt: now, At: now}
				case "resolved":
					r.feed <- domain.CommentResolved{Repo: n, RepoID: eventRepoID(n), Visibility: vis, CreatedAt: now, At: now}
				}
			}
			assert.Equal(t, "mr.comment_"+kind, anon.next(t).Event.EventKind())
			assert.Equal(t, "mr.comment_"+kind, owner.next(t).Event.EventKind())
			anon.quiet(t, r, pub)
		}
	})
}

func TestMergeabilityEventReachesOwnerTopic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newEventRig(t, 0)
		priv := r.repo("priv", domain.VisibilityPrivate)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		owner := r.watch(ctx, domain.Root(), ports.WatchParams{Topics: []string{"repo:priv"}})
		synctest.Wait()
		r.feed <- domain.MergeRequestMergeability{Repo: priv, RepoID: eventRepoID(priv), Number: 1, Visibility: domain.VisibilityPrivate, CreatedAt: now, At: now}
		assert.Equal(t, priv, owner.next(t).Event.(domain.MergeRequestMergeability).Repo)
	})
}

func TestIssueReferencedRepoOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newEventRig(t, 16)
		n := name(t, "linked")
		settings := domain.DefaultRepoSettings()
		settings.Issues = domain.IssuesOwner
		linked := domain.Repo{ID: eventRepoID(n), Name: n, Visibility: domain.VisibilityPublic, CreatedAt: now, Settings: settings}
		r.meta.EXPECT().Get(mock.Anything, n).Return(linked, nil).Maybe() // the repository topic
		r.meta.EXPECT().GetByID(mock.Anything, linked.ID).Return(linked, nil).Maybe()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		repo := r.watch(ctx, domain.Root(), ports.WatchParams{Topics: []string{"repo:linked"}})
		owner := r.watch(ctx, domain.Owner(), ports.WatchParams{Topics: []string{"owner"}})
		synctest.Wait()
		ev := domain.IssueReferenced{Repo: n, RepoID: eventRepoID(n), Issue: 2, MergeRequest: 3, At: now, Visibility: domain.VisibilityPublic, CreatedAt: now}
		r.feed <- ev
		assert.Equal(t, ev, repo.next(t).Event)
		synctest.Wait()
		select {
		case got := <-owner.got:
			t.Fatalf("owner received %+v", got)
		default:
		}
	})
}

func TestDraftReleaseEventsReachOnlyReleaseWriters(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newEventRig(t, 64)
		pub := r.repo("pub", domain.VisibilityPublic)
		other := r.repo("other", domain.VisibilityPublic)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		job := func(repo domain.RepoName, level string) domain.Principal {
			return domain.RepoTokenPrincipal(domain.CIRepoToken{ID: "j", Repo: repo, RepoID: testRepoID(repo.String()), Permissions: map[string]string{"contents": level}})
		}
		writerBranch := scopedToken(domain.ScopeReleaseWrite, []string{"agent/"}, "pub")
		cases := []struct {
			name string
			p    domain.Principal
			want bool
		}{
			{"anonymous", domain.Anonymous(), false},
			{"reader", tokenPrincipal(domain.ScopeRepoRead), false},
			{"branch-limited writer", writerBranch, false},
			{"job token of another repo", job(other, "write"), false},
			{"job token contents:read", job(pub, "read"), false},
			{"release:write token", tokenPrincipal(domain.ScopeReleaseWrite, "pub"), true},
			{"job token contents:write", job(pub, "write"), true},
		}

		anchor := r.watch(ctx, domain.Root(), ports.WatchParams{})
		synctest.Wait()
		r.push(pub, 1)
		anchorID := anchor.next(t).ID

		draft := domain.Release{ID: 1, Repo: pub, Tag: "d", Draft: true}
		published := domain.Release{ID: 2, Repo: pub, Tag: "v1"}
		events := func(rel domain.Release) []domain.Event {
			return []domain.Event{
				domain.ReleasePublished{Release: rel, RepoID: eventRepoID(rel.Repo), At: now, CreatedAt: now, Visibility: domain.VisibilityPublic},
				domain.ReleaseUpdated{Release: rel, RepoID: eventRepoID(rel.Repo), At: now, CreatedAt: now, Visibility: domain.VisibilityPublic},
				domain.ReleaseDeleted{Release: rel, RepoID: eventRepoID(rel.Repo), At: now, CreatedAt: now, Visibility: domain.VisibilityPublic},
				domain.ReleaseUnpublished{Release: rel, RepoID: eventRepoID(rel.Repo), At: now, CreatedAt: now, Visibility: domain.VisibilityPublic},
			}
		}
		check := func(t *testing.T, w *watcher, want bool) {
			t.Helper()
			if want {
				for _, ev := range events(draft) {
					require.Equal(t, ev.EventKind(), w.next(t).Event.EventKind())
				}
			}
			for _, ev := range events(published) {
				e := w.next(t).Event
				require.Equal(t, ev.EventKind(), e.EventKind())
				require.EqualValues(t, 2, releaseOf(e))
			}
			w.quiet(t, r, pub)
		}

		var live []*watcher
		for _, tc := range cases {
			live = append(live, r.watch(ctx, tc.p, ports.WatchParams{}))
		}
		synctest.Wait()
		for _, ev := range events(draft) {
			r.feed <- ev
		}
		for _, ev := range events(published) {
			r.feed <- ev
		}
		for i, tc := range cases {
			t.Log("live", tc.name)
			check(t, live[i], tc.want)
		}
		for _, tc := range cases {
			t.Log("replay", tc.name)
			w := r.watch(ctx, tc.p, ports.WatchParams{ResumeAfter: anchorID})
			check(t, w, tc.want)
		}
	})
}

// releaseOf returns the id of the release an event is about.
func releaseOf(ev domain.Event) int64 {
	switch ev := ev.(type) {
	case domain.ReleasePublished:
		return ev.Release.ID
	case domain.ReleaseUpdated:
		return ev.Release.ID
	case domain.ReleaseDeleted:
		return ev.Release.ID
	case domain.ReleaseUnpublished:
		return ev.Release.ID
	}
	return 0
}

func TestEditEventVisibilityAndTopics(t *testing.T) {
	for _, kind := range []string{"issue.edited", "mr.edited"} {
		for _, vis := range []domain.Visibility{domain.VisibilityPublic, domain.VisibilityPrivate} {
			for _, tc := range []struct {
				name, topic string
				p           domain.Principal
				want        bool
			}{
				{"anonymous home", "home", domain.Anonymous(), vis == domain.VisibilityPublic},
				{"authorized home", "home", domain.Root(), true},
				{"unauthorized home", "home", tokenPrincipal(domain.ScopeRepoRead, "other"), vis == domain.VisibilityPublic},
				{"matching repo", "repo:proj", domain.Root(), true},
				{"unrelated repo", "repo:other", domain.Root(), false},
				{"owner", "owner", domain.Owner(), true},
			} {
				t.Run(kind+"/"+string(vis)+"/"+tc.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r := newEventRig(t, 16)
						n := name(t, "proj")
						proj := domain.Repo{ID: eventRepoID(n), Name: n, Visibility: vis, CreatedAt: now, Settings: withIssues(domain.IssuesOwner)}
						r.meta.EXPECT().Get(mock.Anything, n).Return(proj, nil).Maybe() // the repository topic
						r.meta.EXPECT().GetByID(mock.Anything, proj.ID).Return(proj, nil).Maybe()
						other := r.repo("other", domain.VisibilityPublic)
						ctx, cancel := context.WithCancel(context.Background())
						defer cancel()
						w := r.watch(ctx, tc.p, ports.WatchParams{Topics: []string{tc.topic}})
						synctest.Wait()
						require.Equal(t, 1, r.events.Watchers())
						var event domain.Event = domain.IssueEdited{Issue: domain.Issue{Repo: n, Number: 1}, ChangedFields: []string{"title"}, At: now, RepoID: proj.ID, Visibility: vis, CreatedAt: now}
						if kind == "mr.edited" {
							event = domain.MergeRequestEdited{MergeRequest: domain.MergeRequest{Repo: n, Number: 1}, ChangedFields: []string{"description"}, At: now, RepoID: proj.ID, Visibility: vis, CreatedAt: now}
						}
						r.feed <- event
						if tc.want {
							assert.Equal(t, event, w.next(t).Event)
						}
						// Drain deterministic work before inspecting the absence of extra events.
						synctest.Wait()
						select {
						case extra := <-w.got:
							t.Fatalf("unexpected event: %+v", extra)
						default:
						}
						if tc.topic != "owner" {
							sentinel := other
							if tc.topic == "repo:proj" {
								sentinel = n
							}
							w.quiet(t, r, sentinel)
						}
					})
				})
			}
		}
	}
}

func TestAnonymousWatchLifecycle(t *testing.T) {
	noop := func(ports.WatchEvent) error { return nil }
	for _, ending := range []string{"cancel", "send error", "ready panic", "shutdown"} {
		t.Run(ending, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newEventRigConfig(t, usecase.EventsConfig{AnonWatchMax: 1})
				p := domain.Anonymous()
				params := ports.WatchParams{Client: "client"}
				switch ending {
				case "cancel", "shutdown":
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					w := r.watch(ctx, p, params)
					synctest.Wait()
					require.Equal(t, 1, r.events.AnonymousWatchClients())
					if ending == "shutdown" {
						r.events.Close(ctx)
					} else {
						cancel()
					}
					require.NoError(t, <-w.done)
				case "send error":
					params.ResumeAfter = "invalid cursor" // sends a gap immediately
					sendErr := errors.New("send failed")
					require.ErrorIs(t, r.events.Watch(t.Context(), p, params, func(ports.WatchEvent) error { return sendErr }), sendErr)
				case "ready panic":
					params.Ready = func() { panic("ready failed") }
					require.PanicsWithValue(t, "ready failed", func() { _ = r.events.Watch(t.Context(), p, params, noop) })
				}
				require.Zero(t, r.events.AnonymousWatchClients())
				require.Zero(t, r.events.Watchers())
				if ending != "shutdown" {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					params = ports.WatchParams{Client: "client", Ready: cancel}
					require.NoError(t, r.events.Watch(ctx, p, params, noop))
					require.Zero(t, r.events.AnonymousWatchClients())
				}
			})
		})
	}
}

func TestAnonymousWatchConcurrentLastSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newEventRigConfig(t, usecase.EventsConfig{AnonWatchMax: 2})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		params := ports.WatchParams{Client: "client"}
		root := r.watch(ctx, domain.Root(), params)
		first := r.watch(ctx, domain.Anonymous(), params)
		synctest.Wait()
		require.Equal(t, 2, r.events.Watchers())
		results := make(chan error, 2)
		start := make(chan struct{})
		for range 2 {
			go func() {
				<-start
				results <- r.events.Watch(ctx, domain.Anonymous(), params, func(ports.WatchEvent) error { return nil })
			}()
		}
		close(start)
		synctest.Wait()
		require.Len(t, results, 1)
		require.ErrorIs(t, <-results, domain.ErrAnonymousWatchLimit)
		require.Equal(t, 3, r.events.Watchers())
		require.Equal(t, 1, r.events.AnonymousWatchClients())
		cancel()
		require.NoError(t, <-root.done)
		require.NoError(t, <-first.done)
		require.NoError(t, <-results)
		require.Zero(t, r.events.Watchers())
		require.Zero(t, r.events.AnonymousWatchClients())
	})
}

// A repository topic follows the repository it named when the watch started,
// by its ID: a repository deleted and created again under the same name is
// another repository, whose events the watcher is not told.
func TestWatchRepoTopicFollowsTheRepositoryNotTheName(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := newEventRig(t, 0)
		n := name(t, "same")
		oldID, newID := domain.RepoID("id-old"), domain.RepoID("id-new")
		old := domain.Repo{ID: oldID, Name: n, Visibility: domain.VisibilityPublic, CreatedAt: now}
		recreated := domain.Repo{ID: newID, Name: n, Visibility: domain.VisibilityPublic, CreatedAt: now}
		var mu sync.Mutex
		deleted := false
		r.meta.EXPECT().Get(mock.Anything, n).Return(old, nil).Once() // the topic is resolved once
		r.meta.EXPECT().GetByID(mock.Anything, oldID).RunAndReturn(func(context.Context, domain.RepoID) (domain.Repo, error) {
			mu.Lock()
			defer mu.Unlock()
			if deleted {
				return domain.Repo{}, domain.ErrNotFound
			}
			return old, nil
		})
		r.meta.EXPECT().GetByID(mock.Anything, newID).Return(recreated, nil)

		topic := r.watch(ctx, domain.Root(), ports.WatchParams{Topics: []string{"repo:same"}})
		home := r.watch(ctx, domain.Root(), ports.WatchParams{})
		synctest.Wait()
		require.Equal(t, 2, r.events.Watchers())

		push := func(id domain.RepoID, i int) domain.PushEvent {
			return domain.PushEvent{
				Repo: n, RepoID: id, At: now, Visibility: domain.VisibilityPublic, CreatedAt: now,
				Updates: []domain.RefUpdate{{Old: domain.ZeroOID, New: fmt.Sprintf("%040x", i), Ref: "refs/heads/main"}},
			}
		}
		r.feed <- push(oldID, 1)
		assert.Equal(t, oldID, topic.next(t).Event.(domain.PushEvent).RepoID)
		assert.Equal(t, oldID, home.next(t).Event.(domain.PushEvent).RepoID)

		mu.Lock()
		deleted = true
		mu.Unlock()
		r.feed <- push(newID, 2)
		assert.Equal(t, newID, home.next(t).Event.(domain.PushEvent).RepoID, "the event was handled")
		synctest.Wait()
		select {
		case e := <-topic.got:
			t.Fatalf("the watcher of the old repository got %+v", e)
		case err := <-topic.done:
			t.Fatalf("watch ended: %v", err)
		default:
		}
	})
}

// The deletion of the repository of a repository topic is delivered, then
// ends the watch with domain.ErrNotFound, whatever its other topics. A home
// watch carries on.
func TestWatchRepoTopicEndsWhenTheRepositoryIsDeleted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		p      domain.Principal
		topics []string
	}{
		{"repository topic", domain.Root(), []string{"repo:gone"}},
		{"repository and owner topics", domain.Owner(), []string{"repo:gone", "owner"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r := newEventRig(t, 0)
				gone := r.repo("gone", domain.VisibilityPrivate)
				open := r.repo("open", domain.VisibilityPublic)
				w := r.watch(ctx, tc.p, ports.WatchParams{Topics: tc.topics})
				home := r.watch(ctx, domain.Root(), ports.WatchParams{})
				synctest.Wait()
				require.Equal(t, 2, r.events.Watchers())

				r.feed <- domain.RepoDeleted{Repo: gone, RepoID: eventRepoID(gone), Visibility: domain.VisibilityPrivate, At: now, CreatedAt: now}
				synctest.Wait()
				// The watch has ended: read its event first, then how it ended.
				require.Len(t, w.got, 1, "the deletion, then nothing")
				del, ok := (<-w.got).Event.(domain.RepoDeleted)
				require.True(t, ok, "the deletion is delivered")
				assert.Equal(t, eventRepoID(gone), del.RepoID)
				select {
				case err := <-w.done:
					require.ErrorIs(t, err, domain.ErrNotFound)
				default:
					t.Fatal("the watch did not end")
				}
				assert.Equal(t, 1, r.events.Watchers(), "its slot is released")

				_, ok = home.next(t).Event.(domain.RepoDeleted)
				require.True(t, ok)
				home.quiet(t, r, open)
			})
		})
	}

	t.Run("the deletion of another repository does not end it", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			kept := r.repo("kept", domain.VisibilityPublic)
			other := r.repo("other", domain.VisibilityPublic)
			w := r.watch(ctx, domain.Owner(), ports.WatchParams{Topics: []string{"repo:kept", "owner"}})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())

			r.feed <- domain.RepoDeleted{Repo: other, RepoID: eventRepoID(other), Visibility: domain.VisibilityPublic, At: now, CreatedAt: now}
			_, ok := w.next(t).Event.(domain.RepoDeleted)
			require.True(t, ok, "the owner topic gets it")
			w.quiet(t, r, kept)
		})
	})
}

// A repository watch ends when its watcher can no longer read the
// repository: an anonymous watcher of a repository made private gets the
// notice of the new visibility, then the bare not found a watch opened now
// would get, which does not say what happened. The deletion of a repository
// the watcher could read says it was deleted.
func TestWatchRepoTopicEndsWhenAccessIsLost(t *testing.T) {
	t.Parallel()
	t.Run("made private: the notice, then a bare not found", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			l, n := r.liveRepo("hide", domain.VisibilityPublic, now)
			w := r.watch(ctx, domain.Anonymous(), ports.WatchParams{Topics: []string{"repo:hide"}})
			root := r.watch(ctx, domain.Root(), ports.WatchParams{Topics: []string{"repo:hide"}})
			synctest.Wait()
			require.Equal(t, 2, r.events.Watchers())

			l.set(func(repo *domain.Repo) { repo.Visibility = domain.VisibilityPrivate })
			r.feed <- domain.RepoUpdated{Repo: n, RepoID: eventRepoID(n), At: now, Visibility: domain.VisibilityPrivate, Previous: domain.VisibilityPublic, CreatedAt: now}
			synctest.Wait()
			require.Len(t, w.got, 1, "the notice, then nothing")
			e := <-w.got
			require.IsType(t, domain.RepoUpdated{}, e.Event)
			require.NotNil(t, e.Repo)
			assert.Equal(t, domain.VisibilityPrivate, e.Repo.Visibility)
			select {
			case err := <-w.done:
				require.ErrorIs(t, err, domain.ErrNotFound)
				assert.Equal(t, domain.ErrNotFound.Error(), err.Error(), "nothing about the fate of the repository")
			default:
				t.Fatal("the watch did not end")
			}

			// The owner can still read it: the update, and the watch goes on.
			require.IsType(t, domain.RepoUpdated{}, root.next(t).Event)
			root.quiet(t, r, n)
			assert.Equal(t, 1, r.events.Watchers())
		})
	})

	t.Run("deleted, readable: was deleted", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 0)
			n := r.repo("gone", domain.VisibilityPrivate)
			w := r.watch(ctx, domain.Owner(), ports.WatchParams{Topics: []string{"repo:gone"}})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())

			r.feed <- domain.RepoDeleted{Repo: n, RepoID: eventRepoID(n), Visibility: domain.VisibilityPrivate, At: now, CreatedAt: now}
			synctest.Wait()
			require.Len(t, w.got, 1)
			require.IsType(t, domain.RepoDeleted{}, (<-w.got).Event)
			select {
			case err := <-w.done:
				require.ErrorIs(t, err, domain.ErrNotFound)
				assert.Contains(t, err.Error(), `repository "gone" was deleted`)
			default:
				t.Fatal("the watch did not end")
			}
		})
	})
}

// laggingWatch is a watch whose send blocks on its first event until the test
// releases it, so that the watch falls behind a small buffer. Its events
// after the first are on got, and how it ended on done.
func (r *eventRig) laggingWatch(ctx context.Context, p domain.Principal, params ports.WatchParams) (w *watcher, blocked, release chan struct{}) {
	w = &watcher{got: make(chan ports.WatchEvent, 64), done: make(chan error, 1)}
	blocked, release = make(chan struct{}), make(chan struct{})
	first := true
	go func() {
		w.done <- r.events.Watch(ctx, p, params, func(e ports.WatchEvent) error {
			if first {
				first = false
				close(blocked)
				<-release
				return nil
			}
			w.got <- e
			return nil
		})
	}()
	return w, blocked, release
}

// A watch that falls behind loses the events that would have ended it: after
// its gap it checks that it may still read the repositories of its topics,
// and ends with the bare not found when it may not, or when one is gone.
func TestLaggingRepoWatchEndsOnceAccessIsLost(t *testing.T) {
	t.Parallel()
	expectEnd := func(t *testing.T, w *watcher) {
		t.Helper()
		synctest.Wait()
		require.Len(t, w.got, 1, "the gap, then nothing")
		assert.True(t, (<-w.got).Gap)
		select {
		case err := <-w.done:
			require.ErrorIs(t, err, domain.ErrNotFound)
			assert.Equal(t, domain.ErrNotFound.Error(), err.Error(), "nothing about the fate of the repository")
		default:
			t.Fatal("the watch did not end")
		}
	}

	for _, tc := range []struct {
		name string
		lose func(r *eventRig, l *liveRepo, n domain.RepoName)
	}{
		{"made private: the lagging path", func(r *eventRig, l *liveRepo, n domain.RepoName) {
			l.set(func(repo *domain.Repo) { repo.Visibility = domain.VisibilityPrivate })
			r.feed <- domain.RepoUpdated{Repo: n, RepoID: eventRepoID(n), At: now, Visibility: domain.VisibilityPrivate, Previous: domain.VisibilityPublic, CreatedAt: now}
			r.push(n, 2)
		}},
		{"made private: a gap of the feeder", func(r *eventRig, l *liveRepo, _ domain.RepoName) {
			l.set(func(repo *domain.Repo) { repo.Visibility = domain.VisibilityPrivate })
			r.feed <- domain.EventGap{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r := newEventRig(t, 1)
				l, n := r.liveRepo("x", domain.VisibilityPublic, now)
				w, blocked, release := r.laggingWatch(ctx, domain.Anonymous(), ports.WatchParams{Topics: []string{"repo:x"}})
				synctest.Wait()
				require.Equal(t, 1, r.events.Watchers())
				r.push(n, 1)
				<-blocked
				tc.lose(r, l, n)
				synctest.Wait()
				close(release)
				expectEnd(t, w)
			})
		})
	}

	t.Run("deleted while lagging", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 1)
			n := name(t, "x")
			repo := domain.Repo{ID: eventRepoID(n), Name: n, Visibility: domain.VisibilityPublic, CreatedAt: now}
			var mu sync.Mutex
			deleted := false
			r.meta.EXPECT().Get(mock.Anything, n).Return(repo, nil).Once() // the topic
			r.meta.EXPECT().GetByID(mock.Anything, repo.ID).RunAndReturn(func(context.Context, domain.RepoID) (domain.Repo, error) {
				mu.Lock()
				defer mu.Unlock()
				if deleted {
					return domain.Repo{}, domain.ErrNotFound
				}
				return repo, nil
			})
			w, blocked, release := r.laggingWatch(ctx, domain.Anonymous(), ports.WatchParams{Topics: []string{"repo:x"}})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.push(n, 1)
			<-blocked
			mu.Lock()
			deleted = true
			mu.Unlock()
			r.feed <- domain.RepoDeleted{Repo: n, RepoID: repo.ID, Visibility: domain.VisibilityPublic, At: now, CreatedAt: now}
			r.feed <- domain.RepoCreated{Repo: n, RepoID: "id-other", Visibility: domain.VisibilityPublic, At: now}
			synctest.Wait()
			close(release)
			expectEnd(t, w)
		})
	})

	// A store error after the gap ends the watch with that error, not with
	// not found; a watch cancelled during the check ends with nil and replays
	// nothing.
	dbDown := errors.New("db down")

	// lag starts a lagging watch of repo:x as anonymous, makes it lose
	// events, then makes GetByID answer with fail, and releases the watch.
	// It returns the watch and how many times GetByID failed.
	lag := func(t *testing.T, ctx context.Context, fail func() (domain.Repo, error)) (*watcher, *atomic.Int32) {
		r := newEventRig(t, 1)
		n := name(t, "x")
		repo := domain.Repo{ID: eventRepoID(n), Name: n, Visibility: domain.VisibilityPublic, CreatedAt: now}
		var failing atomic.Bool
		var failures atomic.Int32
		r.meta.EXPECT().Get(mock.Anything, n).Return(repo, nil).Once() // the topic
		r.meta.EXPECT().GetByID(mock.Anything, repo.ID).RunAndReturn(func(context.Context, domain.RepoID) (domain.Repo, error) {
			if failing.Load() {
				failures.Add(1)
				return fail()
			}
			return repo, nil
		})
		w, blocked, release := r.laggingWatch(ctx, domain.Anonymous(), ports.WatchParams{Topics: []string{"repo:x"}})
		synctest.Wait()
		require.Equal(t, 1, r.events.Watchers())
		r.push(n, 1)
		<-blocked
		r.push(n, 2)
		r.push(n, 3)
		synctest.Wait()
		failing.Store(true)
		close(release)
		synctest.Wait()
		return w, &failures
	}

	t.Run("store error", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w, _ := lag(t, ctx, func() (domain.Repo, error) { return domain.Repo{}, dbDown })
			require.Len(t, w.got, 1, "the gap, then nothing")
			assert.True(t, (<-w.got).Gap)
			select {
			case err := <-w.done:
				require.ErrorIs(t, err, dbDown)
				assert.NotErrorIs(t, err, domain.ErrNotFound)
			default:
				t.Fatal("the watch did not end")
			}
		})
	})

	t.Run("cancelled during the check", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w, failures := lag(t, ctx, func() (domain.Repo, error) {
				cancel()
				return domain.Repo{}, ctx.Err()
			})
			require.Len(t, w.got, 1, "the gap, then nothing")
			assert.True(t, (<-w.got).Gap)
			select {
			case err := <-w.done:
				require.NoError(t, err)
			default:
				t.Fatal("the watch did not end")
			}
			assert.Equal(t, int32(1), failures.Load(), "the buffer is not replayed")
		})
	})

	// A watch cancelled during the check of a feeder gap stops there: the
	// events after the gap in the same batch are not processed.
	t.Run("cancelled during the check of a feeder gap", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 8) // the gap and the pushes after it stay buffered
			n := name(t, "x")
			repo := domain.Repo{ID: eventRepoID(n), Name: n, Visibility: domain.VisibilityPublic, CreatedAt: now}
			var failing atomic.Bool
			var reads atomic.Int32
			r.meta.EXPECT().Get(mock.Anything, n).Return(repo, nil).Once() // the topic
			r.meta.EXPECT().GetByID(mock.Anything, repo.ID).RunAndReturn(func(context.Context, domain.RepoID) (domain.Repo, error) {
				if failing.Load() {
					reads.Add(1)
					cancel()
					return domain.Repo{}, ctx.Err()
				}
				return repo, nil
			})
			w, blocked, release := r.laggingWatch(ctx, domain.Anonymous(), ports.WatchParams{Topics: []string{"repo:x"}})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.push(n, 1)
			<-blocked
			r.feed <- domain.EventGap{}
			r.push(n, 2)
			r.push(n, 3)
			synctest.Wait()
			failing.Store(true)
			close(release)
			synctest.Wait()
			require.Len(t, w.got, 1, "the gap, then nothing")
			assert.True(t, (<-w.got).Gap)
			select {
			case err := <-w.done:
				require.NoError(t, err)
			default:
				t.Fatal("the watch did not end")
			}
			assert.Equal(t, int32(1), reads.Load(), "the pushes after the gap are not processed")
		})
	})

	// A feeder gap (the EventGap event, not a watch that fell behind) with two
	// repository topics: only y fails the check, whatever the order the watch
	// reads them in.
	t.Run("a feeder gap, one of two repositories made private", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newEventRig(t, 1)
			_, x := r.liveRepo("x", domain.VisibilityPublic, now)
			ly, _ := r.liveRepo("y", domain.VisibilityPublic, now)
			w, blocked, release := r.laggingWatch(ctx, domain.Anonymous(), ports.WatchParams{Topics: []string{"repo:x", "repo:y"}})
			synctest.Wait()
			require.Equal(t, 1, r.events.Watchers())
			r.push(x, 1)
			<-blocked
			ly.set(func(repo *domain.Repo) { repo.Visibility = domain.VisibilityPrivate })
			r.feed <- domain.EventGap{}
			synctest.Wait()
			close(release)
			expectEnd(t, w)
		})
	})
}

// A replayed update that made the repository private, of a repository public
// again now: the watcher who could read it before gets the notice, and its
// watch goes on, for it may read the repository.
func TestReplayedPrivateUpdateOfARepositoryPublicAgain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := newEventRig(t, 0)
		l, n := r.liveRepo("flip", domain.VisibilityPublic, now)
		root := r.watch(ctx, domain.Root(), ports.WatchParams{})
		synctest.Wait()
		r.push(n, 1)
		anchor := root.next(t).ID

		l.set(func(repo *domain.Repo) { repo.Visibility = domain.VisibilityPrivate })
		r.feed <- domain.RepoUpdated{Repo: n, RepoID: eventRepoID(n), At: now, Visibility: domain.VisibilityPrivate, Previous: domain.VisibilityPublic, CreatedAt: now}
		root.next(t)
		l.set(func(repo *domain.Repo) { repo.Visibility = domain.VisibilityPublic })
		r.feed <- domain.RepoUpdated{Repo: n, RepoID: eventRepoID(n), At: now, Visibility: domain.VisibilityPublic, Previous: domain.VisibilityPrivate, CreatedAt: now}
		root.next(t)

		w := r.watch(ctx, domain.Anonymous(), ports.WatchParams{Topics: []string{"repo:flip"}, ResumeAfter: anchor})
		notice := w.next(t)
		require.IsType(t, domain.RepoUpdated{}, notice.Event)
		require.NotNil(t, notice.Repo)
		assert.Equal(t, domain.VisibilityPrivate, notice.Repo.Visibility, "the notice of the private era")
		up := w.next(t)
		require.IsType(t, domain.RepoUpdated{}, up.Event)
		assert.Equal(t, domain.VisibilityPublic, up.Event.(domain.RepoUpdated).Visibility)
		w.quiet(t, r, n)
		assert.Equal(t, 2, r.events.Watchers(), "the watch goes on")
	})
}
