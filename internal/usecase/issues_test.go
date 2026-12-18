// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

type issueUnit struct {
	meta   *mocks.RepoMetaStore
	store  *mocks.IssueStore
	mrs    *mocks.MergeRequestStore
	bus    *mocks.EventBus
	issues *usecase.Issues
	repo   domain.Repo
}

func newIssueUnit(t *testing.T, vis domain.Visibility, mode domain.IssuesMode) *issueUnit {
	t.Helper()
	settings := domain.DefaultRepoSettings()
	settings.Issues = mode
	u := &issueUnit{
		meta:  mocks.NewRepoMetaStore(t),
		store: mocks.NewIssueStore(t),
		mrs:   mocks.NewMergeRequestStore(t),
		bus:   mocks.NewEventBus(t),
		repo:  domain.Repo{ID: "proj-id", Name: name(t, "proj"), Visibility: vis, Settings: settings},
	}
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().Return(now).Maybe()
	u.meta.EXPECT().Get(mock.Anything, u.repo.Name).Return(u.repo, nil).Maybe()
	expectRepoMutation(t, u.meta, u.repo, mock.MatchedBy(func(r domain.Repo) bool { return r.ActiveAt.Equal(now) && r.PushedAt.IsZero() })).Maybe()
	u.issues = usecase.NewIssues(usecase.IssuesConfig{Meta: u.meta, Store: u.store, MergeRequests: u.mrs, Bus: u.bus, Clock: clock})
	return u
}

func issuePrincipal(scopes ...domain.Scope) domain.Principal {
	return domain.TokenPrincipal(domain.Token{ID: "t", Label: "agent-1", Scopes: scopes, BranchPrefixes: []string{"agent/"}})
}

func TestIssuesOffHidesEverything(t *testing.T) {
	t.Parallel()
	for _, mode := range []domain.IssuesMode{domain.IssuesOff, ""} {
		u := newIssueUnit(t, domain.VisibilityPublic, mode)
		ctx, n := context.Background(), u.repo.Name
		_, err := u.issues.Create(ctx, domain.Root(), n, ports.CreateIssueParams{Title: "t"})
		assert.ErrorIs(t, err, domain.ErrNotFound)
		_, err = u.issues.List(ctx, domain.Root(), n, ports.ListIssuesParams{})
		assert.ErrorIs(t, err, domain.ErrNotFound)
		_, err = u.issues.Get(ctx, domain.Owner(), n, 1)
		assert.ErrorIs(t, err, domain.ErrNotFound)
		_, err = u.issues.AddComment(ctx, domain.Root(), n, 1, "x")
		assert.ErrorIs(t, err, domain.ErrNotFound)
		_, err = u.issues.Close(ctx, domain.Root(), n, 1)
		assert.ErrorIs(t, err, domain.ErrNotFound)
		_, err = u.issues.Reopen(ctx, domain.Root(), n, 1)
		assert.ErrorIs(t, err, domain.ErrNotFound)
		u.mrs.EXPECT().Get(mock.Anything, n, int64(1)).Return(domain.MergeRequest{Number: 1}, nil)
		kind, err := u.issues.Kind(ctx, domain.Root(), n, 1)
		require.NoError(t, err)
		assert.Equal(t, domain.NumberMergeRequest, kind)
	}
}

func TestIssueAccessRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("private repository hides reads", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPrivate, domain.IssuesOwner)
		_, err := u.issues.List(ctx, domain.Anonymous(), u.repo.Name, ports.ListIssuesParams{})
		assert.ErrorIs(t, err, domain.ErrNotFound)
		_, err = u.issues.Get(ctx, issuePrincipal(domain.ScopeIssueWrite), u.repo.Name, 1)
		assert.ErrorIs(t, err, domain.ErrNotFound, "issue:write does not read")
	})
	t.Run("writes", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		p := ports.CreateIssueParams{Title: "t"}
		_, err := u.issues.Create(ctx, domain.Anonymous(), u.repo.Name, p)
		assert.ErrorIs(t, err, domain.ErrUnauthenticated)
		_, err = u.issues.Create(ctx, issuePrincipal(domain.ScopeRepoRead), u.repo.Name, p)
		assert.ErrorIs(t, err, domain.ErrForbidden)
	})
	t.Run("private write without the scope", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPrivate, domain.IssuesOwner)
		_, err := u.issues.Create(ctx, issuePrincipal(domain.ScopeRepoWrite), u.repo.Name, ports.CreateIssueParams{Title: "t"})
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
}

