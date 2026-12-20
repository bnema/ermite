// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/adapters/secretbox"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

type settingsEnv struct {
	store *kvstore.Store
	s     *usecase.CISettings
	repo  domain.RepoName
}

func newSettings(t *testing.T, key byte) *settingsEnv {
	t.Helper()
	ctx := context.Background()
	store, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })
	repo := name(t, "proj")
	require.NoError(t, store.Create(ctx, domain.Repo{ID: testRepoID(repo.String()), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: now}))
	var sealer ports.SecretSealer
	if key != 0 {
		box, err := secretbox.New(bytes.Repeat([]byte{key}, secretbox.KeyLen))
		require.NoError(t, err)
		sealer = box
	}
	s, err := usecase.NewCISettings(ctx, store, store.Settings(), sealer, &fakeClock{t: now})
	require.NoError(t, err)
	return &settingsEnv{store: store, s: s, repo: repo}
}

// Precedence: environment over repository over instance, for variables and
// secrets, and only the secrets that were asked for are opened.
func TestResolvePrecedenceAndSelection(t *testing.T) {
	ctx, root := context.Background(), domain.Root()
	e := newSettings(t, 1)
	inst, repo, env := domain.InstanceScope(), domain.RepoScope(e.repo), domain.EnvironmentScope(e.repo, "prod")
	_, err := e.s.CreateEnvironment(ctx, root, e.repo, "Prod")
	require.NoError(t, err)

	for _, c := range []struct {
		sc          domain.SettingsScope
		name, value string
	}{
		{inst, "A", "inst"}, {inst, "B", "inst"}, {inst, "C", "inst"},
		{repo, "B", "repo"}, {repo, "C", "repo"},
		{env, "C", "env"}, {env, "D", "env"},
	} {
		_, err := e.s.SetSecret(ctx, root, c.sc, c.name, c.value)
		require.NoError(t, err)
		_, err = e.s.SetVariable(ctx, root, c.sc, c.name, "v-"+c.value)
		require.NoError(t, err)
	}

	got, err := e.s.Resolve(ctx, ports.JobSettingsRequest{Repo: e.repo, Environment: "PROD", WantSecrets: true, AllSecrets: true})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"A": "v-inst", "B": "v-repo", "C": "v-env", "D": "v-env"}, got.Vars)
	assert.Equal(t, map[string]string{"A": "inst", "B": "repo", "C": "env", "D": "env"}, got.Secrets)

	// Without an environment: instance and repository only.
	got, err = e.s.Resolve(ctx, ports.JobSettingsRequest{Repo: e.repo, WantSecrets: true, AllSecrets: true})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"A": "v-inst", "B": "v-repo", "C": "v-repo"}, got.Vars)
	assert.Equal(t, map[string]string{"A": "inst", "B": "repo", "C": "repo"}, got.Secrets)

	// Only the names asked for (any case) come out.
	got, err = e.s.Resolve(ctx, ports.JobSettingsRequest{Repo: e.repo, Environment: "prod", WantSecrets: true, SecretNames: []string{"d", "A"}})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"A": "inst", "D": "env"}, got.Secrets)

	// Not wanted (an untrusted run), or nothing named: no secret at all.
	for _, req := range []ports.JobSettingsRequest{
		{Repo: e.repo, AllSecrets: true, SecretNames: []string{"A"}},
		{Repo: e.repo, WantSecrets: true},
	} {
		got, err = e.s.Resolve(ctx, req)
		require.NoError(t, err)
		assert.Empty(t, got.Secrets)
		assert.NotEmpty(t, got.Vars, "variables are not secret")
	}

	// A missing environment adds nothing and is not created unless asked.
	got, err = e.s.Resolve(ctx, ports.JobSettingsRequest{Repo: e.repo, Environment: "new"})
	require.NoError(t, err)
	assert.Equal(t, "v-repo", got.Vars["C"])
	page, err := e.s.ListEnvironments(ctx, root, e.repo, 0, "")
	require.NoError(t, err)
	assert.Len(t, page.Environments, 1)
	_, err = e.s.Resolve(ctx, ports.JobSettingsRequest{Repo: e.repo, RepoID: testRepoID(e.repo.String()), Environment: "New", CreateEnvironment: true})
	require.NoError(t, err)
	page, err = e.s.ListEnvironments(ctx, root, e.repo, 0, "")
	require.NoError(t, err)
	assert.Len(t, page.Environments, 2)
}

