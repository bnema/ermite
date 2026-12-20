// SPDX-License-Identifier: AGPL-3.0-or-later

package gitcli_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// namedDir makes repos/<name>.git, the directory of a repository before they
// were named by ID, with a marker file.
func namedDir(t *testing.T, data, name string) string {
	t.Helper()
	dir := filepath.Join(data, "repos", name+".git")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
	return dir
}

func TestMoveNamedDir(t *testing.T) {
	ctx := context.Background()
	repoName := func(s string) domain.RepoName {
		n, err := domain.ParseRepoName(s)
		require.NoError(t, err)
		return n
	}

	t.Run("old only: moved to the ID", func(t *testing.T) {
		g, data := newGit(t)
		old := namedDir(t, data, "proj")
		moved, err := g.MoveNamedDir(ctx, repoName("proj"), idOf("proj"))
		require.NoError(t, err)
		assert.True(t, moved)
		assert.NoDirExists(t, old)
		assert.FileExists(t, filepath.Join(repoPath(t, data, "proj"), "HEAD"))
		dirs, err := g.List(ctx)
		require.NoError(t, err)
		assert.Equal(t, []domain.RepoID{idOf("proj")}, dirs.IDs)
		assert.Empty(t, dirs.Invalid)
	})

	t.Run("new only: nothing to do", func(t *testing.T) {
		g, data := newGit(t)
		require.NoError(t, os.MkdirAll(repoPath(t, data, "proj"), 0o700))
		moved, err := g.MoveNamedDir(ctx, repoName("proj"), idOf("proj"))
		require.NoError(t, err)
		assert.False(t, moved)
		assert.DirExists(t, repoPath(t, data, "proj"))
	})

	t.Run("both: error naming both, nothing moves", func(t *testing.T) {
		g, data := newGit(t)
		old := namedDir(t, data, "proj")
		require.NoError(t, os.MkdirAll(repoPath(t, data, "proj"), 0o700))
		moved, err := g.MoveNamedDir(ctx, repoName("proj"), idOf("proj"))
		require.Error(t, err)
		assert.False(t, moved)
		assert.ErrorContains(t, err, old)
		assert.ErrorContains(t, err, repoPath(t, data, "proj"))
		assert.FileExists(t, filepath.Join(old, "HEAD"))
		assert.NoFileExists(t, filepath.Join(repoPath(t, data, "proj"), "HEAD"))
	})

	t.Run("neither: nothing to do", func(t *testing.T) {
		g, data := newGit(t)
		moved, err := g.MoveNamedDir(ctx, repoName("proj"), idOf("proj"))
		require.NoError(t, err)
		assert.False(t, moved)
		assert.NoDirExists(t, repoPath(t, data, "proj"))
	})

	t.Run("old entry not a directory: an error for the operator", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			kind string
			make func(t *testing.T, old string)
		}{
			{name: "file", kind: "is a file, not a directory", make: func(t *testing.T, old string) {
				require.NoError(t, os.WriteFile(old, []byte("x"), 0o600))
			}},
			{name: "symlink to a repository", kind: "is a symlink, not a directory", make: func(t *testing.T, old string) {
				target := filepath.Join(t.TempDir(), "elsewhere.git")
				require.NoError(t, os.MkdirAll(target, 0o700))
				require.NoError(t, os.Symlink(target, old))
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g, data := newGit(t)
				old := filepath.Join(data, "repos", "proj.git")
				tc.make(t, old)
				moved, err := g.MoveNamedDir(ctx, repoName("proj"), idOf("proj"))
				require.Error(t, err)
				assert.False(t, moved)
				assert.ErrorContains(t, err, old)
				assert.ErrorContains(t, err, old+" "+tc.kind)
				assert.ErrorContains(t, err, "by hand")
				_, err = os.Lstat(old)
				require.NoError(t, err, "left in place")
				_, err = os.Lstat(repoPath(t, data, "proj"))
				require.ErrorIs(t, err, os.ErrNotExist)
			})
		}
	})

	t.Run("invalid ID: nothing moves", func(t *testing.T) {
		g, data := newGit(t)
		old := namedDir(t, data, "proj")
		_, err := g.MoveNamedDir(ctx, repoName("proj"), domain.RepoID("../x"))
		require.ErrorIs(t, err, domain.ErrInvalid)
		assert.DirExists(t, old)
	})

	t.Run("half-moved: a second pass moves the rest, other entries untouched", func(t *testing.T) {
		g, data := newGit(t)
		names := []string{"alpha", "beta", "gamma"}
		for _, n := range names {
			namedDir(t, data, n)
		}
		other := namedDir(t, data, "unknown")                         // no metadata: not asked to move
		trash := filepath.Join(data, "trash", "alpha-1700000000.git") // old trash: untouched
		require.NoError(t, os.MkdirAll(trash, 0o700))

		// The first start moved alpha only, then crashed.
		moved, err := g.MoveNamedDir(ctx, repoName("alpha"), idOf("alpha"))
		require.NoError(t, err)
		require.True(t, moved)

		// The next start runs every repository again.
		var got []string
		for _, n := range names {
			moved, err := g.MoveNamedDir(ctx, repoName(n), idOf(n))
			require.NoError(t, err)
			if moved {
				got = append(got, n)
			}
		}
		assert.Equal(t, []string{"beta", "gamma"}, got)
		for _, n := range names {
			assert.FileExists(t, filepath.Join(repoPath(t, data, n), "HEAD"), n)
			assert.NoDirExists(t, filepath.Join(data, "repos", n+".git"), n)
		}
		assert.DirExists(t, other)
		assert.DirExists(t, trash)
		dirs, err := g.List(ctx)
		require.NoError(t, err)
		assert.ElementsMatch(t, []domain.RepoID{idOf("alpha"), idOf("beta"), idOf("gamma")}, dirs.IDs)
		assert.Equal(t, []string{"unknown.git"}, dirs.Invalid)
	})
}
