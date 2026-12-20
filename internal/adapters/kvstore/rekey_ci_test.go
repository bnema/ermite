// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// ciFamilies are the registered families of CI.
var ciFamilies = []string{"CI runs", "CI concurrency", "CI repository tokens", "CI artifacts", "CI settings"}

func ciPrefixes(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, f := range rekeyFamilies {
		for _, name := range ciFamilies {
			if f.name == name {
				out = append(out, f.prefixes...)
			}
		}
	}
	require.Len(t, out, 17)
	return out
}

// ciFixture is what fillRepoCI stored for one repository.
type ciFixture struct {
	run      int64
	sha      string
	token    domain.CIRepoToken
	artifact int64
}

// fillRepoCI stores, through the writers, a key of every CI family for the
// repository: a run with a check and an open index, a repository token, both
// kinds of concurrency groups, a ref tip, a disabled workflow, an artifact and
// its usage, and the secrets and variables of the repository and of an
// environment.
func fillRepoCI(t *testing.T, s *Store, repo domain.RepoName) ciFixture {
	t.Helper()
	ctx := context.Background()
	at := rekeyCreated
	ci := s.CI()
	sha := strings.Repeat("a", 40)
	const wf = ".github/workflows/ci.yml"
	d, err := ci.CreateRun(ctx, repo, ci.RepoIDForTest(t, repo), wf, func(id, number int64) ports.CIRunDraft {
		j := domain.CIJob{
			ID: domain.NewJobID(id, 0, 0), RunID: id, Attempt: 1, RunAttempt: 1, Repo: repo, Key: "build", Name: "build",
			Phase: domain.CIPhaseReady, ReadyAt: at, CreatedAt: at, Labels: []string{"self-hosted"}, TimeoutMinutes: 60, Planned: true,
		}
		return ports.CIRunDraft{
			Run: domain.CIRun{
				Repo: repo, ID: id, Number: number, Attempt: 1, WorkflowPath: wf, WorkflowName: repo.String(), Event: "push",
				Ref: "refs/heads/main", Sha: sha, Status: domain.CIQueued, CreatedAt: at,
			},
			Jobs:   []domain.CIJob{j},
			Checks: []domain.CICheck{{ID: j.ID, Repo: repo, Sha: sha, Name: repo.String(), Status: domain.CIQueued, RunID: id, JobID: j.ID, Attempt: 1, WorkflowName: "ci", CreatedAt: at}},
			Source: domain.CIRunSource{WorkflowYAML: "on: push", GithubJSON: "{}"},
		}
	})
	require.NoError(t, err)
	tok := domain.CIRepoToken{
		ID: "tok-" + repo.String(), Hash: domain.HashTokenSecret("ermitegh_" + repo.String()), Repo: repo, RunID: d.Run.ID, RunAttempt: 1,
		JobID: d.Jobs[0].ID, ExpiresAt: at.Add(time.Hour), CreatedAt: at,
	}
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: ci.RepoIDForTest(t, repo), RepoTokens: []domain.CIRepoToken{tok}})
	require.NoError(t, err)
	got, err := ci.GetRepoToken(ctx, tok.ID)
	require.NoError(t, err)
	tok.RepoID = got.RepoID

	hold := func(st *domain.CIConcurrencyGroupState) error {
		e := domain.CIConcurrencyEntry{RunID: d.Run.ID, Attempt: 1}
		st.Record.Running = &e
		st.Marks = map[string]domain.CIConcurrencyMark{e.Key(): {Entry: e, Group: "g", State: domain.CIConcurrencyHolding}}
		return nil
	}
	require.NoError(t, ci.UpdateConcurrency(ctx, repo, ci.RepoIDForTest(t, repo), "g", hold))
	require.NoError(t, ci.UpdateImplicitConcurrency(ctx, repo, ci.RepoIDForTest(t, repo), "g", hold))
	require.NoError(t, ci.WriteRefTips(ctx, repo, scopeOfRepo(t, s, repo).id(), []domain.CIRefTip{{Repo: repo, RepoID: scopeOfRepo(t, s, repo).id(), Ref: "refs/heads/main", Sha: sha, Actor: repo.String()}}, nil))
	require.NoError(t, ci.DisableWorkflow(ctx, repo, scopeOfRepo(t, s, repo).id(), ".github/workflows/off.yml", at))

	arts := s.Artifacts()
	aid, err := arts.NextArtifactID(ctx)
	require.NoError(t, err)
	art := domain.CIArtifact{
		ID: aid, Repo: repo, RunID: d.Run.ID, Attempt: 1, JobID: d.Jobs[0].ID, Name: repo.String(), MediaType: domain.CIArtifactZip,
		State: domain.CIArtifactPending, CreatedAt: at, ExpiresAt: at.Add(time.Hour),
	}
	require.NoError(t, arts.ApplyArtifacts(ctx, ports.CIArtifactWrite{Repo: repo, RepoID: scopeOfRepo(t, s, repo).id(), Used: 7, Put: []domain.CIArtifact{art}}))

	rec, err := s.Get(ctx, repo)
	require.NoError(t, err)
	st := s.Settings()
	_, err = st.CreateEnvironment(ctx, repo, rec.ID, "prod", at)
	require.NoError(t, err)
	for _, sc := range []domain.SettingsScope{domain.RepoScope(repo), domain.EnvironmentScope(repo, "prod")} {
		_, err = st.PutSecret(ctx, sc, rec.ID, "S", []byte(repo.String()), at)
		require.NoError(t, err)
		_, err = st.PutVariable(ctx, sc, rec.ID, "V", repo.String(), at)
		require.NoError(t, err)
	}
	return ciFixture{run: d.Run.ID, sha: sha, token: tok, artifact: aid}
}