// A sealed value moved to another secret is not given to a job: the ciphertext
// is bound to its scope and name.
func TestResolveLeavesOutASwappedCiphertext(t *testing.T) {
	ctx, root := context.Background(), domain.Root()
	e := newSettings(t, 1)
	sc := domain.RepoScope(e.repo)
	_, err := e.s.SetSecret(ctx, root, sc, "A", "value-of-a")
	require.NoError(t, err)
	_, err = e.s.SetSecret(ctx, root, sc, "B", "value-of-b")
	require.NoError(t, err)

	st := e.store.Settings()
	sealed, _, err := st.ListSealedSecrets(ctx, sc)
	require.NoError(t, err)
	require.Len(t, sealed, 2)
	// Swap the two stored values behind the use case's back.
	_, err = st.PutSecret(ctx, sc, testRepoID(e.repo.String()), "A", sealed[1].Sealed, now)
	require.NoError(t, err)
	_, err = st.PutSecret(ctx, sc, testRepoID(e.repo.String()), "B", sealed[0].Sealed, now)
	require.NoError(t, err)

	got, err := e.s.Resolve(ctx, ports.JobSettingsRequest{Repo: e.repo, WantSecrets: true, AllSecrets: true})
	require.NoError(t, err)
	assert.Empty(t, got.Secrets, "neither opens")
}

func TestSetSecretWithoutAKeyIsAFailedPrecondition(t *testing.T) {
	ctx, root := context.Background(), domain.Root()
	e := newSettings(t, 0)
	_, err := e.s.SetSecret(ctx, root, domain.RepoScope(e.repo), "A", "v")
	assert.ErrorIs(t, err, domain.ErrPreconditionFailed)
	// Checked after the arguments: a bad name is still invalid.
	_, err = e.s.SetSecret(ctx, root, domain.RepoScope(e.repo), "1", "v")
	assert.True(t, domain.IsInvalid(err))
	// Variables and environments need no key, and no secret is sent.
	_, err = e.s.SetVariable(ctx, root, domain.RepoScope(e.repo), "V", "v")
	require.NoError(t, err)
	got, err := e.s.Resolve(ctx, ports.JobSettingsRequest{Repo: e.repo, WantSecrets: true, AllSecrets: true})
	require.NoError(t, err)
	assert.True(t, got.SecretsOff)
	assert.Empty(t, got.Secrets)
	assert.Equal(t, "v", got.Vars["V"])
}

func TestNewCISettingsRefusesAnotherKey(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	open := func(key byte) error {
		store, err := kvstore.Open(ctx, dir)
		require.NoError(t, err)
		defer func() { _ = store.Close(ctx) }()
		box, err := secretbox.New(bytes.Repeat([]byte{key}, secretbox.KeyLen))
		require.NoError(t, err)
		_, err = usecase.NewCISettings(ctx, store, store.Settings(), box, &fakeClock{t: time.Now()})
		return err
	}
	require.NoError(t, open(1))
	require.NoError(t, open(1))
	assert.ErrorIs(t, open(2), domain.ErrSecretsKeyMismatch)
	assert.NoError(t, open(1), "the first key still starts")
}

