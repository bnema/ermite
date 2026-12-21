// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
)

// A GET or HEAD of a repository page under a former name redirects,
// temporarily and uncached, to the same path and query under the current
// name. A former name of a repository the caller cannot read, and a name that
// is no former name, keep the 404 page.
func TestFormerNameRedirects(t *testing.T) {
	t.Parallel()
	formers := map[string]string{"old-demo": "demo", "old-secret": "secret"}
	tests := []struct {
		name, method, target string
		want                 int
		location             string
	}{
		{"escaped name", http.MethodGet, "/%6Fld-demo/refs", 307, "/demo/refs"},
		{"summary", http.MethodGet, "/old-demo", 307, "/demo"},
		{"summary with a slash", http.MethodGet, "/old-demo/", 307, "/demo/"},
		{"a sub-path and the query", http.MethodGet, "/old-demo/commits/main?page=2&q=a%20b", 307, "/demo/commits/main?page=2&q=a%20b"},
		{"an escaped path", http.MethodGet, "/old-demo/blob/main/a%20b.txt", 307, "/demo/blob/main/a%20b.txt"},
		{"raw", http.MethodGet, "/old-demo/raw/main/README.md", 307, "/demo/raw/main/README.md"},
		{"a path without a page", http.MethodGet, "/old-demo/nothing/here", 307, "/demo/nothing/here"},
		{"head", http.MethodHead, "/old-demo/refs", 307, "/demo/refs"},
		{"unreadable", http.MethodGet, "/old-secret/refs", 404, ""},
		{"no former name", http.MethodGet, "/nothing/refs", 404, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := newTestServer(t, Config{Repos: reposRenamed(t, formers, publicRepo(t, "demo")), Browse: mocks.NewBrowseService(t)})
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.target, nil))
			require.Equal(t, tt.want, rec.Code)
			assert.Equal(t, tt.location, rec.Header().Get("Location"))
			if tt.want == http.StatusTemporaryRedirect {
				assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			}
		})
	}
}

func TestFormerOwnerName(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, Config{Owner: testOwner, Repos: reposRenamed(t, map[string]string{"owner": "demo"}, publicRepo(t, "demo")), Browse: mocks.NewBrowseService(t)})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/owner/refs", nil))
	require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
	assert.Equal(t, "/demo/refs", rec.Header().Get("Location"))
}

// The owner form first drops the owner (a permanent redirect of its own),
// then the former name redirects like any other.
func TestFormerNameUnderTheOwner(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, Config{Owner: testOwner, Repos: reposRenamed(t, map[string]string{"old-demo": "demo"}, publicRepo(t, "demo")), Browse: mocks.NewBrowseService(t)})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/owner/old-demo/refs?x=1", nil))
	require.Equal(t, http.StatusPermanentRedirect, rec.Code)
	require.Equal(t, "/old-demo/refs?x=1", rec.Header().Get("Location"))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/old-demo/refs?x=1", nil))
	assert.Equal(t, http.StatusTemporaryRedirect, rec.Code)
	assert.Equal(t, "/demo/refs?x=1", rec.Header().Get("Location"))
}

// Only reads redirect: a form or an htmx action under a former name stays
// not found. A storage failure is a server error.
func TestFormerNameOnlyForReads(t *testing.T) {
	t.Parallel()
	t.Run("post", func(t *testing.T) {
		t.Parallel()
		srv := newTestServer(t, Config{Repos: mocks.NewRepoService(t), Browse: mocks.NewBrowseService(t)}) // CurrentName is never asked
		r := httptest.NewRequest(http.MethodPost, "/old-demo/issues/1/close", nil)
		r.SetPathValue("repo", "old-demo")
		rec := httptest.NewRecorder()
		srv.fail(r.Context(), rec, r, domain.ErrNotFound)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Empty(t, rec.Header().Get("Location"))
	})
	t.Run("lookup failure", func(t *testing.T) {
		t.Parallel()
		repos := mocks.NewRepoService(t)
		repos.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything).Return(domain.Repo{}, domain.ErrNotFound).Once()
		repos.EXPECT().CurrentName(mock.Anything, domain.Anonymous(), repoName(t, "old-demo")).Return(domain.RepoName{}, errors.New("boom")).Once()
		srv := newTestServer(t, Config{Repos: repos, Browse: mocks.NewBrowseService(t)})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/old-demo/refs", nil))
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Empty(t, rec.Header().Get("Location"))
	})
}
