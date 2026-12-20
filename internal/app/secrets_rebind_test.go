// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/adapters/secretbox"
	"bnema.dev/ermite/internal/config"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

func TestForgeRebindsCISecretsBeforeServing(t *testing.T) {
	logs := new(syncBuffer)
	ctx := zerowrap.WithCtx(t.Context(), zerowrap.New(zerowrap.Config{Level: "warn", Format: "json", Output: logs}))
	cfg, box := rebindForgeConfig(t)
	store, err := kvstore.Open(ctx, filepath.Join(cfg.DataDir, "kv"))
	require.NoError(t, err)
	repo := seedRebindRepo(t, store)
	st := store.Settings()
	require.NoError(t, st.BindSecretsKey(ctx, box.KeyCheck()))
	env := domain.EnvironmentScope(repo.Name, "Prod EU")
	repoScope := domain.RepoScope(repo.Name)
	inst := domain.InstanceScope()
	at := time.Date(2026, 8, 24, 12, 0, 0, 12345, time.UTC)
	_, err = st.CreateEnvironment(ctx, repo.Name, repo.ID, env.Env, at)
	require.NoError(t, err)

	for _, tc := range []struct {
		scope       domain.SettingsScope
		name, value string
		aad         []byte
	}{
		{repoScope, "REPO", "repo-value", domain.SecretAAD(repoScope, "REPO")},
		{env, "ENV", "env-value", domain.SecretAAD(env, "ENV")},
		{inst, "INSTANCE", "instance-value", domain.SecretAAD(inst, "INSTANCE")},
		{repoScope, "ALREADY", "already-value", domain.SecretAADByID(repoScope.Kind, repo.ID, "", "ALREADY")},
		{env, "CORRUPT", "never-log-this-value", []byte("wrong aad")},
	} {
		id := repo.ID
		if tc.scope == inst {
			id = ""
		}
		_, err := st.PutSecret(ctx, tc.scope, id, tc.name, box.Seal([]byte(tc.value), tc.aad), at)
		require.NoError(t, err)
	}
	already, err := st.GetSealedSecret(ctx, repoScope, "ALREADY")
	require.NoError(t, err)
	corrupt, err := st.GetSealedSecret(ctx, env, "CORRUPT")
	require.NoError(t, err)
	require.NoError(t, store.Close(ctx))

	f, err := newForge(ctx, cfg, options{hookExe: "/bin/false", oidcKey: oidcTestKeys(t)})
	require.NoError(t, err)
	t.Cleanup(func() { f.Close(context.WithoutCancel(ctx)) })
	assertBound(t, ctx, f.store.Settings(), true)
	assert.Contains(t, logs.String(), `"scope":"e/proj/prod%20eu"`)
	assert.Contains(t, logs.String(), `"name":"CORRUPT"`)
	assert.Contains(t, logs.String(), "skipping re-bind")
	assert.NotContains(t, logs.String(), "never-log-this-value")

	st = f.store.Settings()
	for _, tc := range []struct {
		scope            domain.SettingsScope
		name, value, key string
	}{
		{repoScope, "REPO", "repo-value", "r/@" + string(repo.ID)},
		{env, "ENV", "env-value", "e/@" + string(repo.ID) + "/prod%20eu"},
		{inst, "INSTANCE", "instance-value", "i"},
	} {
		got, err := st.GetSealedSecret(ctx, tc.scope, tc.name)
		require.NoError(t, err)
		assert.Equal(t, at, got.UpdatedAt)
		plain, err := box.Open(got.Sealed, []byte("ermite-secret\x00"+tc.key+"\x00"+tc.name))
		require.NoError(t, err)
		assert.Equal(t, tc.value, string(plain))
	}
	gotAlready, err := st.GetSealedSecret(ctx, repoScope, "ALREADY")
	require.NoError(t, err)
	assert.Equal(t, already, gotAlready)
	gotCorrupt, err := st.GetSealedSecret(ctx, env, "CORRUPT")
	require.NoError(t, err)
	assert.Equal(t, corrupt, gotCorrupt)
	job, err := f.Settings.Resolve(ctx, ports.JobSettingsRequest{Repo: repo.Name, Environment: "PROD EU", WantSecrets: true, AllSecrets: true})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"REPO": "repo-value", "ENV": "env-value", "INSTANCE": "instance-value", "ALREADY": "already-value"}, job.Secrets)
}