// unrekeyCI rewrites every key of the CI families from the scope to the name,
// and the schema to schemaTokenRepoIDs: the store a schema 16 build wrote. It
// returns the keys and values as they were by scope.
func unrekeyCI(t *testing.T, s *Store) map[string]string {
	t.Helper()
	return unrekeyPrefixes(t, s, ciPrefixes(t))
}

// unrekeyPrefixes rewrites every key under prefixes from the scope to the
// name, and the schema to schemaTokenRepoIDs: the store a schema 16 build
// wrote. It returns the keys and values as they were by scope.
func unrekeyPrefixes(t *testing.T, s *Store, prefixes []string) map[string]string {
	t.Helper()
	ctx := context.Background()
	snap := s.db.Snapshot(ctx)
	names, bad, err := repoNamesByScope(ctx, snap, prefixes...)
	require.NoError(t, err)
	require.Empty(t, bad)
	scoped := map[string]string{}
	var b kv.Batch
	for _, p := range prefixes {
		for key, item := range snap.Prefix(ctx, []byte(p)) {
			rest := strings.TrimPrefix(string(key), p)
			seg, tail, _ := strings.Cut(rest, "/")
			name, ok := names[repoScope(seg)]
			require.True(t, ok, "key %q is under a scope", key)
			named := p + name.String()
			if strings.Contains(rest, "/") {
				named += "/" + tail
			}
			scoped[string(key)] = string(item.Value)
			b.Delete(key)
			b.Put([]byte(named), item.Value)
		}
	}
	b.Put([]byte(schemaKey), mustMarshal(&storagepb.SchemaVersion{Version: schemaTokenRepoIDs}))
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)
	return scoped
}