func TestSettingsAccess(t *testing.T) {
	ctx := context.Background()
	e := newSettings(t, 1)
	sc := domain.RepoScope(e.repo)
	tok := func(scopes []domain.Scope, repos []domain.RepoName, prefixes []string) domain.Principal {
		return domain.TokenPrincipal(domain.Token{ID: "t", Scopes: scopes, RepoIDs: idsOf(repos), BranchPrefixes: prefixes})
	}
	all := domain.AllScopes()
	cases := []struct {
		name string
		p    domain.Principal
		sc   domain.SettingsScope
		want error
	}{
		{"root", domain.Root(), sc, nil},
		{"owner session", domain.Owner(), sc, nil},
		{"token with the scope", tok([]domain.Scope{domain.ScopeSecretsWrite}, nil, nil), sc, nil},
		{"token on its repository", tok([]domain.Scope{domain.ScopeSecretsWrite}, []domain.RepoName{e.repo}, nil), sc, nil},
		{"every scope but branch-limited", tok(all, nil, []string{"agent/"}), sc, domain.ErrForbidden},
		{"branch-limited, instance scope", tok(all, nil, []string{"agent/"}), domain.InstanceScope(), domain.ErrForbidden},
		{"reads the repository but lacks the scope", tok([]domain.Scope{domain.ScopeRepoRead}, nil, nil), sc, domain.ErrForbidden},
		{"cannot read the private repository", tok([]domain.Scope{domain.ScopeMRWrite}, nil, nil), sc, domain.ErrNotFound},
		{"anonymous", domain.Anonymous(), sc, domain.ErrUnauthenticated},
		{"job token", domain.RepoTokenPrincipal(domain.CIRepoToken{ID: "j", Repo: e.repo, RepoID: testRepoID(e.repo.String())}), sc, domain.ErrForbidden},
		{"instance, repository-restricted token", tok([]domain.Scope{domain.ScopeSecretsWrite}, []domain.RepoName{e.repo}, nil), domain.InstanceScope(), domain.ErrForbidden},
		{"instance, unrestricted", tok([]domain.Scope{domain.ScopeSecretsWrite}, nil, nil), domain.InstanceScope(), nil},
		{"invalid scope", domain.Root(), domain.SettingsScope{}, domain.ErrInvalid},
	}
	for _, tc := range cases {
		_, err := e.s.ListSecrets(ctx, tc.p, tc.sc, 0, "")
		if tc.want == nil {
			assert.NoError(t, err, tc.name)
			continue
		}
		assert.ErrorIs(t, err, tc.want, tc.name)
	}
}

// A higher scope whose ciphertext does not open withholds the secret: the job
// never gets the value of a lower scope that the override was meant to replace.
// Named and "all" resolution agree, and an unrelated secret is not affected.
func TestResolveWithholdsASecretWhoseOverrideDoesNotOpen(t *testing.T) {
	ctx, root := context.Background(), domain.Root()
	e := newSettings(t, 1)
	inst, repo := domain.InstanceScope(), domain.RepoScope(e.repo)
	for _, c := range []struct {
		sc          domain.SettingsScope
		name, value string
	}{{inst, "A", "lower-a"}, {inst, "B", "lower-b"}, {repo, "A", "upper-a"}} {
		_, err := e.s.SetSecret(ctx, root, c.sc, c.name, c.value)
		require.NoError(t, err)
	}
	_, err := e.store.Settings().PutSecret(ctx, repo, testRepoID(e.repo.String()), "A", []byte("garbage that is not a sealed value at all"), now)
	require.NoError(t, err)

	for name, req := range map[string]ports.JobSettingsRequest{
		"all":   {Repo: e.repo, WantSecrets: true, AllSecrets: true},
		"named": {Repo: e.repo, WantSecrets: true, SecretNames: []string{"a", "B"}},
	} {
		got, err := e.s.Resolve(ctx, req)
		require.NoError(t, err, name)
		assert.Equal(t, map[string]string{"B": "lower-b"}, got.Secrets, name)
	}
}

// Named resolution reads the names it needs, not whole scopes.
func TestResolveNamedSecretsUsePointReads(t *testing.T) {
	ctx := context.Background()
	store := mocks.NewCISettingsStore(t)
	sealer, err := secretbox.New(bytes.Repeat([]byte{1}, secretbox.KeyLen))
	require.NoError(t, err)
	store.EXPECT().BindSecretsKey(mock.Anything, mock.Anything).Return(nil)
	s, err := usecase.NewCISettings(ctx, mocks.NewRepoMetaStore(t), store, sealer, &fakeClock{t: now})
	require.NoError(t, err)
	repo := name(t, "proj")
	id := testRepoID("snapshot-id")
	sealed := sealer.Seal([]byte("v"), []byte("ermite-secret\x00r/@"+string(id)+"\x00A"))
	store.EXPECT().ListVariables(mock.Anything, mock.Anything).Return(nil, nil)
	// Two scopes (instance, repository), one name each: no ListSealedSecrets call.
	store.EXPECT().GetSealedSecret(mock.Anything, domain.InstanceScope(), "A").Return(ports.SealedSecret{}, domain.ErrNotFound)
	store.EXPECT().GetSealedSecret(mock.Anything, domain.RepoScope(repo), "A").Return(ports.SealedSecret{RepoID: id, Name: "A", Sealed: sealed}, nil)
	got, err := s.Resolve(ctx, ports.JobSettingsRequest{Repo: repo, WantSecrets: true, SecretNames: []string{"a", "A"}})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"A": "v"}, got.Secrets)
}

