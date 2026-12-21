// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

func TestRenameRepositoryForm(t *testing.T) {
	t.Parallel()
	repos := mocks.NewRepoService(t)
	s := newTestServer(t, Config{Repos: repos, Browse: mocks.NewBrowseService(t), Sessions: newSessions(t, "tok"), Limiter: &countingLimiter{}})
	id := domain.NewRepoID()
	name := repoName(t, "after")
	repos.EXPECT().Update(mock.Anything, domain.Owner(), repoName(t, "before"), ports.UpdateRepoParams{NewName: &name, ExpectedID: id}).Return(domain.Repo{Name: name}, nil).Once()
	post := func(owner bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/before/-/rename", strings.NewReader(url.Values{"new_name": {"after"}, "repo_id": {string(id)}}.Encode()))
		r.Header.Set("Origin", testPublicURL)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if owner {
			r.AddCookie(&http.Cookie{Name: CookieName, Value: "tok"})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	require.Equal(t, http.StatusForbidden, post(false).Code)
	w := post(true)
	require.Equal(t, http.StatusSeeOther, w.Code)
	require.Equal(t, "/after", w.Header().Get("Location"))
}

func TestRenameFormPlacement(t *testing.T) {
	t.Parallel()
	owner := context.WithValue(t.Context(), signedInKey{}, struct{}{})
	l := Layout{Repo: "proj", RepoID: "id1", HasRail: true}
	render := func(ctx context.Context, c templ.Component) string {
		var b strings.Builder
		require.NoError(t, c.Render(ctx, &b))
		return b.String()
	}

	summary := render(owner, Shell(l, summaryRail(l, SummaryPage{})))
	aside := strings.Index(summary, `<aside class="rail"`)
	require.Positive(t, aside)
	rail := summary[aside:]
	assert.Contains(t, rail, `<section class="r-rename" aria-labelledby="r-rename">`, "in the rail")
	assert.NotContains(t, summary[:aside], "r-rename", "not above the README")
	assert.Contains(t, rail, `<form class="cform" method="post" action="/proj/-/rename">`)
	assert.Contains(t, rail, `<input id="rename-name" type="text" name="new_name" value="proj"`)

	empty := render(owner, State(l, StatePage{Code: "empty", Title: "proj is empty"}))
	state, form := strings.Index(empty, `class="state"`), strings.Index(empty, `class="r-rename"`)
	require.Positive(t, form)
	assert.Less(t, state, form, "under the empty state")

	assert.NotContains(t, render(t.Context(), Shell(l, summaryRail(l, SummaryPage{}))), "r-rename", "only for the owner")
	l.Archived = true
	assert.NotContains(t, render(owner, Shell(l, summaryRail(l, SummaryPage{}))), "r-rename", "not when archived")
}
