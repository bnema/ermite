// SPDX-License-Identifier: AGPL-3.0-or-later

package githubapi

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
)

// noFollow does a request without following redirects.
func (r *rig) noFollow(t *testing.T, method, path string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, r.srv.URL+path, strings.NewReader(""))
	require.NoError(t, err)
	c := *r.srv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp
}

// A GET or HEAD that finds no repository under a former name of one the caller
// reads redirects, temporarily, to the same URL under the current name: the
// runner and git follow it, so actions/checkout and the release actions keep
// working after a rename. Anything else stays GitHub's 404.
func TestFormerNameRedirects(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, method, path string
		want               int
		location           string
	}{
		{"lookup failure", "GET", "/repos/acme/broken", 500, ""},
		{"escaped", "GET", "/repos/%61cme/%6Fld-proj/tarball/a%2Fb", 307, Prefix + "/repos/%61cme/proj/tarball/a%2Fb"},
		{"repository", "GET", "/repos/acme/old-proj", 307, Prefix + "/repos/acme/proj"},
		{"hash algorithm", "GET", "/repos/acme/old-proj/hash-algorithm", 307, Prefix + "/repos/acme/proj/hash-algorithm"},
		{"tarball with a ref and a query", "GET", "/repos/acme/old-proj/tarball/feature/x?a=1", 307, Prefix + "/repos/acme/proj/tarball/feature/x?a=1"},
		{"head of a tarball", "HEAD", "/repos/acme/old-proj/tarball", 307, Prefix + "/repos/acme/proj/tarball"},
		{"pull files", "GET", "/repos/acme/old-proj/pulls/3/files?page=2", 307, Prefix + "/repos/acme/proj/pulls/3/files?page=2"},
		{"api/v3 alias", "GET", "/api/v3/repos/acme/old-proj", 307, Prefix + "/api/v3/repos/acme/proj"},
		{"release", "GET", "/repos/acme/old-proj/releases/latest", 307, Prefix + "/repos/acme/proj/releases/latest"},
		{"no former name", "GET", "/repos/acme/nothing", 404, ""},
		{"a write", "POST", "/repos/acme/old-proj/releases", 404, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, func(c *Config) { c.Releases = mocks.NewGitHubReleaseAPI(t) })
			r.api.EXPECT().GetRepo(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, domain.ErrNotFound).Maybe()
			r.api.EXPECT().HashAlgorithm(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", domain.ErrNotFound).Maybe()
			r.api.EXPECT().TarballName(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", domain.ErrNotFound).Maybe()
			r.api.EXPECT().Tarball(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(domain.ErrNotFound).Maybe()
			r.api.EXPECT().ListPullFiles(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, "", domain.ErrNotFound).Maybe()
			rel := r.h.cfg.Releases.(*mocks.GitHubReleaseAPI)
			rel.EXPECT().GetRelease(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, domain.ErrNotFound).Maybe()
			rel.EXPECT().CreateRelease(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, domain.ErrNotFound).Maybe()
			resp := r.noFollow(t, tt.method, Prefix+tt.path)
			require.Equal(t, tt.want, resp.StatusCode)
			assert.Equal(t, tt.location, resp.Header.Get("Location"))
			if tt.want == http.StatusTemporaryRedirect {
				assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
			}
		})
	}
}
