// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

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