// A schema 16 store, the CI data of proj and proj-2 by name, opens re-keyed:
// every key is back under the scope with its value unchanged, none is left
// under a name, the adapter reads everything back, and the scans over every
// repository name each record after its repository.
func TestRekeyMovesCIData(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	require.NoError(t, err)
	repos := []domain.RepoName{mustRepoName(t, "proj"), mustRepoName(t, "proj-2")}
	fix := map[domain.RepoName]ciFixture{}
	for _, r := range repos {
		require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: r, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
		fix[r] = fillRepoCI(t, s, r)
	}
	scoped := unrekeyCI(t, s)
	for _, k := range []string{
		"run/proj/" + fmt.Sprintf(idFormat, fix[repos[0]].run), "runnum/proj-2/.github/workflows/ci.yml",
		"check/proj/" + fix[repos[0]].sha + "/", "concurmark/proj-2/", "autoconcur/proj/g", "cireftip/proj/refs/heads/main",
		"ciwfoff/proj-2/.github/workflows/off.yml", "ghtokenrepo/proj/tok-proj", "artifactuse/proj-2", "artifact/proj/",
		"secret/r/proj/S", "var/e/proj-2/prod/V", "env/proj/prod",
	} {
		n := 0
		for range s.db.Snapshot(ctx).Prefix(ctx, []byte(k)) {
			n++
		}
		require.Positive(t, n, "the fixture holds %q by name", k)
	}
	require.NoError(t, s.Close(ctx))

	s, err = Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close(ctx) })
	v, _ := readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaDirsPending), v)
	got := map[string]string{}
	for _, p := range ciPrefixes(t) {
		for key, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte(p)) {
			got[string(key)] = string(item.Value)
			assert.True(t, strings.HasPrefix(string(key), p+repoScopeMarker), "key %q is still under a name", key)
		}
	}
	assert.Equal(t, scoped, got, "every key moved back to its scope, its value unchanged")

	ci, arts, st := s.CI(), s.Artifacts(), s.Settings()
	for _, r := range repos {
		f := fix[r]
		rid := scopeOfRepo(t, s, r).id()
		run, err := ci.GetRun(ctx, rid, f.run)
		require.NoError(t, err)
		assert.Equal(t, r.String(), run.WorkflowName)
		ids, err := ci.RunIDs(ctx, rid)
		require.NoError(t, err)
		assert.Equal(t, []int64{f.run}, ids)
		runs, err := ci.ListRuns(ctx, rid, 0, 10)
		require.NoError(t, err)
		assert.Len(t, runs, 1)
		checks, _, err := ci.ListChecks(ctx, rid, f.sha, 10)
		require.NoError(t, err)
		require.Len(t, checks, 1)
		assert.Equal(t, r.String(), checks[0].Name)
		tip, err := ci.GetRefTip(ctx, rid, "refs/heads/main")
		require.NoError(t, err)
		assert.Equal(t, r.String(), tip.Actor)
		off, err := ci.DisabledWorkflows(ctx, rid)
		require.NoError(t, err)
		assert.Equal(t, []string{".github/workflows/off.yml"}, off)
		n, err := ci.CountRepoTokens(ctx, r)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		tok, err := ci.FindRepoTokenByHash(ctx, f.token.Hash)
		require.NoError(t, err)
		assert.Equal(t, r, tok.Repo)
		used, _, err := arts.ArtifactUsage(ctx, rid)
		require.NoError(t, err)
		assert.Equal(t, int64(7), used)
		a, err := arts.GetArtifact(ctx, f.artifact)
		require.NoError(t, err)
		assert.Equal(t, r.String(), a.Name)
		ra, err := arts.RunArtifacts(ctx, rid, f.run)
		require.NoError(t, err)
		assert.Len(t, ra, 1)
		envs, err := st.ListEnvironments(ctx, rid)
		require.NoError(t, err)
		require.Len(t, envs, 1)
		for _, sc := range []domain.SettingsScope{domain.RepoScope(r), domain.EnvironmentScope(r, "prod")} {
			sec, err := st.GetSealedSecret(ctx, sc, "S")
			require.NoError(t, err)
			assert.Equal(t, r.String(), string(sec.Sealed))
			va, err := st.GetVariable(ctx, sc, "V")
			require.NoError(t, err)
			assert.Equal(t, r.String(), va.Value)
		}
		// The run numbers of the workflow go on.
		next, err := ci.CreateRun(ctx, r, ci.RepoIDForTest(t, r), ".github/workflows/ci.yml", func(id, number int64) ports.CIRunDraft {
			return ports.CIRunDraft{Run: domain.CIRun{Repo: r, ID: id, Number: number, Attempt: 1, WorkflowPath: ".github/workflows/ci.yml", Status: domain.CIQueued, CreatedAt: rekeyCreated}}
		})
		require.NoError(t, err)
		assert.Equal(t, int64(2), next.Run.Number)
		// The disabled workflow still stops a run.
		_, err = ci.CreateRun(ctx, r, ci.RepoIDForTest(t, r), ".github/workflows/off.yml", func(id, number int64) ports.CIRunDraft {
			return ports.CIRunDraft{Run: domain.CIRun{Repo: r, ID: id, Number: number, Attempt: 1, WorkflowPath: ".github/workflows/off.yml", Status: domain.CIQueued, CreatedAt: rekeyCreated}}
		})
		assert.ErrorIs(t, err, domain.ErrWorkflowDisabled)
	}

	// The scans over every repository name the repository of each record.
	open, err := ci.ListOpenRuns(ctx)
	require.NoError(t, err)
	var names []string
	for _, r := range open {
		names = append(names, fmt.Sprintf("%s %s", r.Repo, r.WorkflowName))
	}
	assert.Subset(t, names, []string{"proj proj", "proj-2 proj-2"})
	groups, err := ci.ListConcurrency(ctx)
	require.NoError(t, err)
	names = nil
	for _, g := range groups {
		names = append(names, fmt.Sprintf("%s %s %v %d", g.Repo, g.Group, g.Implicit, len(g.State.Marks)))
	}
	explicit := domain.ConcurrencyKey("g")
	assert.ElementsMatch(t, []string{"proj " + explicit + " false 1", "proj g true 1", "proj-2 " + explicit + " false 1", "proj-2 g true 1"}, names)
	all, err := arts.AllArtifacts(ctx)
	require.NoError(t, err)
	names = nil
	for _, a := range all {
		names = append(names, a.Repo.String()+" "+a.Name)
	}
	assert.ElementsMatch(t, []string{"proj proj", "proj-2 proj-2"}, names)

	// Delete removes every CI key of proj by its scope, and leaves proj-2's.
	gone, kept := scopeOfRepo(t, s, repos[0]), scopeOfRepo(t, s, repos[1])
	before := map[string]bool{}
	for _, p := range ciPrefixes(t) {
		for key := range s.db.Snapshot(ctx).Prefix(ctx, []byte(p)) {
			before[string(key)] = true
		}
	}
	require.NoError(t, s.DeleteNamedForTest(ctx, repos[0]))
	for k := range before {
		_, ok := s.db.Get(ctx, []byte(k))
		switch {
		case strings.Contains(k, string(gone)):
			assert.False(t, ok, "proj loses %q", k)
		case strings.Contains(k, string(kept)):
			assert.True(t, ok, "proj-2 keeps %q", k)
		default:
			t.Errorf("key %q names neither repository", k)
		}
	}
}

