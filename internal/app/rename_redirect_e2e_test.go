// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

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
