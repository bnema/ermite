// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

func settingsRepoID(t *testing.T, s *kvstore.Store, scope domain.SettingsScope) domain.RepoID {
	t.Helper()
	if scope.Repo.IsZero() {
		return ""
	}
	repo, err := s.Get(context.Background(), scope.Repo)
	if errors.Is(err, domain.ErrNotFound) {
		return ""
	}
	require.NoError(t, err)
	return repo.ID
}

func TestSettingsSecretsPerScopeAreSortedAndIsolated(t *testing.T) {
	ctx := context.Background()
	s, _, repo := ciRepo(t)
	st := s.Settings()
	other := name(t, "other")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: other, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	_, err := st.CreateEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), "Prod", created)
	require.NoError(t, err)

	inst, repoScope, env := domain.InstanceScope(), domain.RepoScope(repo), domain.EnvironmentScope(repo, "prod")
	for _, c := range []struct {
		scope domain.SettingsScope
		name  string
	}{{inst, "B"}, {inst, "A"}, {repoScope, "R"}, {env, "E"}, {domain.RepoScope(other), "O"}} {
		_, err := st.PutSecret(ctx, c.scope, settingsRepoID(t, s, c.scope), c.name, []byte("sealed-"+c.name), created)
		require.NoError(t, err)
	}
	list := func(sc domain.SettingsScope) []string {
		got, id, err := st.ListSealedSecrets(ctx, sc)
		require.NoError(t, err)
		assert.Equal(t, settingsRepoID(t, s, sc), id)
		var out []string
		for _, g := range got {
			assert.Equal(t, settingsRepoID(t, s, sc), g.RepoID)
			out = append(out, g.Name+"="+string(g.Sealed))
		}
		return out
	}
	assert.Equal(t, []string{"A=sealed-A", "B=sealed-B"}, list(inst))
	assert.Equal(t, []string{"R=sealed-R"}, list(repoScope))
	assert.Equal(t, []string{"E=sealed-E"}, list(domain.EnvironmentScope(repo, "PROD")), "an environment is found without regard to case")
	assert.Equal(t, []string{"O=sealed-O"}, list(domain.RepoScope(other)))

	_, err = st.PutSecret(ctx, inst, "", "A", []byte("new"), created.Add(1))
	require.NoError(t, err)
	assert.Equal(t, []string{"A=new", "B=sealed-B"}, list(inst), "replaced")

	require.NoError(t, st.DeleteSecret(ctx, inst, "", "A"))
	assert.ErrorIs(t, st.DeleteSecret(ctx, inst, "", "A"), domain.ErrNotFound)
	assert.Equal(t, []string{"B=sealed-B"}, list(inst))
}

func TestSettingsMissingRepositoryOrEnvironmentIsNotFound(t *testing.T) {
	ctx := context.Background()
	s, _, repo := ciRepo(t)
	st := s.Settings()
	ghost := name(t, "ghost")
	for _, sc := range []domain.SettingsScope{domain.RepoScope(ghost), domain.EnvironmentScope(repo, "nope"), domain.EnvironmentScope(ghost, "x")} {
		_, err := st.PutSecret(ctx, sc, settingsRepoID(t, s, sc), "A", []byte("x"), created)
		assert.ErrorIs(t, err, domain.ErrNotFound, sc.Key())
		_, err = st.PutVariable(ctx, sc, settingsRepoID(t, s, sc), "A", "x", created)
		assert.ErrorIs(t, err, domain.ErrNotFound, sc.Key())
		_, _, err = st.ListSealedSecrets(ctx, sc)
		assert.ErrorIs(t, err, domain.ErrNotFound, sc.Key())
		_, err = st.ListVariables(ctx, sc)
		assert.ErrorIs(t, err, domain.ErrNotFound, sc.Key())
	}
	_, err := st.CreateEnvironment(ctx, ghost, domain.NewRepoID(), "x", created)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = st.ListEnvironments(ctx, st.RepoIDForTest(t, ghost))
	assert.ErrorIs(t, err, domain.ErrNotFound)
	assert.ErrorIs(t, st.DeleteEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), "nope"), domain.ErrNotFound)
	assert.Error(t, func() error { _, err := st.PutSecret(ctx, domain.SettingsScope{}, "", "A", nil, created); return err }(), "an invalid scope")
}

func TestSettingsVariablesRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _, repo := ciRepo(t)
	st := s.Settings()
	sc := domain.RepoScope(repo)
	_, err := st.PutVariable(ctx, sc, settingsRepoID(t, s, sc), "Z", "", created)
	require.NoError(t, err)
	_, err = st.PutVariable(ctx, sc, settingsRepoID(t, s, sc), "A", "multi\nline", created.Add(1))
	require.NoError(t, err)
	got, err := st.GetVariable(ctx, sc, "A")
	require.NoError(t, err)
	assert.Equal(t, domain.Variable{Name: "A", Value: "multi\nline", UpdatedAt: created.Add(1)}, got)
	_, err = st.GetVariable(ctx, sc, "NONE")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	all, err := st.ListVariables(ctx, sc)
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, "A", all[0].Name)
	assert.Equal(t, "", all[1].Value, "an empty value is kept")
	require.NoError(t, st.DeleteVariable(ctx, sc, settingsRepoID(t, s, sc), "A"))
	assert.ErrorIs(t, st.DeleteVariable(ctx, sc, settingsRepoID(t, s, sc), "A"), domain.ErrNotFound)
}

func TestSettingsEnvironmentsAreCaseInsensitiveAndDeleteTheirContent(t *testing.T) {
	ctx := context.Background()
	s, _, repo := ciRepo(t)
	st := s.Settings()
	e, err := st.CreateEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), "Prod", created)
	require.NoError(t, err)
	assert.Equal(t, "Prod", e.Name)
	again, err := st.CreateEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), "PROD", created.Add(1))
	require.NoError(t, err)
	assert.Equal(t, domain.Environment{Repo: repo, Name: "Prod", CreatedAt: created}, again, "the existing one, unchanged")
	_, err = st.CreateEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), "a/b", created)
	require.NoError(t, err)
	_, err = st.CreateEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), "a", created)
	require.NoError(t, err)

	sc := domain.EnvironmentScope(repo, "prod")
	_, err = st.PutSecret(ctx, sc, settingsRepoID(t, s, sc), "S", []byte("x"), created)
	require.NoError(t, err)
	_, err = st.PutVariable(ctx, sc, settingsRepoID(t, s, sc), "V", "v", created)
	require.NoError(t, err)
	_, err = st.PutSecret(ctx, domain.EnvironmentScope(repo, "a"), settingsRepoID(t, s, domain.EnvironmentScope(repo, "a")), "KEEP", []byte("x"), created)
	require.NoError(t, err)
	_, err = st.PutSecret(ctx, domain.EnvironmentScope(repo, "a/b"), settingsRepoID(t, s, domain.EnvironmentScope(repo, "a/b")), "KEEP", []byte("x"), created)
	require.NoError(t, err)

	all, err := st.ListEnvironments(ctx, st.RepoIDForTest(t, repo))
	require.NoError(t, err)
	require.Len(t, all, 3)

	require.NoError(t, st.DeleteEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), "PROD"))
	_, _, err = st.ListSealedSecrets(ctx, sc)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	// A write to the deleted environment cannot leave a stray value.
	_, err = st.PutSecret(ctx, sc, settingsRepoID(t, s, sc), "S", []byte("x"), created)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	// Its neighbours, whose names share a prefix with it, are untouched.
	for _, env := range []string{"a", "a/b"} {
		got, _, err := st.ListSealedSecrets(ctx, domain.EnvironmentScope(repo, env))
		require.NoError(t, err, env)
		assert.Len(t, got, 1, env)
	}
}