func TestForgeUpgradesSchema16AndRebindsCISecrets(t *testing.T) {
	ctx := t.Context()
	cfg, box := rebindForgeConfig(t)
	dir := filepath.Join(cfg.DataDir, "kv")
	const repoID = "0123456789abcdef0123456789abcdef"
	seedSchema16Secrets(t, dir, repoID, box)

	f, err := newForge(ctx, cfg, options{hookExe: "/bin/false", oidcKey: oidcTestKeys(t)})
	require.NoError(t, err)
	t.Cleanup(func() {
		if f != nil {
			f.Close(context.WithoutCancel(ctx))
		}
	})
	name, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	job, err := f.Settings.Resolve(ctx, ports.JobSettingsRequest{
		Repo: name, Environment: "Prod EU", WantSecrets: true, SecretNames: []string{"REPO", "ENV"},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"REPO": "repo-value", "ENV": "env-value"}, job.Secrets)
	assertBound(t, ctx, f.store.Settings(), true)
	f.Close(ctx)
	f = nil

	// Read the persisted keys directly, without running a migration on open.
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close(context.WithoutCancel(ctx)) })
	item, ok := db.Get(ctx, []byte("meta/schema"))
	require.True(t, ok)
	var schema storagepb.SchemaVersion
	require.NoError(t, proto.Unmarshal(item.Value, &schema))
	assert.EqualValues(t, kvstore.SchemaVersion, schema.GetVersion())
	snap := db.Snapshot(ctx)
	for _, keys := range [][2]string{
		{"secret/r/proj/REPO", "secret/r/@" + repoID + "/REPO"},
		{"secret/e/proj/prod%20eu/ENV", "secret/e/@" + repoID + "/prod%20eu/ENV"},
		{"env/proj/prod%20eu", "env/@" + repoID + "/prod%20eu"},
	} {
		_, old := snap.Get(ctx, []byte(keys[0]))
		_, moved := snap.Get(ctx, []byte(keys[1]))
		assert.False(t, old, "left behind: %s", keys[0])
		assert.True(t, moved, "missing: %s", keys[1])
	}
}

// Schema 16 already stores the repository ID in metadata, but the settings
// keys and sealed secret AAD still name the repository.
func seedSchema16Secrets(t *testing.T, dir, repoID string, box *secretbox.Box) {
	t.Helper()
	ctx := t.Context()
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close(context.WithoutCancel(ctx))) }()
	at := timestamppb.New(time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC))
	var b kv.Batch
	b.Put([]byte("secretskey"), box.KeyCheck())
	for key, record := range map[string]proto.Message{
		"meta/schema":        &storagepb.SchemaVersion{Version: 16},
		"repo/proj":          &storagepb.Repo{Name: "proj", Id: repoID, Visibility: storagepb.Visibility_VISIBILITY_PRIVATE, CreatedAt: at},
		"env/proj/prod%20eu": &storagepb.EnvironmentRecord{Repo: "proj", Name: "Prod EU", CreatedAt: at},
		"secret/r/proj/REPO": &storagepb.SecretRecord{
			Sealed: box.Seal([]byte("repo-value"), []byte("ermite-secret\x00r/proj\x00REPO")), UpdatedAt: at,
		},
		"secret/e/proj/prod%20eu/ENV": &storagepb.SecretRecord{
			Sealed: box.Seal([]byte("env-value"), []byte("ermite-secret\x00e/proj/prod%20eu\x00ENV")), UpdatedAt: at,
		},
	} {
		value, err := proto.Marshal(record)
		require.NoError(t, err)
		b.Put([]byte(key), value)
	}
	_, err = db.Apply(ctx, &b)
	require.NoError(t, err)
}

func rebindForgeConfig(t *testing.T) (config.Config, *secretbox.Box) {
	t.Helper()
	// Use a short directory for the Unix hook socket.
	data, err := os.MkdirTemp("", "ermite")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(data) })
	env := map[string]string{
		config.EnvGit: requireGit(t), config.EnvDataDir: data, config.EnvAdminToken: adminToken,
		config.EnvPublicURL: "http://example.test", config.EnvSecretsKey: secretsKeyA,
	}
	cfg, err := config.Load(func(k string) string { return env[k] })
	require.NoError(t, err)
	require.NoError(t, prepareDataDir(data))
	box, err := secretbox.New(cfg.SecretsKey)
	require.NoError(t, err)
	return cfg, box
}

func seedRebindRepo(t *testing.T, store *kvstore.Store) domain.Repo {
	t.Helper()
	name, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	repo := domain.Repo{ID: domain.NewRepoID(), Name: name, Visibility: domain.VisibilityPrivate, CreatedAt: time.Now().UTC()}
	require.NoError(t, store.Create(t.Context(), repo))
	return repo
}

