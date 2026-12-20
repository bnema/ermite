// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"strings"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// repoDataPrefixes are the prefixes of the mirror, dependencies, languages
// and traffic families.
func repoDataPrefixes(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, f := range rekeyFamilies {
		switch f.name {
		case "mirror", "dependencies", "languages", "traffic":
			out = append(out, f.prefixes...)
		}
	}
	require.Len(t, out, 8)
	return out
}

// repoDataRef is the dependency fillRepoData ignores.
var repoDataRef = domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "a/b", Version: "v1.0.0"}

// fillRepoData stores, through the writers, a key of every prefix of
// repoDataPrefixes for the repository; the values name it, so that a key
// read back under the wrong repository shows.
func fillRepoData(t *testing.T, s *Store, repo domain.RepoName) {
	t.Helper()
	ctx := context.Background()
	at := rekeyCreated
	url := "git@example.org:" + repo.String()
	id := scopeOfRepo(t, s, repo).id()
	require.NoError(t, s.PutRepoConfig(ctx, repo, id, domain.MirrorRepoConfig{Repo: repo, URL: url, UpdatedAt: at}))
	require.NoError(t, s.PutStatus(ctx, repo, id, domain.MirrorStatus{Repo: repo, State: domain.MirrorFailing, Class: domain.MirrorClassTransient, Reason: repo.String(), UpdatedAt: at}))
	require.NoError(t, s.PutSnapshot(ctx, repo, id, domain.MirrorSnapshot{URL: url, At: at}))
	d := s.Deps()
	_, err := d.MutateForRepo(ctx, repo, id, func(x *domain.RepoDeps) (bool, error) { x.Base().Branch = repo.String(); return true, nil })
	require.NoError(t, err)
	require.NoError(t, d.IgnoreForRepo(ctx, repo, id, []domain.DepRef{repoDataRef}))
	commit, err := domain.ParseObjectID(strings.Repeat("c", 40))
	require.NoError(t, err)
	require.NoError(t, s.Languages().Put(ctx, scopeOfRepo(t, s, repo).id(), domain.RepoLanguages{
		Repo: repo, RepoCreatedAt: at, Commit: commit, Version: domain.LanguagesVersion, ComputedAt: at,
		Languages: []domain.LanguageBytes{{Name: repo.String(), Bytes: 1}},
	}))
	require.NoError(t, s.Traffic().Record(ctx, []domain.TrafficHit{{Repo: repo, Kind: domain.TrafficView, At: at.Add(time.Hour), ReferrerDomain: repo.String() + ".test"}}))
}