func TestSettingsDieWithTheRepository(t *testing.T) {
	ctx := context.Background()
	s, _, repo := ciRepo(t)
	st := s.Settings()
	keep := name(t, "proj2") // its name starts like the deleted one's
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: keep, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	for _, r := range []domain.RepoName{repo, keep} {
		_, err := st.CreateEnvironment(ctx, r, settingsRepoID(t, s, domain.RepoScope(r)), "prod", created)
		require.NoError(t, err)
		for _, sc := range []domain.SettingsScope{domain.RepoScope(r), domain.EnvironmentScope(r, "prod")} {
			_, err = st.PutSecret(ctx, sc, settingsRepoID(t, s, sc), "S", []byte("x"), created)
			require.NoError(t, err)
			_, err = st.PutVariable(ctx, sc, settingsRepoID(t, s, sc), "V", "v", created)
			require.NoError(t, err)
		}
	}
	inst := domain.InstanceScope()
	_, err := st.PutSecret(ctx, inst, "", "S", []byte("x"), created)
	require.NoError(t, err)

	require.NoError(t, s.DeleteNamedForTest(ctx, repo))

	// A repository created again under the name starts clean.
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	envs, err := st.ListEnvironments(ctx, st.RepoIDForTest(t, repo))
	require.NoError(t, err)
	assert.Empty(t, envs)
	secrets, _, err := st.ListSealedSecrets(ctx, domain.RepoScope(repo))
	require.NoError(t, err)
	assert.Empty(t, secrets)
	vars, err := st.ListVariables(ctx, domain.RepoScope(repo))
	require.NoError(t, err)
	assert.Empty(t, vars)
	_, _, err = st.ListSealedSecrets(ctx, domain.EnvironmentScope(repo, "prod"))
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// Other scopes stay.
	secrets, _, err = st.ListSealedSecrets(ctx, domain.EnvironmentScope(keep, "prod"))
	require.NoError(t, err)
	assert.Len(t, secrets, 1)
	secrets, _, err = st.ListSealedSecrets(ctx, inst)
	require.NoError(t, err)
	assert.Len(t, secrets, 1)
}

func TestBindSecretsKeyRefusesAnotherKeyAcrossARestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	require.NoError(t, s.Settings().BindSecretsKey(ctx, []byte("check-one")))
	require.NoError(t, s.Settings().BindSecretsKey(ctx, []byte("check-one")), "the same key again")
	require.NoError(t, s.Close(ctx))

	s, err = kvstore.Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close(ctx) })
	assert.ErrorIs(t, s.Settings().BindSecretsKey(ctx, []byte("check-two")), domain.ErrSecretsKeyMismatch)
	assert.NoError(t, s.Settings().BindSecretsKey(ctx, []byte("check-one")))
}

// A value written into an environment after DeleteEnvironment took its snapshot
// is not missed: the delete conflicts and lists again, so nothing survives to be
// resurrected when the environment is created again.
func TestDeleteEnvironmentSeesAConcurrentInsertion(t *testing.T) {
	ctx := context.Background()
	s, _, repo := ciRepo(t)
	st := s.Settings()
	sc := domain.EnvironmentScope(repo, "prod")
	_, err := st.CreateEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), "prod", created)
	require.NoError(t, err)
	_, err = st.PutSecret(ctx, sc, settingsRepoID(t, s, sc), "OLD", []byte("x"), created)
	require.NoError(t, err)

	calls := 0
	restore := kvstore.SetAfterSettingsSnapshot(func() {
		calls++
		if calls == 1 { // once, in the window after the first snapshot
			_, perr := st.PutSecret(ctx, sc, settingsRepoID(t, s, sc), "LATE", []byte("x"), created)
			require.NoError(t, perr)
			_, perr = st.PutVariable(ctx, sc, settingsRepoID(t, s, sc), "LATE_VAR", "v", created)
			require.NoError(t, perr)
		}
	})
	defer restore()
	require.NoError(t, st.DeleteEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), "prod"))
	assert.GreaterOrEqual(t, calls, 2, "the first attempt conflicted and listed again")
	restore()

	_, err = st.CreateEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), "prod", created)
	require.NoError(t, err)
	secrets, _, err := st.ListSealedSecrets(ctx, sc)
	require.NoError(t, err)
	assert.Empty(t, secrets, "nothing resurrected")
	vars, err := st.ListVariables(ctx, sc)
	require.NoError(t, err)
	assert.Empty(t, vars)
}