func scopeOfRepo(t *testing.T, s *Store, repo domain.RepoName) repoScope {
	t.Helper()
	sc, _, err := repoScopeOf(context.Background(), s.db.Snapshot(context.Background()), repo)
	require.NoError(t, err)
	return sc
}

// The scans over every repository skip the CI keys of an ID that no
// repository has, and Sweep removes the runs of such an ID too.
func TestCIScansSkipAnUnknownID(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, "proj")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate}))
	fillRepoCI(t, s, repo)
	ghost := scopeOf(domain.NewRepoID())
	rec := encodeConcurrencyRecord(domain.CIConcurrencyRecord{Running: &domain.CIConcurrencyEntry{RunID: 99, Attempt: 1}})
	run, err := encodeRun(domain.CIRun{Repo: mustRepoName(t, "gone"), ID: 99, Attempt: 1, Status: domain.CICompleted, CompletedAt: rekeyCreated, CreatedAt: rekeyCreated})
	require.NoError(t, err)
	var b kv.Batch
	b.Put(concurKey(ghost, "g"), rec)
	b.Put(runKey(ghost, 99), run)
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)

	groups, err := s.CI().ListConcurrency(ctx)
	require.NoError(t, err)
	for _, g := range groups {
		assert.Equal(t, repo, g.Repo)
	}
	assert.Len(t, groups, 2)
	ids, err := s.CI().Sweep(ctx, rekeyCreated.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, []int64{99}, ids)
	_, ok := s.db.Get(ctx, runKey(ghost, 99))
	assert.False(t, ok)
}