func TestSetSecretSealsWithAuthorizedRepositoryID(t *testing.T) {
	ctx := context.Background()
	e := newSettings(t, 1)
	box, err := secretbox.New(bytes.Repeat([]byte{1}, secretbox.KeyLen))
	require.NoError(t, err)
	_, err = e.s.CreateEnvironment(ctx, domain.Root(), e.repo, "Prod EU")
	require.NoError(t, err)
	id := testRepoID(e.repo.String())
	for _, tc := range []struct {
		scope  domain.SettingsScope
		aadKey string
	}{
		{domain.InstanceScope(), "i"},
		{domain.RepoScope(e.repo), "r/@" + string(id)},
		{domain.EnvironmentScope(e.repo, "Prod EU"), "e/@" + string(id) + "/prod%20eu"},
	} {
		_, err := e.s.SetSecret(ctx, domain.Root(), tc.scope, "token", "value")
		require.NoError(t, err)
		got, err := e.store.Settings().GetSealedSecret(ctx, tc.scope, "TOKEN")
		require.NoError(t, err)
		plain, err := box.Open(got.Sealed, []byte("ermite-secret\x00"+tc.aadKey+"\x00TOKEN"))
		require.NoError(t, err)
		assert.Equal(t, "value", string(plain))
	}
}

func TestSecretManagementRejectsAReplacementRepository(t *testing.T) {
	for _, op := range []string{"delete secret", "delete environment", "list secrets", "list empty scope"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			e := newSettings(t, 1)
			st := e.store.Settings()
			old, err := e.store.Get(ctx, e.repo)
			require.NoError(t, err)
			replacement := old
			replacement.ID = domain.NewRepoID()
			scope := domain.EnvironmentScope(e.repo, "Prod EU")
			meta := mocks.NewRepoMetaStore(t)
			// Swap the repository between the metadata lookup and the use of
			// its returned authorization, without relying on scheduling.
			meta.EXPECT().Get(mock.Anything, e.repo).RunAndReturn(func(ctx context.Context, _ domain.RepoName) (domain.Repo, error) {
				require.NoError(t, deleteNamed(ctx, e.store, e.repo))
				require.NoError(t, e.store.Create(ctx, replacement))
				_, err := st.CreateEnvironment(ctx, e.repo, replacement.ID, scope.Env, now)
				require.NoError(t, err)
				if op != "list empty scope" {
					_, err := st.PutSecret(ctx, scope, replacement.ID, "TOKEN", []byte("replacement"), now)
					require.NoError(t, err)
				}
				return old, nil
			}).Once()
			svc, err := usecase.NewCISettings(ctx, meta, st, nil, &fakeClock{t: now})
			require.NoError(t, err)
			principal := domain.TokenPrincipal(domain.Token{Scopes: []domain.Scope{domain.ScopeSecretsWrite}, RepoIDs: []domain.RepoID{old.ID}})
			switch op {
			case "delete secret":
				err = svc.DeleteSecret(ctx, principal, scope, "TOKEN")
			case "delete environment":
				err = svc.DeleteEnvironment(ctx, principal, scope.Repo, scope.Env)
			default:
				var page ports.SecretPage
				page, err = svc.ListSecrets(ctx, principal, scope, 0, "")
				assert.Empty(t, page.Secrets)
			}
			require.ErrorIs(t, err, domain.ErrNotFound)
			got, id, err := st.ListSealedSecrets(ctx, scope)
			require.NoError(t, err, "replacement environment survives")
			assert.Equal(t, replacement.ID, id)
			if op != "list empty scope" {
				require.Len(t, got, 1, "replacement secret survives")
				assert.Equal(t, []byte("replacement"), got[0].Sealed)
			}
		})
	}
}