// A schema 16 store, the mirror, dependency, language and traffic keys of
// proj and proj-2 by name, opens re-keyed: every key is back under its scope
// with its value unchanged, none is left under a name, the adapters read
// everything back, and the scans over every repository name each record
// after its repository. Delete then removes proj's keys by scope only.
func TestRekeyMovesRepoData(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	require.NoError(t, err)
	repos := []domain.RepoName{mustRepoName(t, "proj"), mustRepoName(t, "proj-2")}
	for _, r := range repos {
		require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: r, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
		fillRepoData(t, s, r)
	}
	scoped := unrekeyPrefixes(t, s, repoDataPrefixes(t))
	for _, k := range []string{
		"mirror/repo/proj", "mirror/state/proj-2", "mirror/snapshot/proj", "dpend/proj-2", "dign/proj/",
		"lang/proj-2", "traffic/u/proj/", "traffic/a/proj-2/",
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
	for _, p := range repoDataPrefixes(t) {
		for key, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte(p)) {
			got[string(key)] = string(item.Value)
			assert.True(t, strings.HasPrefix(string(key), p+repoScopeMarker), "key %q is still under a name", key)
		}
	}
	assert.Equal(t, scoped, got, "every key moved back to its scope, its value unchanged")

	for _, r := range repos {
		cfg, err := s.GetRepoConfig(ctx, scopeOfRepo(t, s, r).id())
		require.NoError(t, err)
		assert.Equal(t, "git@example.org:"+r.String(), cfg.URL)
		st, err := s.GetStatus(ctx, scopeOfRepo(t, s, r).id())
		require.NoError(t, err)
		assert.Equal(t, r.String(), st.Reason)
		snap, err := s.GetSnapshot(ctx, scopeOfRepo(t, s, r).id())
		require.NoError(t, err)
		assert.Equal(t, cfg.URL, snap.URL)
		deps, err := s.Deps().Get(ctx, scopeOfRepo(t, s, r).id())
		require.NoError(t, err)
		assert.Equal(t, r.String(), deps.Base().Branch)
		ignored, err := s.Deps().IsIgnored(ctx, scopeOfRepo(t, s, r).id(), repoDataRef)
		require.NoError(t, err)
		assert.True(t, ignored)
		langs, ok, err := s.Languages().Get(ctx, scopeOfRepo(t, s, r).id())
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, r.String(), langs.Languages[0].Name)
		days, err := s.Traffic().Daily(ctx, scopeOfRepo(t, s, r).id(), rekeyCreated.Add(-24*time.Hour), rekeyCreated.Add(24*time.Hour))
		require.NoError(t, err)
		require.Len(t, days, 1)
		assert.Equal(t, map[string]uint64{r.String() + ".test": 1}, days[0].Referrers)
	}

	// The scans over every repository name the repository of each record.
	configs, err := s.ListRepoConfigs(ctx)
	require.NoError(t, err)
	var names []string
	for _, c := range configs {
		names = append(names, c.Repo.String()+" "+c.URL)
	}
	assert.Equal(t, []string{"proj git@example.org:proj", "proj-2 git@example.org:proj-2"}, names)
	statuses, err := s.ListStatus(ctx)
	require.NoError(t, err)
	names = nil
	for _, st := range statuses {
		names = append(names, st.Repo.String()+" "+st.Reason)
	}
	assert.Equal(t, []string{"proj proj", "proj-2 proj-2"}, names)
	deps, err := s.Deps().List(ctx)
	require.NoError(t, err)
	names = nil
	for _, d := range deps {
		names = append(names, d.Repo.String()+" "+d.Base().Branch)
	}
	assert.Equal(t, []string{"proj proj", "proj-2 proj-2"}, names)
	rows, err := s.Traffic().Summaries(ctx, rekeyCreated.Add(-24*time.Hour), rekeyCreated.Add(24*time.Hour))
	require.NoError(t, err)
	names = nil
	for _, row := range rows {
		for host := range row.Referrers {
			names = append(names, row.Repo.String()+" "+host)
		}
	}
	assert.Equal(t, []string{"proj proj.test", "proj-2 proj-2.test"}, names)

	// Delete removes every key of proj by its scope, and leaves proj-2's.
	gone, kept := scopeOfRepo(t, s, repos[0]), scopeOfRepo(t, s, repos[1])
	before := map[string]bool{}
	for _, p := range repoDataPrefixes(t) {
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

// The scans over every repository skip the keys of an ID that no repository
// has, and the reads of a repository created again under a name see none of
// the keys of the one deleted before it.
func TestRepoDataScansSkipAnUnknownID(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, "proj")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	fillRepoData(t, s, repo)
	old := scopeOfRepo(t, s, repo)
	ghost := scopeOf(domain.NewRepoID())
	// The keys of proj, copied under an ID no repository has.
	var b kv.Batch
	for _, p := range repoDataPrefixes(t) {
		for key, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte(p)) {
			b.Put([]byte(strings.Replace(string(key), string(old), string(ghost), 1)), item.Value)
		}
	}
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)

	configs, err := s.ListRepoConfigs(ctx)
	require.NoError(t, err)
	assert.Len(t, configs, 1)
	statuses, err := s.ListStatus(ctx)
	require.NoError(t, err)
	assert.Len(t, statuses, 1)
	deps, err := s.Deps().List(ctx)
	require.NoError(t, err)
	assert.Len(t, deps, 1)
	rows, err := s.Traffic().Summaries(ctx, rekeyCreated.Add(-24*time.Hour), rekeyCreated.Add(24*time.Hour))
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, uint64(1), rows[0].Views)

	// Created again under the name, the repository reads nothing of the
	// ghost's or of the first one's keys.
	var drop kv.Batch
	drop.Delete(repoKey(repo))
	_, err = s.db.Apply(ctx, &drop)
	require.NoError(t, err)
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPrivate, CreatedAt: rekeyCreated}))
	_, err = s.GetRepoConfig(ctx, scopeOfRepo(t, s, repo).id())
	require.ErrorIs(t, err, domain.ErrNotFound)
	rd, err := s.Deps().Get(ctx, scopeOfRepo(t, s, repo).id())
	require.NoError(t, err)
	assert.Empty(t, rd.Base().Branch)
	_, ok, err := s.Languages().Get(ctx, scopeOfRepo(t, s, repo).id())
	require.NoError(t, err)
	assert.False(t, ok)
	days, err := s.Traffic().Daily(ctx, scopeOfRepo(t, s, repo).id(), rekeyCreated.Add(-24*time.Hour), rekeyCreated.Add(24*time.Hour))
	require.NoError(t, err)
	assert.Empty(t, days)
	configs, err = s.ListRepoConfigs(ctx)
	require.NoError(t, err)
	assert.Empty(t, configs)
}
