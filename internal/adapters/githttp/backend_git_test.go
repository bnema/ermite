// SPDX-License-Identifier: AGPL-3.0-or-later

package githttp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/gitcli"
	"bnema.dev/ermite/internal/adapters/githttp"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
)

// A clone runs the real git-http-backend on the directory the resolver gives
// for the repository ID, which is not named after the repository: the handler
// builds no path from the name.
func TestHandlerClonesTheDirectoryOfTheID(t *testing.T) {
	bin, err := exec.LookPath("git")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("git not found")
		}
		t.Skip("git not found")
	}
	ctx := context.Background()
	data := t.TempDir()
	for _, d := range []string{"repos/.staging", "trash", "run/git-home", "run/hooks"} {
		require.NoError(t, os.MkdirAll(filepath.Join(data, d), 0o700))
	}
	const id = domain.RepoID("01JTOOLSID")
	dir := filepath.Join(data, "repos", "not-tools.git")
	git := gitcli.New(gitcli.Config{Bin: bin, DataDir: data, Path: os.Getenv("PATH"),
		RepoDirOf: func(_ context.Context, got domain.RepoID) (string, error) {
			if got == id {
				return dir, nil
			}
			return "", domain.ErrNotFound
		}})
	t.Cleanup(func() { _ = git.Close(context.Background()) })
	staged, err := git.Stage(ctx)
	require.NoError(t, err)
	require.NoError(t, git.Publish(ctx, staged, id))
	require.DirExists(t, dir)

	// A commit in the directory of the ID.
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "HOME="+t.TempDir(),
		"GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@x")
	run := func(wd string, args ...string) string {
		cmd := exec.Command(bin, args...)
		cmd.Dir, cmd.Env = wd, env
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	wt := t.TempDir()
	run(wt, "init", "-q", "--initial-branch=main")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "f"), []byte("x"), 0o644))
	run(wt, "add", "f")
	run(wt, "commit", "-q", "-m", "one")
	run(wt, "push", "-q", dir, "main")
	head := run(wt, "rev-parse", "HEAD")

	repos := mocks.NewRepoLookup(t)
	tools, err := domain.ParseRepoName("tools")
	require.NoError(t, err)
	repos.EXPECT().Get(mock.Anything, mock.Anything, tools).
		Return(domain.Repo{ID: id, Name: tools, Visibility: domain.VisibilityPublic}, nil)
	h := githttp.New(githttp.Config{
		Auth: mocks.NewAuthService(t), Repos: repos, Pushes: mocks.NewPushService(t),
		Backend: git, Hooks: mocks.NewHookTokens(t), Owner: "acme",
	})
	mux := http.NewServeMux()
	for _, p := range githttp.Patterns {
		mux.Handle(p, h)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	clone := filepath.Join(t.TempDir(), "clone")
	run(t.TempDir(), "clone", "-q", srv.URL+"/tools.git", clone)
	assert.Equal(t, head, run(clone, "rev-parse", "HEAD"))
}