func TestResolveRejectsCiphertextTransplantedBetweenRepositories(t *testing.T) {
	ctx := t.Context()
	e := newSettings(t, 1)
	other := name(t, "other")
	id := domain.NewRepoID()
	require.NoError(t, e.store.Create(ctx, domain.Repo{ID: id, Name: other, Visibility: domain.VisibilityPrivate, CreatedAt: now}))
	from, to := domain.RepoScope(e.repo), domain.RepoScope(other)
	_, err := e.s.SetSecret(ctx, domain.Root(), from, "TOKEN", "source value")
	require.NoError(t, err)
	st := e.store.Settings()
	secret, err := st.GetSealedSecret(ctx, from, "TOKEN")
	require.NoError(t, err)
	_, err = st.PutSecret(ctx, to, id, secret.Name, secret.Sealed, now)
	require.NoError(t, err)
	for _, all := range []bool{false, true} {
		req := ports.JobSettingsRequest{Repo: e.repo, WantSecrets: true, AllSecrets: all, SecretNames: []string{"TOKEN"}}
		got, err := e.s.Resolve(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, "source value", got.Secrets["TOKEN"])
		req.Repo = other
		got, err = e.s.Resolve(ctx, req)
		require.NoError(t, err)
		assert.NotContains(t, got.Secrets, "TOKEN")
	}
}

func TestSettingsWritesRejectAReplacementRepository(t *testing.T) {
	for _, op := range []string{"set variable", "delete variable", "create environment"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			e := newSettings(t, 1)
			st := e.store.Settings()
			old, err := e.store.Get(ctx, e.repo)
			require.NoError(t, err)
			scope := domain.RepoScope(e.repo)
			meta := mocks.NewRepoMetaStore(t)
			meta.EXPECT().Get(mock.Anything, e.repo).RunAndReturn(func(ctx context.Context, _ domain.RepoName) (domain.Repo, error) {
				id := replaceSettingsRepo(t, e, old)
				_, err := st.PutVariable(ctx, scope, id, "TARGET", "replacement", now)
				require.NoError(t, err)
				return old, nil
			}).Once()
			svc, err := usecase.NewCISettings(ctx, meta, st, nil, &fakeClock{t: now})
			require.NoError(t, err)
			p := domain.TokenPrincipal(domain.Token{Scopes: []domain.Scope{domain.ScopeSecretsWrite}, RepoIDs: []domain.RepoID{old.ID}})
			switch op {
			case "set variable":
				_, err = svc.SetVariable(ctx, p, scope, "TARGET", "stale")
			case "delete variable":
				err = svc.DeleteVariable(ctx, p, scope, "TARGET")
			case "create environment":
				_, err = svc.CreateEnvironment(ctx, p, e.repo, "prod")
			}
			require.ErrorIs(t, err, domain.ErrNotFound)
			v, err := st.GetVariable(ctx, scope, "TARGET")
			require.NoError(t, err)
			assert.Equal(t, "replacement", v.Value)
			cur, err := e.store.Get(ctx, e.repo)
			require.NoError(t, err)
			envs, err := st.ListEnvironments(ctx, cur.ID)
			require.NoError(t, err)
			assert.Empty(t, envs)
		})
	}
}

func TestResolveDoesNotCreateAnEnvironmentOnAReplacementRepository(t *testing.T) {
	ctx := t.Context()
	e := newSettings(t, 1)
	old, err := e.store.Get(ctx, e.repo)
	require.NoError(t, err)
	ci := e.store.CI()
	draft, err := ci.CreateRun(ctx, old.Name, old.ID, "w.yml", func(id, number int64) ports.CIRunDraft {
		return ports.CIRunDraft{Run: domain.CIRun{Repo: old.Name, ID: id, Number: number, WorkflowPath: "w.yml", Attempt: 1, CreatedAt: now}}
	})
	require.NoError(t, err)
	src, err := ci.GetRunSource(ctx, draft.Run.ID)
	require.NoError(t, err)
	require.Equal(t, old.ID, src.RepoID)
	req := ports.JobSettingsRequest{Repo: src.Repo, RepoID: src.RepoID, Environment: "prod", CreateEnvironment: true}
	replaceSettingsRepo(t, e, old)
	_, err = e.s.Resolve(ctx, req)
	require.ErrorIs(t, err, domain.ErrNotFound)
	cur, err := e.store.Get(ctx, e.repo)
	require.NoError(t, err)
	envs, err := e.store.Settings().ListEnvironments(ctx, cur.ID)
	require.NoError(t, err)
	assert.Empty(t, envs)
}

