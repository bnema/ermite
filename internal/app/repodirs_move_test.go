// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/adapters/gitcli"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
)

// A data directory of the previous build, its repository in repos/<name>.git
// and its store at schema 18: the first start moves the directory to its ID
// and serves it; the second start has nothing to move.
func TestStartMovesNamedRepoDirs(t *testing.T) {
	gitBin := requireGit(t)
	ctx := t.Context()
	data, err := os.MkdirTemp("", "ermite")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(data) })
	require.NoError(t, prepareDataDir(data))

	// The metadata, then the schema of the previous build.
	store, err := kvstore.Open(ctx, filepath.Join(data, "kv"))
	require.NoError(t, err)
	name, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	id := domain.NewRepoID()
	require.NoError(t, store.Create(ctx, domain.Repo{ID: id, Name: name, Visibility: domain.VisibilityPrivate, CreatedAt: time.Now().UTC()}))
	require.NoError(t, store.Close(ctx))
	setRawSchema(t, filepath.Join(data, "kv"), 18)

	// Its Git directory under the name, with one commit.
	home := t.TempDir()
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(gitBin, args...)
		cmd.Dir, cmd.Env = dir, clientEnv(home)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %s\n%s", strings.Join(args, " "), out)
	}
	old := filepath.Join(data, "repos", "proj.git")
	runGit(data, "init", "-q", "--bare", "--initial-branch=main", old)
	wt := t.TempDir()
	runGit(wt, "init", "-q", "--initial-branch=main")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "README.md"), []byte("moved\n"), 0o644))
	runGit(wt, "add", "README.md")
	runGit(wt, "commit", "-q", "-m", "first")
	runGit(wt, "push", "-q", old, "main")
	newDir, err := gitcli.RepoDir(data, id)
	require.NoError(t, err)

	cloneServes := func(h *harness) {
		t.Helper()
		dir := t.TempDir()
		h.mustGit(dir, "clone", "-q", h.urlAuth(adminToken, "/proj.git"), "c")
		got, err := os.ReadFile(filepath.Join(dir, "c", "README.md"))
		require.NoError(t, err)
		assert.Equal(t, "moved\n", string(got))
	}

	t.Run("first start moves the directory", func(t *testing.T) {
		h := newHarness(t, harnessOpts{data: data, hookExe: "/bin/false"})
		assert.NoDirExists(t, old)
		assert.DirExists(t, newDir)
		pending, err := h.forge.store.RepoDirsPending(h.ctx)
		require.NoError(t, err)
		assert.False(t, pending)
		assert.Regexp(t, `"level":"info","repo":"proj","repo_id":"`+string(id)+`",[^\n]*"message":"repository directory moved to its ID"`, h.logs.String())
		assert.Regexp(t, `"moved":1,"repos":1,[^\n]*"message":"repository directories named by ID"`, h.logs.String())
		cloneServes(h)
	})

	t.Run("second start moves nothing", func(t *testing.T) {
		h := newHarness(t, harnessOpts{data: data, hookExe: "/bin/false"})
		assert.NotContains(t, h.logs.String(), "repository directory moved to its ID")
		assert.NotContains(t, h.logs.String(), "repository directories named by ID")
		assert.DirExists(t, newDir)
		cloneServes(h)
	})
	assert.Equal(t, uint32(kvstore.SchemaVersion), rawSchema(t, filepath.Join(data, "kv")))
}

// setRawSchema writes the schema key of the closed store in dir.
func setRawSchema(t *testing.T, dir string, version uint32) {
	t.Helper()
	ctx := t.Context()
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close(context.WithoutCancel(ctx))) }()
	val, err := proto.Marshal(&storagepb.SchemaVersion{Version: version})
	require.NoError(t, err)
	var b kv.Batch
	b.Put([]byte("meta/schema"), val)
	_, err = db.Apply(ctx, &b)
	require.NoError(t, err)
}

// rawSchema reads the schema key of the closed store in dir.
func rawSchema(t *testing.T, dir string) uint32 {
	t.Helper()
	ctx := t.Context()
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close(context.WithoutCancel(ctx))) }()
	item, ok := db.Get(ctx, []byte("meta/schema"))
	require.True(t, ok)
	var sv storagepb.SchemaVersion
	require.NoError(t, proto.Unmarshal(item.Value, &sv))
	return sv.GetVersion()
}

// A repository with both repos/<name>.git and repos/@<id>.git stops the
// start with both paths, before anything serves; the store stays at schema
// 19, the move pending.
func TestStartStopsWhenBothRepoDirsExist(t *testing.T) {
	ctx := t.Context()
	cfg, _ := rebindForgeConfig(t)
	store, err := kvstore.Open(ctx, filepath.Join(cfg.DataDir, "kv"))
	require.NoError(t, err)
	repo := seedRebindRepo(t, store)
	require.NoError(t, store.Close(ctx))
	setRawSchema(t, filepath.Join(cfg.DataDir, "kv"), 18)
	old := filepath.Join(cfg.DataDir, "repos", repo.Name.String()+".git")
	byID, err := gitcli.RepoDir(cfg.DataDir, repo.ID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(old, 0o700))
	require.NoError(t, os.MkdirAll(byID, 0o700))

	f, err := newForge(ctx, cfg, options{hookExe: "/bin/false", oidcKey: oidcTestKeys(t)})
	if f != nil {
		f.Close(context.WithoutCancel(ctx))
	}
	require.Error(t, err)
	assert.ErrorContains(t, err, old)
	assert.ErrorContains(t, err, byID)
	assert.NoFileExists(t, filepath.Join(cfg.DataDir, "run", "hook.sock"), "the hook server never listened")
	assert.Equal(t, uint32(19), rawSchema(t, filepath.Join(cfg.DataDir, "kv")))
	assert.DirExists(t, old)
	assert.DirExists(t, byID)
}
