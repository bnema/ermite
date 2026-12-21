// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

func TestRenameViaCLI(t *testing.T) {
	h := newHarness(t, harnessOpts{env: map[string]string{"ERMITE_SECRETS_KEY": secretsKeyA}})
	c := &cliHarness{harness: h, url: h.srv.URL}
	original, err := h.forge.Repos.Create(h.ctx, domain.Root(), ports.CreateRepoParams{Name: h.name("before")})
	require.NoError(t, err)
	out := c.cli(t, adminToken, "repo", "edit", "before", "--name", "after", "--json").ok(t)
	assert.Contains(t, out.stdout, string(original.ID))
	assert.Contains(t, out.stdout, "after")
	require.Error(t, c.cli(t, adminToken, "repo", "show", "before").err)
	c.cli(t, adminToken, "repo", "create", "before").ok(t)
	assert.NotContains(t, c.cli(t, adminToken, "repo", "show", "before", "--json").ok(t).stdout, string(original.ID))
	require.Error(t, c.cli(t, adminToken, "repo", "edit", "after", "--name", "before").err)
}

// After a rename the old Git URL keeps working: git follows the redirect of
// the first request to the current name, so a clone, a fetch and a push
// through it reach the renamed repository. A caller who cannot read the
// repository gets not found, and a push to the old name creates nothing.
func TestGitOverAFormerNameReachesTheRenamedRepository(t *testing.T) {
	h := newHarness(t, harnessOpts{env: map[string]string{"ERMITE_SECRETS_KEY": secretsKeyA}})
	wt := h.workTree("main", "a.txt")
	h.mustGit(wt, "push", "-q", h.urlAuth(adminToken, "/proj.git"), "main")
	id := h.id("proj")
	kit := h.name("kit")
	_, err := h.forge.Repos.Update(h.ctx, domain.Root(), h.name("proj"), ports.UpdateRepoParams{NewName: &kit})
	require.NoError(t, err)

	reader := h.token(scopes(domain.ScopeRepoRead), "kit")
	// The redirect is for who may read the repository: a writer reads it too.
	writer := h.token(scopes(domain.ScopeRepoRead, domain.ScopeRepoWrite), "kit")
	dir := t.TempDir()
	out, err := h.git(dir, "clone", "-q", h.urlAuth(reader, "/proj.git"), "c")
	require.NoError(t, err, out)
	assert.FileExists(t, filepath.Join(dir, "c", "a.txt"))
	out, err = h.git(dir, "clone", "-q", h.urlAuth(reader, "/"+h.forge.cfg.Owner+"/proj"), "owner-form")
	require.NoError(t, err, out)
	assert.FileExists(t, filepath.Join(dir, "owner-form", "a.txt"))

	// A push through the old URL lands in the renamed repository.
	clone := filepath.Join(dir, "c")
	require.NoError(t, os.WriteFile(filepath.Join(clone, "b.txt"), []byte("b\n"), 0o644))
	h.mustGit(clone, "add", "b.txt")
	h.mustGit(clone, "commit", "-q", "-m", "b")
	out, err = h.git(clone, "push", "-q", h.urlAuth(writer, "/proj.git"), "main")
	require.NoError(t, err, out)
	head := strings.TrimSpace(h.mustGit(clone, "rev-parse", "HEAD"))
	assert.Equal(t, head, h.bareGit("kit", "rev-parse", "refs/heads/main"))
	assert.Equal(t, id, h.id("kit"))
	// So does one by root, who could create a repository named proj: the
	// first request of a push does not take the former name.
	h.mustGit(clone, "checkout", "-q", "-b", "topic")
	out, err = h.git(clone, "push", "-q", h.urlAuth(adminToken, "/proj.git"), "topic")
	require.NoError(t, err, out)
	assert.Equal(t, head, h.bareGit("kit", "rev-parse", "refs/heads/topic"))
	h.assertNoRepo("proj")

	// A fetch through the old URL brings it.
	other := filepath.Join(dir, "owner-form")
	out, err = h.git(other, "fetch", "-q", h.urlAuth(reader, "/proj.git"), "main")
	require.NoError(t, err, out)
	assert.Equal(t, head, strings.TrimSpace(h.mustGit(other, "rev-parse", "FETCH_HEAD")))

	// Without read access the old name is not found, like a missing one.
	_, err = h.forge.Repos.Create(h.ctx, domain.Root(), ports.CreateRepoParams{Name: h.name("other")})
	require.NoError(t, err)
	stranger := h.token(scopes(domain.ScopeRepoRead, domain.ScopeRepoWrite), "other")
	out, err = h.git(dir, "clone", "-q", h.urlAuth(stranger, "/proj.git"), "nope")
	require.Error(t, err)
	assert.Contains(t, out, "not found")
	assert.NoDirExists(t, filepath.Join(dir, "nope"))
	out, err = h.git(wt, "push", "-q", h.urlAuth(stranger, "/proj.git"), "main")
	require.Error(t, err, out)
	assert.Contains(t, out, "not found")

	// The pack of a push never follows a redirect: it is not found, and
	// creates nothing.
	assert.Equal(t, 404, h.statusAuth("POST", "/proj.git/git-receive-pack", adminToken))
	h.assertNoRepo("proj")
}

// On the web and on the REST subset of the actions, a former name redirects
// a read to the current name for whoever can read the repository; a stranger
// gets the same not found as for a missing repository. The event stream of a
// former name is not redirected.
func TestWebAndRESTOverAFormerName(t *testing.T) {
	h := newHarness(t, harnessOpts{env: map[string]string{"ERMITE_SECRETS_KEY": secretsKeyA}})
	h.publicRepo("pub", "README.md")
	_, err := h.forge.Repos.Create(h.ctx, domain.Root(), ports.CreateRepoParams{Name: h.name("priv")})
	require.NoError(t, err)
	for from, to := range map[string]string{"pub": "kit", "priv": "vault"} {
		n := h.name(to)
		_, err := h.forge.Repos.Update(h.ctx, domain.Root(), h.name(from), ports.UpdateRepoParams{NewName: &n})
		require.NoError(t, err)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(method, path, secret string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, h.url(path), nil)
		require.NoError(t, err)
		if secret != "" {
			req.SetBasicAuth("x", secret)
		}
		resp, err := client.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp
	}
	owner := h.forge.cfg.Owner

	resp := get(http.MethodGet, "/pub/commits/main?page=1", "")
	require.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
	assert.Equal(t, "/kit/commits/main?page=1", resp.Header.Get("Location"))
	assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	// A private repository is not found on the web for a visitor.
	assert.Equal(t, http.StatusNotFound, get(http.MethodGet, "/priv", "").StatusCode)

	api := "/-/github/api/repos/" + owner
	resp = get(http.MethodGet, api+"/pub/tarball/main", "")
	require.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
	assert.Equal(t, api+"/kit/tarball/main", resp.Header.Get("Location"))
	resp = get(http.MethodGet, api+"/priv", adminToken)
	require.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
	assert.Equal(t, api+"/vault", resp.Header.Get("Location"))
	stranger := h.token(scopes(domain.ScopeRepoRead), "kit")
	assert.Equal(t, http.StatusNotFound, get(http.MethodGet, api+"/priv", stranger).StatusCode)

	// The followed redirect serves the archive of the renamed repository.
	resp, err = http.Get(h.url(api + "/pub/tarball/main"))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/x-gzip", resp.Header.Get("Content-Type"))

	assert.Equal(t, http.StatusNotFound, get(http.MethodGet, "/-/events?topic=repo:pub", "").StatusCode)
}