func replaceSettingsRepo(t *testing.T, e *settingsEnv, old domain.Repo) domain.RepoID {
	t.Helper()
	replacement := old
	replacement.ID = domain.NewRepoID()
	require.NoError(t, deleteNamed(t.Context(), e.store, old.Name))
	require.NoError(t, e.store.Create(t.Context(), replacement))
	return replacement.ID
}

func TestDispatchSkipsAJobWhoseRepositoryIsFenced(t *testing.T) {
	for _, label := range []string{"ready job", "repeated poll", "repeated poll with no eligible job"} {
		repeat := label != "ready job"
		empty := label == "repeated poll with no eligible job"
		t.Run(label, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := mocks.NewCISettingsStore(t)
				sealer := mocks.NewSecretSealer(t)
				sealer.EXPECT().KeyCheck().Return([]byte("key check")).Once()
				store.EXPECT().BindSecretsKey(mock.Anything, []byte("key check")).Return(nil).Once()
				r := newDepsRig(t, []string{"linux"}, func(c *usecase.CIConfig) {
					clock := mocks.NewClock(t)
					clock.EXPECT().Now().Return(now).Maybe()
					svc, err := usecase.NewCISettings(t.Context(), nil, store, sealer, clock)
					require.NoError(t, err)
					c.Settings = svc
				})
				stale := queueSettingsJob(t, r, r.repo, "prod", now)
				repo, err := r.store.Get(r.ctx, r.repo)
				require.NoError(t, err)
				other := name(t, "healthy")
				otherID := domain.NewRepoID()
				require.NoError(t, r.store.Create(r.ctx, domain.Repo{ID: otherID, Name: other, Visibility: domain.VisibilityPrivate, CreatedAt: now}))
				var good domain.CIRun
				if !empty {
					good = queueSettingsJob(t, r, other, "", now.Add(time.Second))
				}
				poll := ports.FetchJobParams{PollID: "poll-1"}
				store.EXPECT().ListVariables(mock.Anything, domain.InstanceScope()).Return(nil, nil)
				store.EXPECT().GetSealedSecret(mock.Anything, domain.InstanceScope(), "A").Return(ports.SealedSecret{}, domain.ErrNotFound)
				if repeat {
					store.EXPECT().CreateEnvironment(mock.Anything, r.repo, repo.ID, "prod", now).Return(domain.Environment{}, nil).Once()
					store.EXPECT().ListJobVariables(mock.Anything, domain.RepoScope(r.repo), repo.ID).Return(nil, nil).Once()
					store.EXPECT().ListJobVariables(mock.Anything, domain.EnvironmentScope(r.repo, "prod"), repo.ID).Return(nil, nil).Once()
					for _, scope := range []domain.SettingsScope{domain.RepoScope(r.repo), domain.EnvironmentScope(r.repo, "prod")} {
						store.EXPECT().GetJobSecret(mock.Anything, scope, repo.ID, "A").Return(ports.SealedSecret{}, domain.ErrNotFound).Once()
					}
					first, err := r.ci.FetchJob(r.ctx, r.runner, poll)
					require.NoError(t, err)
					require.NotNil(t, first.Job)
					require.Equal(t, stale.ID, first.Job.Job.RunID)
				}
				// Simulate the KV guard seeing a deletion fence while the run and its
				// ready/assigned job are still visible. No stale settings reads are expected.
				store.EXPECT().CreateEnvironment(mock.Anything, r.repo, repo.ID, "prod", now).Return(domain.Environment{}, domain.ErrNotFound).Once()
				if empty {
					for range 2 {
						got, err := r.ci.FetchJob(r.ctx, r.runner, poll)
						require.NoError(t, err)
						assert.Nil(t, got.Job)
					}
					return
				}
				store.EXPECT().ListJobVariables(mock.Anything, domain.RepoScope(other), otherID).Return(nil, nil).Once()
				store.EXPECT().GetJobSecret(mock.Anything, domain.RepoScope(other), otherID, "A").Return(ports.SealedSecret{}, domain.ErrNotFound).Once()
				got, err := r.ci.FetchJob(r.ctx, r.runner, poll)
				require.NoError(t, err)
				require.NotNil(t, got.Job)
				assert.Equal(t, good.ID, got.Job.Job.RunID)
				assert.Empty(t, got.Job.Secrets)
				if !repeat {
					job := r.job(stale)
					assert.Equal(t, domain.CIPhaseReady, job.Phase)
					assert.False(t, job.HasToken())
				}
			})
		})
	}
}