func TestIssueCreateAndTransitions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := issuePrincipal(domain.ScopeIssueWrite) // branch-limited: issues write no ref

	t.Run("create", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPrivate, domain.IssuesOwner)
		u.store.EXPECT().Create(mock.Anything, u.repo.ID, mock.MatchedBy(func(i domain.Issue) bool {
			return i.Repo == u.repo.Name && i.Title.String() == "Crash" && i.Body.String() == "why" &&
				i.State == domain.IssueStateOpen && i.Author == "agent-1" && i.CreatedAt.Equal(now)
		})).RunAndReturn(func(_ context.Context, _ domain.RepoID, i domain.Issue) (domain.Issue, error) {
			i.Number = 7
			return i, nil
		})
		u.bus.EXPECT().Publish(mock.Anything, mock.MatchedBy(func(ev domain.Event) bool {
			o, ok := ev.(domain.IssueOpened)
			return ok && o.Issue.Number == 7 && o.Visibility == domain.VisibilityPrivate
		})).Return()
		got, err := u.issues.Create(ctx, p, u.repo.Name, ports.CreateIssueParams{Title: " Crash ", Body: "why"})
		require.NoError(t, err)
		assert.EqualValues(t, 7, got.Number)
		u.meta.AssertCalled(t, "MutateForRepo", mock.Anything, u.repo.Name, u.repo.ID, mock.Anything)
	})

	t.Run("invalid text stores nothing", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPrivate, domain.IssuesOwner)
		_, err := u.issues.Create(ctx, p, u.repo.Name, ports.CreateIssueParams{Title: ""})
		var fe *domain.InvalidFieldsError
		require.ErrorAs(t, err, &fe)
	})

	open := domain.Issue{Repo: name(t, "proj"), Number: 3, State: domain.IssueStateOpen, Version: 1}

	t.Run("close with every update conflicting is an error and publishes nothing", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(open, nil)
		u.store.EXPECT().Update(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(domain.ErrConflict)
		_, err := u.issues.Close(ctx, p, u.repo.Name, 3)
		assert.ErrorIs(t, err, domain.ErrConflict)
	})

	t.Run("close retries a conflict then publishes", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(open, nil).Twice()
		u.store.EXPECT().Update(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(domain.ErrConflict).Once()
		u.store.EXPECT().Update(mock.Anything, u.repo.ID, mock.MatchedBy(func(i domain.Issue) bool { return i.State == domain.IssueStateClosed }), mock.Anything).Return(nil).Once()
		u.bus.EXPECT().Publish(mock.Anything, mock.MatchedBy(func(ev domain.Event) bool {
			c, ok := ev.(domain.IssueClosed)
			return ok && c.Issue.State == domain.IssueStateClosed
		})).Return()
		got, err := u.issues.Close(ctx, p, u.repo.Name, 3)
		require.NoError(t, err)
		assert.Equal(t, domain.IssueStateClosed, got.State)
	})

	t.Run("close of a closed issue", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		closed := open
		closed.State = domain.IssueStateClosed
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(closed, nil)
		_, err := u.issues.Close(ctx, p, u.repo.Name, 3)
		assert.ErrorIs(t, err, domain.ErrPreconditionFailed)
	})

	t.Run("reopen", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		closed := open
		closed.State = domain.IssueStateClosed
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(closed, nil)
		u.store.EXPECT().Update(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		u.bus.EXPECT().Publish(mock.Anything, mock.MatchedBy(func(ev domain.Event) bool { _, ok := ev.(domain.IssueReopened); return ok })).Return()
		got, err := u.issues.Reopen(ctx, p, u.repo.Name, 3)
		require.NoError(t, err)
		assert.Equal(t, domain.IssueStateOpen, got.State)
	})

	t.Run("reopen of an open issue", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(open, nil)
		_, err := u.issues.Reopen(ctx, p, u.repo.Name, 3)
		assert.ErrorIs(t, err, domain.ErrPreconditionFailed)
	})
}

