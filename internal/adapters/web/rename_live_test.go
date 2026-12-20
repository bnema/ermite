// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

// On home, a rename moves the row: the row of the old name goes, the row of
// the new name comes. Without the old name (the use case withholds a private
// former name), only the new row comes; without access to the new name,
// only the old row goes.
func TestHomeFollowsARename(t *testing.T) {
	t.Parallel()
	old, newName := repoName(t, "old"), repoName(t, "new")
	srv := newTestServer(t, Config{Repos: reposServing(t, publicRepo(t, "new")), Browse: homeBrowse(t)})
	hidden := newTestServer(t, Config{Repos: reposServing(t), Browse: homeBrowse(t)})
	for _, tc := range []struct {
		name     string
		srv      *Server
		ev       domain.RepoRenamed
		gone     bool // the row of the old name is removed
		upserted bool // the row of the new name is added
	}{
		{"old name known", srv, domain.RepoRenamed{OldName: old, Repo: newName}, true, true},
		{"old name withheld", srv, domain.RepoRenamed{Repo: newName}, false, true},
		{"new name unreadable", hidden, domain.RepoRenamed{OldName: old, Repo: newName}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := (&liveStream{s: tc.srv}).render(t.Context(), ports.WatchEvent{ID: "b-1", Event: tc.ev})
			require.NoError(t, err)
			var html string
			for _, f := range got {
				assert.Equal(t, "home-list", f.event)
				html += f.html
			}
			want := 0
			if tc.gone {
				want++
				assert.Contains(t, html, `id="repo-old" data-gone`)
			}
			if tc.upserted {
				want++
				assert.Contains(t, html, `id="repo-new"`)
			}
			assert.Len(t, got, want)
			if !tc.gone {
				assert.NotContains(t, html, "old", "no trace of the old name")
			}
			assert.True(t, liveEvent(ports.WatchEvent{Event: tc.ev}), "the stream carries it")
		})
	}
}

// The RepoUpdated that comes before the rename of a repository made public
// in the same update reaches the page as the repository is now, under its
// new name: its row is drawn under that name, and the old name the visitor
// could not read appears nowhere.
func TestHomeUpdateOfARenamedRepositoryUsesTheDeliveredName(t *testing.T) {
	t.Parallel()
	view := publicRepo(t, "new")
	srv := newTestServer(t, Config{Repos: reposServing(t, view), Browse: homeBrowse(t)})
	ev := ports.WatchEvent{
		ID:    "b-1",
		Event: domain.RepoUpdated{Repo: repoName(t, "secret"), Visibility: domain.VisibilityPublic, Previous: domain.VisibilityPrivate},
		Repo:  &view,
	}
	got, err := (&liveStream{s: srv}).render(t.Context(), ev)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Contains(t, got[0].html, `id="repo-new"`)
	assert.NotContains(t, got[0].html, "secret")
}

// A repository page open under the old name reloads once, like after a
// deletion: its watch ends after the rename. A page under any other name
// does nothing.
func TestRepoPageReloadsOnceOnItsRename(t *testing.T) {
	t.Parallel()
	ev := ports.WatchEvent{ID: "b-1", Event: domain.RepoRenamed{OldName: repoName(t, "old"), Repo: repoName(t, "new")}}
	for _, view := range []string{"summary", "refs", "commits", "mr", "issues"} {
		got, err := (&liveStream{s: &Server{}, repo: "old", view: view}).render(t.Context(), ev)
		require.NoError(t, err, view)
		assert.Equal(t, gap, got, view)

		got, err = (&liveStream{s: &Server{}, repo: "new", view: view}).render(t.Context(), ev)
		require.NoError(t, err, view)
		assert.Empty(t, got, view)
	}
}

// A watch of the old name ends with not found after the rename (the use case
// does so): the stream, already answered with 200, sends the gap that
// reloads the page once, then ends; the old name now answers 404, which the
// page does not retry in a loop (ermiteLive.error).
func TestEventsStreamEndsAfterTheRepositoryIsRenamed(t *testing.T) {
	t.Parallel()
	m := mocks.NewEventService(t)
	m.EXPECT().Watch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ domain.Principal, params ports.WatchParams, send func(ports.WatchEvent) error) error {
			params.Ready()
			ev := domain.RepoRenamed{OldName: repoName(t, "x"), Repo: repoName(t, "y"), RepoID: "id-x"}
			if err := send(ports.WatchEvent{ID: "b-1", Event: ev}); err != nil {
				return err
			}
			return fmt.Errorf("%w: repository %q was renamed to %q", domain.ErrNotFound, "x", "y")
		}).Once()
	ts := httptest.NewServer(newTestServer(t, Config{
		Repos:  reposServing(t, publicRepo(t, "x")),
		Browse: mocks.NewBrowseService(t),
		Events: m,
	}))
	t.Cleanup(ts.Close)
	resp, _ := open(t, ts, "topic=repo:x&view=summary", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body) // ends: the handler closed the stream
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(body), "event: gap\n"), "one reload")
	assert.Contains(t, string(body), "event: gap\nid: b-1\ndata: gap\n\n")
}