func queueSettingsJob(t *testing.T, r *depsRig, repo domain.RepoName, env string, ready time.Time) domain.CIRun {
	t.Helper()
	const path = ".github/workflows/test.yml"
	meta, err := r.store.Get(r.ctx, repo)
	require.NoError(t, err)
	draft, err := r.store.CI().CreateRun(r.ctx, repo, meta.ID, path, func(id, number int64) ports.CIRunDraft {
		return ports.CIRunDraft{
			Run:    domain.CIRun{Repo: repo, ID: id, Number: number, Attempt: 1, WorkflowPath: path, Event: "push", Trusted: true, Status: domain.CIQueued},
			Source: domain.CIRunSource{Repo: repo, GithubJSON: "{}", WorkflowYAML: "on: push\njobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.A }}\n"},
			Jobs: []domain.CIJob{{ID: domain.NewJobID(id, 0, 0), RunID: id, RunAttempt: 1, Attempt: 1, Repo: repo,
				Key: "j", Phase: domain.CIPhaseReady, Planned: true, Labels: []string{"linux"}, Environment: env, ReadyAt: ready}},
		}
	})
	require.NoError(t, err)
	return draft.Run
}

func TestDispatchDoesNotReadReplacementSettings(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		repeat    bool
	}{
		{"first assignment with environment", "prod", false},
		{"repeat with environment", "prod", true},
		{"first assignment without environment", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := mocks.NewCISettingsStore(t)
			sealer := mocks.NewSecretSealer(t)
			sealer.EXPECT().KeyCheck().Return(nil).Once()
			st.EXPECT().BindSecretsKey(mock.Anything, []byte(nil)).Return(nil).Once()
			inBubble(t, []string{"linux"}, func(c *usecase.CIConfig) {
				svc, err := usecase.NewCISettings(t.Context(), nil, st, sealer, &fakeClock{t: now})
				require.NoError(t, err)
				c.Settings = svc
			}, func(t *testing.T, r *depsRig) {
				exerciseReplacementPoll(t, r, st, tc.env, tc.repeat)
			})
		})
	}
}

func exerciseReplacementPoll(t *testing.T, r *depsRig, st *mocks.CISettingsStore, env string, repeat bool) {
	t.Helper()
	kv := r.store.Settings()
	repo, err := r.store.Get(r.ctx, r.repo)
	require.NoError(t, err)
	run := queueSettingsJob(t, r, r.repo, env, now)
	st.EXPECT().ListVariables(mock.Anything, domain.InstanceScope()).Return(nil, nil)
	st.EXPECT().GetSealedSecret(mock.Anything, domain.InstanceScope(), "A").Return(ports.SealedSecret{}, domain.ErrNotFound).Maybe()
	scope := domain.RepoScope(r.repo)
	envScope := domain.EnvironmentScope(r.repo, env)
	poll := ports.FetchJobParams{PollID: "poll-1"}
	if env != "" {
		st.EXPECT().CreateEnvironment(mock.Anything, r.repo, repo.ID, env, now).RunAndReturn(kv.CreateEnvironment)
		st.EXPECT().ListJobVariables(mock.Anything, scope, repo.ID).RunAndReturn(kv.ListJobVariables)
		st.EXPECT().ListJobVariables(mock.Anything, envScope, repo.ID).RunAndReturn(kv.ListJobVariables)
		st.EXPECT().GetJobSecret(mock.Anything, scope, repo.ID, "A").RunAndReturn(kv.GetJobSecret)
		if repeat {
			st.EXPECT().GetJobSecret(mock.Anything, envScope, repo.ID, "A").RunAndReturn(kv.GetJobSecret).Once()
			first, err := r.ci.FetchJob(r.ctx, r.runner, poll)
			require.NoError(t, err)
			require.NotNil(t, first.Job)
			require.Equal(t, run.ID, first.Job.Job.RunID)
		}
		st.EXPECT().GetJobSecret(mock.Anything, envScope, repo.ID, "A").RunAndReturn(func(ctx context.Context, sc domain.SettingsScope, id domain.RepoID, n string) (ports.SealedSecret, error) {
			seedDispatchReplacement(t, r, repo, env)
			return kv.GetJobSecret(ctx, sc, id, n)
		}).Once()
	} else {
		st.EXPECT().ListJobVariables(mock.Anything, scope, repo.ID).RunAndReturn(func(ctx context.Context, sc domain.SettingsScope, id domain.RepoID) ([]domain.Variable, error) {
			seedDispatchReplacement(t, r, repo, env)
			return kv.ListJobVariables(ctx, sc, id)
		}).Once()
	}
	got, err := r.ci.FetchJob(r.ctx, r.runner, poll)
	require.NoError(t, err)
	assert.Nil(t, got.Job, "no replacement secrets or variables are dispatched")
	if repeat {
		again, err := r.ci.FetchJob(r.ctx, r.runner, poll)
		require.NoError(t, err)
		assert.Nil(t, again.Job)
	}
}