func assertBound(t *testing.T, ctx context.Context, store ports.SecretsRebindStore, want bool) {
	t.Helper()
	got, err := store.SecretsBoundToID(ctx)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestRebindSecretsResumesAfterAnInterruptedWrite(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	repo := seedRebindRepo(t, store)
	scope := domain.RepoScope(repo.Name)
	st := store.Settings()
	box, err := secretbox.New(bytes.Repeat([]byte{7}, secretbox.KeyLen))
	require.NoError(t, err)
	for _, name := range []string{"A", "B"} {
		_, err := st.PutSecret(ctx, scope, repo.ID, name, box.Seal([]byte(name), domain.SecretAAD(scope, name)), time.Now().UTC())
		require.NoError(t, err)
	}

	broken := mocks.NewSecretsRebindStore(t)
	broken.EXPECT().SecretsBoundToID(mock.Anything).RunAndReturn(st.SecretsBoundToID).Once()
	broken.EXPECT().RepoSecretsForRebind(mock.Anything).RunAndReturn(st.RepoSecretsForRebind).Once()
	failedWrite := errors.New("interrupted")
	rewrites := 0
	broken.EXPECT().ReplaceSecretCiphertext(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, record ports.SecretRebindRecord, sealed []byte) error {
			assertBound(t, ctx, st, false)
			rewrites++
			if rewrites == 2 {
				return failedWrite
			}
			return st.ReplaceSecretCiphertext(ctx, record, sealed)
		}).Twice() // no marker call is allowed after interruption
	require.ErrorIs(t, rebindSecrets(ctx, broken, box), failedWrite)
	assertBound(t, ctx, st, false)
	afterFirst, err := st.GetSealedSecret(ctx, scope, "A")
	require.NoError(t, err)
	require.NoError(t, store.Close(ctx))

	store, err = kvstore.Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.WithoutCancel(ctx)) })
	st = store.Settings()
	assertBound(t, ctx, st, false)
	resumed := mocks.NewSecretsRebindStore(t)
	readMarker := resumed.EXPECT().SecretsBoundToID(mock.Anything).RunAndReturn(st.SecretsBoundToID).Once()
	scan := resumed.EXPECT().RepoSecretsForRebind(mock.Anything).RunAndReturn(st.RepoSecretsForRebind).Once()
	write := resumed.EXPECT().ReplaceSecretCiphertext(mock.Anything, mock.MatchedBy(func(record ports.SecretRebindRecord) bool {
		return record.Name == "B"
	}), mock.Anything).RunAndReturn(st.ReplaceSecretCiphertext).Once()
	mark := resumed.EXPECT().MarkSecretsBoundToID(mock.Anything).RunAndReturn(st.MarkSecretsBoundToID).Once()
	mock.InOrder(readMarker, scan, write, mark)
	require.NoError(t, rebindSecrets(ctx, resumed, box))
	assertBound(t, ctx, st, true)
	done := mocks.NewSecretsRebindStore(t)
	done.EXPECT().SecretsBoundToID(mock.Anything).RunAndReturn(st.SecretsBoundToID).Once()
	require.NoError(t, rebindSecrets(ctx, done, box), "no scan after completion")
	for _, name := range []string{"A", "B"} {
		got, err := st.GetSealedSecret(ctx, scope, name)
		require.NoError(t, err)
		plain, err := box.Open(got.Sealed, domain.SecretAADByID(scope.Kind, repo.ID, "", name))
		require.NoError(t, err)
		assert.Equal(t, name, string(plain))
		if name == "A" {
			assert.Equal(t, afterFirst, got, "the already rebound secret is not rewritten")
		}
	}
}

func TestRebindSecretsWithoutAKey(t *testing.T) {
	for _, tc := range []struct {
		name       string
		kind       domain.SettingsScopeKind
		wantMarker bool
	}{
		{"empty", 0, true},
		{"instance only", domain.ScopeKindInstance, true},
		{"repository", domain.ScopeKindRepo, false},
		{"environment", domain.ScopeKindEnvironment, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := new(bytes.Buffer)
			ctx := zerowrap.WithCtx(t.Context(), zerowrap.New(zerowrap.Config{Level: "warn", Format: "json", Output: logs}))
			store, err := kvstore.Open(ctx, t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close(context.WithoutCancel(ctx)) })
			st := store.Settings()
			if tc.kind != 0 {
				repo := seedRebindRepo(t, store)
				scope, id := domain.RepoScope(repo.Name), repo.ID
				if tc.kind == domain.ScopeKindInstance {
					scope, id = domain.InstanceScope(), ""
				}
				if tc.kind == domain.ScopeKindEnvironment {
					scope = domain.EnvironmentScope(repo.Name, "Prod EU")
					_, err := st.CreateEnvironment(ctx, repo.Name, repo.ID, scope.Env, time.Now())
					require.NoError(t, err)
				}
				_, err := st.PutSecret(ctx, scope, id, "TOKEN", []byte("ciphertext"), time.Now())
				require.NoError(t, err)
			}
			assertBound(t, ctx, st, false)
			require.NoError(t, rebindSecrets(ctx, st, nil))
			assertBound(t, ctx, st, tc.wantMarker)
			if tc.wantMarker {
				assert.Empty(t, logs.String())
			} else {
				assert.Equal(t, 1, strings.Count(logs.String(), "cannot be re-bound until ERMITE_SECRETS_KEY is configured"))
			}
		})
	}
}