func TestIssueAddComment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := issuePrincipal(domain.ScopeIssueWrite)
	issue := domain.Issue{Repo: name(t, "proj"), Number: 3, State: domain.IssueStateClosed, CommentSeq: 4, Version: 1}

	t.Run("every save conflicting is an error and publishes nothing", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(issue, nil)
		u.store.EXPECT().SaveComment(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(domain.ErrConflict)
		_, err := u.issues.AddComment(ctx, p, u.repo.Name, 3, "hi") // the bus mock fails on any Publish
		assert.ErrorIs(t, err, domain.ErrConflict)
	})

	t.Run("on a closed issue, with a retry", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		fresh := issue
		fresh.CommentSeq = 5
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(issue, nil).Once()
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(fresh, nil).Once()
		u.store.EXPECT().SaveComment(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(domain.ErrConflict).Once()
		u.store.EXPECT().SaveComment(mock.Anything, u.repo.ID, mock.MatchedBy(func(i domain.Issue) bool { return i.CommentSeq == 6 }),
			mock.MatchedBy(func(c domain.IssueComment) bool { return c.ID == 6 && c.Author == "agent-1" && c.Text.String() == "hi" })).Return(nil).Once()
		u.bus.EXPECT().Publish(mock.Anything, mock.MatchedBy(func(ev domain.Event) bool {
			c, ok := ev.(domain.IssueCommented)
			return ok && c.Number == 3 && c.Comment.ID == 6
		})).Return()
		c, err := u.issues.AddComment(ctx, p, u.repo.Name, 3, "hi")
		require.NoError(t, err)
		assert.EqualValues(t, 6, c.ID)
	})

	t.Run("blank", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(issue, nil)
		_, err := u.issues.AddComment(ctx, p, u.repo.Name, 3, " \n ")
		var fe *domain.InvalidFieldsError
		require.ErrorAs(t, err, &fe)
	})

	t.Run("full", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		full := issue
		full.CommentSeq = usecase.MaxCommentsPerIssue
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(full, nil)
		_, err := u.issues.AddComment(ctx, p, u.repo.Name, 3, "x")
		assert.ErrorIs(t, err, domain.ErrResourceExhausted)
	})
}

func TestIssueKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("issue", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(1)).Return(domain.Issue{Number: 1}, nil)
		k, err := u.issues.Kind(ctx, domain.Anonymous(), u.repo.Name, 1)
		require.NoError(t, err)
		assert.Equal(t, domain.NumberIssue, k)
	})
	t.Run("merge request", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(1)).Return(domain.Issue{}, domain.ErrNotFound)
		u.mrs.EXPECT().Get(mock.Anything, u.repo.Name, int64(1)).Return(domain.MergeRequest{Number: 1}, nil)
		k, err := u.issues.Kind(ctx, domain.Anonymous(), u.repo.Name, 1)
		require.NoError(t, err)
		assert.Equal(t, domain.NumberMergeRequest, k)
	})
	t.Run("none", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
		u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(1)).Return(domain.Issue{}, domain.ErrNotFound)
		u.mrs.EXPECT().Get(mock.Anything, u.repo.Name, int64(1)).Return(domain.MergeRequest{}, domain.ErrNotFound)
		k, err := u.issues.Kind(ctx, domain.Anonymous(), u.repo.Name, 1)
		require.NoError(t, err)
		assert.Equal(t, domain.NumberNone, k)
	})
	t.Run("private repository", func(t *testing.T) {
		t.Parallel()
		u := newIssueUnit(t, domain.VisibilityPrivate, domain.IssuesOwner)
		_, err := u.issues.Kind(ctx, domain.Anonymous(), u.repo.Name, 1)
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
}

func TestIssueTransitionMatrix(t *testing.T) {
	for _, from := range []domain.IssueState{domain.IssueStateOpen, domain.IssueStateClosed, domain.IssueStateResolved} {
		for _, to := range []domain.IssueState{domain.IssueStateOpen, domain.IssueStateClosed, domain.IssueStateResolved} {
			t.Run(string(from)+"/"+string(to), func(t *testing.T) {
				u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
				ctx, p := context.Background(), issuePrincipal(domain.ScopeIssueWrite)
				u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(domain.Issue{Repo: u.repo.Name, Number: 3, State: from, ClosedByMergeRequest: 9}, nil)
				allowed := (from == domain.IssueStateOpen && to != domain.IssueStateOpen) || (from != domain.IssueStateOpen && to == domain.IssueStateOpen)
				kind := map[domain.IssueState]domain.IssueEventKind{domain.IssueStateOpen: domain.IssueEventReopened, domain.IssueStateClosed: domain.IssueEventClosed, domain.IssueStateResolved: domain.IssueEventResolved}[to]
				if allowed {
					u.store.EXPECT().Update(mock.Anything, u.repo.ID, mock.MatchedBy(func(i domain.Issue) bool {
						return i.State == to && i.ClosedByMergeRequest == 0 && i.UpdatedAt.Equal(now)
					}), mock.MatchedBy(func(e []domain.IssueEvent) bool {
						return len(e) == 1 && e[0].Kind == kind && e[0].Actor == "agent-1" && e[0].CreatedAt.Equal(now) && e[0].MergeRequest == 0
					})).Return(nil).Once()
					u.bus.EXPECT().Publish(mock.Anything, mock.MatchedBy(func(e domain.Event) bool { return e.EventKind() == "issue."+string(kind) })).Return().Once()
				}
				fn := u.issues.Close
				if to == domain.IssueStateOpen {
					fn = u.issues.Reopen
				}
				if to == domain.IssueStateResolved {
					fn = u.issues.Resolve
				}
				got, err := fn(ctx, p, u.repo.Name, 3)
				if allowed {
					require.NoError(t, err)
					assert.Equal(t, to, got.State)
				} else {
					require.ErrorIs(t, err, domain.ErrPreconditionFailed)
				}
			})
		}
	}
}

func TestIssueHistoryTitles(t *testing.T) {
	u := newIssueUnit(t, domain.VisibilityPublic, domain.IssuesOwner)
	u.store.EXPECT().Get(mock.Anything, u.repo.Name, int64(3)).Return(domain.Issue{Number: 3}, nil)
	u.store.EXPECT().ListComments(mock.Anything, u.repo.Name, int64(3)).Return(nil, nil)
	events := []domain.IssueEvent{{ID: 1, MergeRequest: 4}, {ID: 2, MergeRequest: 4}, {ID: 3, MergeRequest: 5}, {ID: 4}}
	u.store.EXPECT().ListEvents(mock.Anything, u.repo.Name, int64(3)).Return(events, nil)
	title, err := domain.ParseMRTitle("Fix crash")
	require.NoError(t, err)
	u.mrs.EXPECT().Get(mock.Anything, u.repo.Name, int64(4)).Return(domain.MergeRequest{Title: title}, nil).Once()
	u.mrs.EXPECT().Get(mock.Anything, u.repo.Name, int64(5)).Return(domain.MergeRequest{}, domain.ErrNotFound).Once()
	d, err := u.issues.Get(context.Background(), domain.Root(), u.repo.Name, 3)
	require.NoError(t, err)
	require.Len(t, d.Events, 4)
	for n, event := range events {
		assert.Equal(t, event, d.Events[n].Event)
	}
	assert.Equal(t, title, d.Events[0].MergeRequestTitle)
	assert.Equal(t, title, d.Events[1].MergeRequestTitle)
	assert.True(t, d.Events[2].MergeRequestTitle == (domain.MRTitle{}))
}

func TestResolveAccess(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode domain.IssuesMode
		p    domain.Principal
		want error
	}{
		{"off", domain.IssuesOff, domain.Root(), domain.ErrNotFound},
		{"anonymous", domain.IssuesOwner, domain.Anonymous(), domain.ErrUnauthenticated},
		{"read only", domain.IssuesOwner, issuePrincipal(domain.ScopeRepoRead), domain.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newIssueUnit(t, domain.VisibilityPublic, tc.mode)
			_, err := u.issues.Resolve(context.Background(), tc.p, u.repo.Name, 1)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestIssueCountOpenAccess(t *testing.T) {
	for _, tc := range []struct {
		name    string
		vis     domain.Visibility
		mode    domain.IssuesMode
		p       domain.Principal
		allowed bool
	}{
		{"public", domain.VisibilityPublic, domain.IssuesOwner, domain.Anonymous(), true},
		{"private owner", domain.VisibilityPrivate, domain.IssuesOwner, domain.Owner(), true},
		{"private anonymous", domain.VisibilityPrivate, domain.IssuesOwner, domain.Anonymous(), false},
		{"write is not read", domain.VisibilityPrivate, domain.IssuesOwner, issuePrincipal(domain.ScopeIssueWrite), false},
		{"disabled owner", domain.VisibilityPublic, domain.IssuesOff, domain.Owner(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newIssueUnit(t, tc.vis, tc.mode)
			if tc.allowed {
				u.store.EXPECT().CountOpen(mock.Anything, u.repo.Name).Return(3, nil).Once()
			}
			n, err := u.issues.CountOpen(t.Context(), tc.p, u.repo.Name)
			if tc.allowed {
				require.NoError(t, err)
				assert.Equal(t, 3, n)
			} else {
				require.ErrorIs(t, err, domain.ErrNotFound)
				assert.Zero(t, n)
			}
		})
	}
}