func seedDispatchReplacement(t *testing.T, r *depsRig, repo domain.Repo, env string) {
	t.Helper()
	id := replaceSettingsRepo(t, &settingsEnv{store: r.store}, repo)
	kv := r.store.Settings()
	scope := domain.RepoScope(repo.Name)
	if env != "" {
		_, err := kv.CreateEnvironment(r.ctx, repo.Name, id, env, now)
		require.NoError(t, err)
		scope = domain.EnvironmentScope(repo.Name, env)
	}
	_, err := kv.PutVariable(r.ctx, scope, id, "A", "replacement variable", now)
	require.NoError(t, err)
	_, err = kv.PutSecret(r.ctx, scope, id, "A", []byte("replacement ciphertext"), now)
	require.NoError(t, err)
}

func TestResolveRejectsStaleSecretSnapshotAndRecords(t *testing.T) {
	for _, mode := range []string{"empty listing", "listed record", "point read"} {
		t.Run(mode, func(t *testing.T) {
			st := mocks.NewCISettingsStore(t)
			sealer := mocks.NewSecretSealer(t)
			sealer.EXPECT().KeyCheck().Return(nil).Once()
			st.EXPECT().BindSecretsKey(mock.Anything, []byte(nil)).Return(nil).Once()
			svc, err := usecase.NewCISettings(t.Context(), nil, st, sealer, nil)
			require.NoError(t, err)
			repo := name(t, "proj")
			id, replacement := domain.NewRepoID(), domain.NewRepoID()
			inst, scope := domain.InstanceScope(), domain.RepoScope(repo)
			st.EXPECT().ListVariables(mock.Anything, inst).Return(nil, nil).Once()
			st.EXPECT().ListJobVariables(mock.Anything, scope, id).Return([]domain.Variable{{Name: "V", Value: "old"}}, nil).Once()
			req := ports.JobSettingsRequest{Repo: repo, RepoID: id, WantSecrets: true, AllSecrets: mode != "point read", SecretNames: []string{"A"}}
			secret := ports.SealedSecret{RepoID: replacement, Name: "A", Sealed: []byte("replacement")}
			if req.AllSecrets {
				st.EXPECT().ListSealedSecrets(mock.Anything, inst).Return(nil, "", nil).Once()
				if mode == "empty listing" {
					st.EXPECT().ListJobSecrets(mock.Anything, scope, id).Return(nil, replacement, nil).Once()
				} else {
					st.EXPECT().ListJobSecrets(mock.Anything, scope, id).Return([]ports.SealedSecret{secret}, id, nil).Once()
				}
			} else {
				st.EXPECT().GetSealedSecret(mock.Anything, inst, "A").Return(ports.SealedSecret{}, domain.ErrNotFound).Once()
				st.EXPECT().GetJobSecret(mock.Anything, scope, id, "A").Return(secret, nil).Once()
			}
			got, err := svc.Resolve(t.Context(), req)
			require.ErrorIs(t, err, domain.ErrNotFound)
			assert.Empty(t, got)
		})
	}
}