func TestRebindSecretsSkipsFencedRepository(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.WithoutCancel(ctx)) })
	fenced := seedRebindRepo(t, store)
	live := fenced
	live.Name, err = domain.ParseRepoName("live")
	require.NoError(t, err)
	live.ID = domain.NewRepoID()
	require.NoError(t, store.Create(ctx, live))
	box, err := secretbox.New(bytes.Repeat([]byte{7}, secretbox.KeyLen))
	require.NoError(t, err)
	st := store.Settings()
	legacy := map[domain.RepoID][]byte{}
	for _, repo := range []domain.Repo{fenced, live} {
		scope := domain.RepoScope(repo.Name)
		legacy[repo.ID] = box.Seal([]byte(repo.Name.String()), domain.SecretAAD(scope, "TOKEN"))
		_, err := st.PutSecret(ctx, scope, repo.ID, "TOKEN", legacy[repo.ID], repo.CreatedAt)
		require.NoError(t, err)
	}
	require.NoError(t, store.Close(ctx))

	// A crashed deletion leaves the fence in the KV store.
	require.NoError(t, writeRepoDeletionFence(ctx, dir, fenced.ID))
	store, err = kvstore.Open(ctx, dir)
	require.NoError(t, err)
	st = store.Settings()
	require.NoError(t, rebindSecrets(ctx, st, box))
	assertBound(t, ctx, st, true)
	unchanged, err := st.GetSealedSecret(ctx, domain.RepoScope(fenced.Name), "TOKEN")
	require.NoError(t, err)
	assert.Equal(t, legacy[fenced.ID], unchanged.Sealed)
	got, err := st.GetSealedSecret(ctx, domain.RepoScope(live.Name), "TOKEN")
	require.NoError(t, err)
	plain, err := box.Open(got.Sealed, domain.SecretAADByID(domain.ScopeKindRepo, live.ID, "", "TOKEN"))
	require.NoError(t, err)
	assert.Equal(t, "live", string(plain))
}

func writeRepoDeletionFence(ctx context.Context, dir string, id domain.RepoID) error {
	db, err := kv.Open(ctx, dir, kv.Options{})
	if err != nil {
		return err
	}
	var b kv.Batch
	b.Put([]byte("repodel/@"+string(id)), nil)
	_, err = db.Apply(ctx, &b)
	return errors.Join(err, db.Close(context.WithoutCancel(ctx)))
}

func TestRebindSecretsResumesAfterMarkerWriteFails(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.WithoutCancel(ctx)) })
	repo := seedRebindRepo(t, store)
	scope := domain.RepoScope(repo.Name)
	box, err := secretbox.New(bytes.Repeat([]byte{7}, secretbox.KeyLen))
	require.NoError(t, err)
	st := store.Settings()
	_, err = st.PutSecret(ctx, scope, repo.ID, "TOKEN", box.Seal([]byte("value"), domain.SecretAAD(scope, "TOKEN")), repo.CreatedAt)
	require.NoError(t, err)

	broken := mocks.NewSecretsRebindStore(t)
	read := broken.EXPECT().SecretsBoundToID(mock.Anything).RunAndReturn(st.SecretsBoundToID).Once()
	scan := broken.EXPECT().RepoSecretsForRebind(mock.Anything).RunAndReturn(st.RepoSecretsForRebind).Once()
	write := broken.EXPECT().ReplaceSecretCiphertext(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(st.ReplaceSecretCiphertext).Once()
	markerErr := errors.New("marker write failed")
	mark := broken.EXPECT().MarkSecretsBoundToID(mock.Anything).Return(markerErr).Once()
	mock.InOrder(read, scan, write, mark)
	require.ErrorIs(t, rebindSecrets(ctx, broken, box), markerErr)
	assertBound(t, ctx, st, false)
	rebound, err := st.GetSealedSecret(ctx, scope, "TOKEN")
	require.NoError(t, err)
	plain, err := box.Open(rebound.Sealed, domain.SecretAADByID(scope.Kind, repo.ID, "", "TOKEN"))
	require.NoError(t, err)
	assert.Equal(t, "value", string(plain))
	require.NoError(t, store.Close(ctx))

	store, err = kvstore.Open(ctx, dir)
	require.NoError(t, err)
	st = store.Settings()
	assertBound(t, ctx, st, false)
	require.NoError(t, rebindSecrets(ctx, st, box))
	assertBound(t, ctx, st, true)
	got, err := st.GetSealedSecret(ctx, scope, "TOKEN")
	require.NoError(t, err)
	assert.Equal(t, rebound, got, "the next boot only writes the marker")
}
