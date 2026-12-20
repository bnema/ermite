// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/eventbus"
	"bnema.dev/ermite/internal/adapters/gitcli"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

type fixedClock struct{}

func (fixedClock) Now() time.Time { return now }

// Concurrent Create of one name over the real adapters: one wins, the others
// get ErrAlreadyExists and leave nothing behind.
func TestCreateConcurrentSameNameRealAdapters(t *testing.T) {
	ctx := context.Background()
	store, git, data := realAdapters(t)

	repos := usecase.NewRepos(store, git, eventbus.New(), fixedClock{})
	n := name(t, "tools")

	const workers = 8
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: n})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	ok, exists := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, domain.ErrAlreadyExists):
			exists++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	assert.Equal(t, 1, ok)
	assert.Equal(t, workers-1, exists)

	entries, err := os.ReadDir(filepath.Join(data, "repos"))
	require.NoError(t, err)
	var dirs []string
	for _, e := range entries {
		if e.Name() != ".staging" {
			dirs = append(dirs, e.Name())
		}
	}
	all, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, []string{all[0].ID.Scope() + ".git"}, dirs, "the directory of the winner's ID")

	staging, err := os.ReadDir(filepath.Join(data, "repos", ".staging"))
	require.NoError(t, err)
	assert.Empty(t, staging)
}

// A Delete whose metadata delete fails after the directory went to the
// trash converges on the next Delete over the real adapters: the directory
// stays in the trash, the metadata goes and RepoDeleted is published once.
// The CI cleaner, called between Trash and the metadata delete, cancels the
// first Delete: the store then fails before writing anything (not even the
// fence), so this covers a metadata delete that never started; a fenced
// partial delete run again is covered by kvstore's
// TestDeleteFenceStopsAJobUpdateBetweenChunks.
func TestDeleteAfterFailedMetadataDeleteConvergesRealAdapters(t *testing.T) {
	ctx := context.Background()
	store, git, data := realAdapters(t)
	bus := eventbus.New()
	ci := mocks.NewCIRunCleaner(t)
	repos := usecase.NewRepos(store, git, bus, fixedClock{}).WithCIRunCleaner(ci)
	n := name(t, "tools")
	repo, err := repos.Create(ctx, domain.Root(), ports.CreateRepoParams{Name: n})
	require.NoError(t, err)

	subCtx, stop := context.WithCancel(ctx)
	defer stop()
	events := bus.Subscribe(subCtx)

	first, cancel := context.WithCancel(ctx)
	ci.EXPECT().RunIDs(mock.Anything, repo.ID).RunAndReturn(func(context.Context, domain.RepoID) ([]int64, error) {
		cancel()
		return nil, nil
	}).Once()
	err = repos.Delete(first, domain.Root(), n)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "delete metadata of", "the metadata delete fails, not the trash")
	assert.NoDirExists(t, filepath.Join(data, "repos", repo.ID.Scope()+".git"), "trashed before the metadata delete")
	_, err = store.GetByID(ctx, repo.ID)
	require.NoError(t, err, "the metadata is still there")

	ci.EXPECT().RunIDs(mock.Anything, repo.ID).Return(nil, nil).Once()
	ci.EXPECT().ForgetRepo(repo.ID).Return().Once()
	require.NoError(t, repos.Delete(ctx, domain.Root(), n))
	_, err = store.GetByID(ctx, repo.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, err = store.Get(ctx, n)
	require.ErrorIs(t, err, domain.ErrNotFound)
	trashed, err := filepath.Glob(filepath.Join(data, "trash", repo.ID.Scope()+"-*.git"))
	require.NoError(t, err)
	assert.Len(t, trashed, 1, "the directory is in the trash")
	assert.NoDirExists(t, filepath.Join(data, "repos", repo.ID.Scope()+".git"))

	stop()
	deleted := 0
	for ev := range events {
		if d, ok := ev.(domain.RepoDeleted); ok {
			assert.Equal(t, repo.ID, d.RepoID)
			deleted++
		}
	}
	assert.Equal(t, 1, deleted, "RepoDeleted is published once")
}

// realAdapters opens a kvstore and a gitcli over a new data directory.
func realAdapters(t *testing.T) (*kvstore.Store, *gitcli.Git, string) {
	t.Helper()
	ctx := context.Background()
	bin, err := exec.LookPath("git")
	if err != nil {
		unusable(t, "git not found")
	}
	data := t.TempDir()
	for _, d := range []string{"repos/.staging", "trash", "run/git-home", "kv"} {
		require.NoError(t, os.MkdirAll(filepath.Join(data, d), 0o700))
	}
	store, err := kvstore.Open(ctx, filepath.Join(data, "kv"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })
	git := gitcli.New(gitcli.Config{Bin: bin, DataDir: data, Path: os.Getenv("PATH")})
	if _, err := git.CheckVersion(ctx); err != nil {
		unusable(t, "git is not usable by ermite: %v", err)
	}
	return store, git, data
}

// unusable skips the test, or fails it in CI so that CI cannot pass vacuously.
func unusable(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("CI") != "" {
		t.Fatalf(format, args...)
	}
	t.Skipf(format, args...)
}
