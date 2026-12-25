// SPDX-License-Identifier: AGPL-3.0-or-later

package githttp_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// doNoFollow is rig.do without following redirects.
func (r *rig) doNoFollow(t *testing.T, method, path, pass string) (int, http.Header) {
	t.Helper()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("0000")
	}
	req, err := http.NewRequest(method, r.srv.URL+path, body)
	require.NoError(t, err)
	if pass != "" {
		req.SetBasicAuth("x", pass)
	}
	client := *r.srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header
}

// A former name of a repository the caller may read redirects, temporarily
// and uncached, to the same URL under the current name; one it may not read,
// or no former name, is answered as before: 401 for an anonymous caller, 404
// otherwise.
func TestHandlerRedirectsAFormerName(t *testing.T) {
	t.Parallel()
	const refs = "/info/refs?service=git-upload-pack"
	tests := []struct {
		name, method, path, pass string
		want                     int
		location                 string // expected Location when 307
	}{
		{"with .git", "GET", "/old-pub.git" + refs, "", 307, "/pub.git" + refs},
		{"without .git", "GET", "/old-pub" + refs, "", 307, "/pub" + refs},
		{"owner form", "GET", "/acme/old-pub" + refs, "", 307, "/acme/pub" + refs},
		{"owner form with .git, as spelled", "GET", "/ACME/old-pub.git" + refs, "", 307, "/ACME/pub.git" + refs},
		{"upload-pack", "POST", "/old-pub.git/git-upload-pack", "", 307, "/pub.git/git-upload-pack"},
		{"private, reader", "GET", "/old-priv.git" + refs, "reader-secret", 307, "/priv.git" + refs},
		{"private, root", "GET", "/old-priv" + refs, "root-secret", 307, "/priv" + refs},
		{"private, anonymous", "GET", "/old-priv.git" + refs, "", 401, ""},
		{"unknown, anonymous", "GET", "/old-none.git" + refs, "", 401, ""},
		{"unknown, root", "GET", "/old-none.git" + refs, "root-secret", 404, ""},
		{"lookup failure", "GET", "/old-boom.git" + refs, "root-secret", 500, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, nil)
			code, hdr := r.doNoFollow(t, tt.method, tt.path, tt.pass)
			require.Equal(t, tt.want, code)
			assert.Equal(t, tt.location, hdr.Get("Location"))
			if tt.want == http.StatusTemporaryRedirect {
				assert.Equal(t, "no-store", hdr.Get("Cache-Control"))
			}
		})
	}
}

// The ref advertisement of a push to a former name redirects, so that git
// pushes to the current name; the pack itself, which git never sends after a
// redirect, is not found. A former name is never a repository to create.
func TestHandlerRedirectsAPushToAFormerName(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.setPushErr(domain.ErrNotFound) // what Pushes.Open answers a former name
	code, hdr := r.doNoFollow(t, "GET", "/old-pub.git/info/refs?service=git-receive-pack", "root-secret")
	assert.Equal(t, http.StatusTemporaryRedirect, code)
	assert.Equal(t, "/pub.git/info/refs?service=git-receive-pack", hdr.Get("Location"))
	assert.Equal(t, "no-store", hdr.Get("Cache-Control"))

	code, hdr = r.doNoFollow(t, "POST", "/old-pub.git/git-receive-pack", "root-secret")
	assert.Equal(t, http.StatusNotFound, code)
	assert.Empty(t, hdr.Get("Location"))
	assert.Equal(t, []bool{true, false}, r.takePushCalls())
}