func TestGetSealedSecretIsAPointRead(t *testing.T) {
	ctx := context.Background()
	s, _, repo := ciRepo(t)
	st := s.Settings()
	sc := domain.RepoScope(repo)
	_, err := st.PutSecret(ctx, sc, settingsRepoID(t, s, sc), "A", []byte("sealed-a"), created)
	require.NoError(t, err)
	got, err := st.GetSealedSecret(ctx, sc, "A")
	require.NoError(t, err)
	assert.Equal(t, settingsRepoID(t, s, sc), got.RepoID)
	assert.Equal(t, "A", got.Name)
	assert.Equal(t, []byte("sealed-a"), got.Sealed)
	_, err = st.GetSealedSecret(ctx, sc, "B")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = st.GetSealedSecret(ctx, domain.RepoScope(name(t, "ghost")), "A")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = st.GetSealedSecret(ctx, domain.EnvironmentScope(repo, "nope"), "A")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestPutSecretRejectsTheIDOfAReplacedRepository(t *testing.T) {
	ctx := context.Background()
	s, _, repo := ciRepo(t)
	st := s.Settings()
	repoScope := domain.RepoScope(repo)
	oldID := settingsRepoID(t, s, repoScope)
	require.NoError(t, s.DeleteNamedForTest(ctx, repo))
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	_, err := st.CreateEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), "Prod EU", created)
	require.NoError(t, err)
	for _, scope := range []domain.SettingsScope{repoScope, domain.EnvironmentScope(repo, "Prod EU")} {
		_, err := st.PutSecret(ctx, scope, oldID, "TOKEN", []byte("old repository"), created)
		assert.ErrorIs(t, err, domain.ErrNotFound)
		_, err = st.PutSecret(ctx, scope, "", "TOKEN", []byte("missing ID"), created)
		assert.ErrorIs(t, err, domain.ErrNotFound)
		got, _, err := st.ListSealedSecrets(ctx, scope)
		require.NoError(t, err)
		assert.Empty(t, got)
	}
}

func TestDeleteEnvironmentRetryRejectsAReplacementRepository(t *testing.T) {
	ctx := t.Context()
	s, _, repo := ciRepo(t)
	st := s.Settings()
	const env = "prod"
	scope := domain.EnvironmentScope(repo, env)
	oldID := settingsRepoID(t, s, scope)
	_, err := st.CreateEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), env, created)
	require.NoError(t, err)
	newID := domain.NewRepoID()
	calls := 0
	restore := kvstore.SetAfterSettingsSnapshot(func() {
		calls++
		if calls != 1 {
			return
		}
		require.NoError(t, s.DeleteNamedForTest(ctx, repo))
		require.NoError(t, s.Create(ctx, domain.Repo{ID: newID, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
		_, err := st.CreateEnvironment(ctx, repo, settingsRepoID(t, s, domain.RepoScope(repo)), env, created)
		require.NoError(t, err)
		_, err = st.PutSecret(ctx, scope, newID, "TOKEN", []byte("replacement"), created)
		require.NoError(t, err)
	})
	t.Cleanup(restore)
	require.ErrorIs(t, st.DeleteEnvironment(ctx, repo, oldID, env), domain.ErrNotFound)
	assert.Equal(t, 1, calls, "the retry refuses before staging a deletion")
	got, err := st.GetSealedSecret(ctx, scope, "TOKEN")
	require.NoError(t, err)
	assert.Equal(t, []byte("replacement"), got.Sealed)
}

func TestDispatchReadsCheckRepositoryBeforeTheSetting(t *testing.T) {
	ctx := t.Context()
	s, _, repo := ciRepo(t)
	st := s.Settings()
	old := settingsRepoID(t, s, domain.RepoScope(repo))
	require.NoError(t, s.DeleteNamedForTest(ctx, repo))
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	for _, scope := range []domain.SettingsScope{domain.RepoScope(repo), domain.EnvironmentScope(repo, "missing")} {
		_, err := st.ListJobVariables(ctx, scope, old)
		require.ErrorIs(t, err, ports.ErrStaleSettingsRepository)
		_, snapID, err := st.ListJobSecrets(ctx, scope, old)
		require.ErrorIs(t, err, ports.ErrStaleSettingsRepository)
		assert.Empty(t, snapID)
		_, err = st.GetJobSecret(ctx, scope, old, "MISSING")
		require.ErrorIs(t, err, ports.ErrStaleSettingsRepository)
		_, err = st.GetJobSecret(ctx, scope, id, "MISSING")
		require.ErrorIs(t, err, domain.ErrNotFound)
	}
	secrets, snapID, err := st.ListJobSecrets(ctx, domain.RepoScope(repo), id)
	require.NoError(t, err)
	assert.Empty(t, secrets)
	assert.Equal(t, id, snapID)
}
