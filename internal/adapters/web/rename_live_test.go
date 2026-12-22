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
