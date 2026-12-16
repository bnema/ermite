// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"iter"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
)

func mustRepoName(t *testing.T, s string) domain.RepoName {
	t.Helper()
	n, err := domain.ParseRepoName(s)
	require.NoError(t, err)
	return n
}

func openInternal(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close(ctx) })
	return s
}

func TestRepoScopeKeys(t *testing.T) {
	sc := scopeOf("0123abcd")
	assert.Equal(t, "lang/@0123abcd", string(sc.key(languagesPrefix)))
	assert.Equal(t, "mr/@0123abcd/", sc.prefix(mrPrefix))
}

func TestRepoScopeOfResolvesTheNameIndex(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	n := mustRepoName(t, "proj")
	_, _, err := repoScopeOf(ctx, s.db.Snapshot(ctx), n)
	require.ErrorIs(t, err, domain.ErrNotFound)

	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: n, Visibility: domain.VisibilityPrivate}))
	sc, item, err := repoScopeOf(ctx, s.db.Snapshot(ctx), n)
	require.NoError(t, err)
	assert.Equal(t, scopeOf(id), sc)
	cur, ok := s.db.Get(ctx, repoKey(n))
	require.True(t, ok)
	assert.Equal(t, cur.Version, item.Version, "the index item is returned for guards")

	_, _, err = repoScopeOf(ctx, s.db.Snapshot(ctx), mustRepoName(t, "pro"))
	assert.ErrorIs(t, err, domain.ErrNotFound, "a name that only prefixes another is not found")
}

// A name never contains the scope marker, so a repository named like the ID
// of another one cannot share its keys.
func TestRepoScopeNeverEqualsAName(t *testing.T) {
	id := domain.NewRepoID()
	_, err := domain.ParseRepoName(string(scopeOf(id)))
	assert.ErrorIs(t, err, domain.ErrInvalidName)
}

func TestRekeyKeysStopsAtTheNameBoundary(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	var b kv.Batch
	for _, k := range []string{"x/proj", "x/proj/1", "x/proj/a/b", "x/proj-2/1", "x/proj.x", "x/projx/1", "x/pro/1"} {
		b.Put([]byte(k), []byte(k))
	}
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)
	var got []string
	for k := range rekeyKeys(ctx, s.db.Snapshot(ctx), "x/", mustRepoName(t, "proj")) {
		got = append(got, string(k))
	}
	assert.Equal(t, []string{"x/proj", "x/proj/1", "x/proj/a/b"}, got)

	sc := scopeOf("id1")
	k, err := rekeyedKey([]byte("x/proj/a/b"), "x/", mustRepoName(t, "proj"), sc)
	require.NoError(t, err)
	assert.Equal(t, "x/@id1/a/b", string(k))
	k, err = rekeyedKey([]byte("x/proj"), "x/", mustRepoName(t, "proj"), sc)
	require.NoError(t, err)
	assert.Equal(t, "x/@id1", string(k))
	_, err = rekeyedKey([]byte("x/proj-2/1"), "x/", mustRepoName(t, "proj"), sc)
	assert.Error(t, err)
}

// SchemaVersion leaves schemaTokenRepoIDs only with the re-key: dormant while
// no family is registered, then always the final schemaRekeyed.
func TestRekeyRegistryMatchesSchema(t *testing.T) {
	if len(rekeyFamilies) == 0 {
		assert.Equal(t, schemaTokenRepoIDs, SchemaVersion)
		return
	}
	assert.Equal(t, schemaRekeyed, SchemaVersion)
}

func readSchemaInternal(t *testing.T, s *Store) (uint32, kv.Item) {
	t.Helper()
	item, ok := s.db.Get(context.Background(), []byte(schemaKey))
	require.True(t, ok)
	var sv storagepb.SchemaVersion
	require.NoError(t, proto.Unmarshal(item.Value, &sv))
	return sv.GetVersion(), item
}

// The mechanics of the re-key, with a family registered for the test only:
// chunks, name boundaries, the schema steps and a resume after a crash.
func TestRekeyReposMovesRegisteredFamilies(t *testing.T) {
	ctx := context.Background()
	restore := rekeyFamilies
	t.Cleanup(func() { rekeyFamilies = restore })
	rekeyFamilies = []rekeyFamily{prefixFamily("test", "tx/", "ty/")}
	oldChunk := upgradeChunkBytes
	upgradeChunkBytes = 64 // a few keys per chunk
	t.Cleanup(func() { upgradeChunkBytes = oldChunk })

	s := openInternal(t)
	ids := map[string]domain.RepoID{}
	for _, n := range []string{"proj", "proj-2"} {
		ids[n] = domain.NewRepoID()
		require.NoError(t, s.Create(ctx, domain.Repo{ID: ids[n], Name: mustRepoName(t, n), Visibility: domain.VisibilityPrivate}))
	}
	var b kv.Batch
	for _, k := range []string{"tx/proj", "ty/proj/1", "ty/proj/2", "ty/proj-2/1", "tz/proj/1"} {
		b.Put([]byte(k), []byte("v:"+k))
	}
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)

	// A crash after the bump and one moved key: the next run resumes at 17.
	v, item := readSchemaInternal(t, s)
	require.Equal(t, uint32(schemaTokenRepoIDs), v)
	b.Reset()
	b.RequireVersion([]byte(schemaKey), item.Version)
	b.Put([]byte(schemaKey), mustMarshal(&storagepb.SchemaVersion{Version: schemaRekeyStarted}))
	b.Put([]byte("tx/"+string(scopeOf(ids["proj"]))), []byte("v:tx/proj"))
	b.Delete([]byte("tx/proj"))
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)

	v, item = readSchemaInternal(t, s)
	require.NoError(t, s.rekeyRepos(ctx, item, v))

	v, _ = readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaRekeyed), v)
	got := map[string]string{}
	for _, p := range []string{"tx/", "ty/", "tz/"} {
		for k, it := range s.db.Snapshot(ctx).Prefix(ctx, []byte(p)) {
			got[string(k)] = string(it.Value)
		}
	}
	p, p2 := string(scopeOf(ids["proj"])), string(scopeOf(ids["proj-2"]))
	assert.Equal(t, map[string]string{
		"tx/" + p:         "v:tx/proj",
		"ty/" + p + "/1":  "v:ty/proj/1",
		"ty/" + p + "/2":  "v:ty/proj/2",
		"ty/" + p2 + "/1": "v:ty/proj-2/1",
		"tz/proj/1":       "v:tz/proj/1", // not a registered prefix: stays
	}, got)
}

// A fresh store is initialized at schemaTokenRepoIDs, its keys by name, and
// the re-key takes it from there to schemaRekeyed.
func TestRekeyReposFromAFreshStore(t *testing.T) {
	ctx := context.Background()
	restore := rekeyFamilies
	t.Cleanup(func() { rekeyFamilies = restore })
	rekeyFamilies = []rekeyFamily{prefixFamily("test", "tx/")}
	s := openInternal(t)
	v, item := readSchemaInternal(t, s)
	require.Equal(t, uint32(schemaTokenRepoIDs), v, "SchemaVersion is still 16: Open does not run the re-key")
	require.NoError(t, s.rekeyRepos(ctx, item, v))
	v, _ = readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaRekeyed), v)
}

// rekeyConflictStore opens a store with one registered test family and the
// repository proj holding tx/proj/1, at schemaTokenRepoIDs.
func rekeyConflictStore(t *testing.T) (*Store, repoScope) {
	t.Helper()
	ctx := context.Background()
	restore := rekeyFamilies
	t.Cleanup(func() { rekeyFamilies = restore })
	rekeyFamilies = []rekeyFamily{prefixFamily("test", "tx/")}
	s := openInternal(t)
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: mustRepoName(t, "proj"), Visibility: domain.VisibilityPrivate}))
	var b kv.Batch
	b.Put([]byte("tx/proj/1"), []byte("src"))
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)
	return s, scopeOf(id)
}

func rawValue(t *testing.T, s *Store, key string) (string, bool) {
	t.Helper()
	item, ok := s.db.Get(context.Background(), []byte(key))
	return string(item.Value), ok
}

// A destination that already holds a key stops the re-key: neither value is
// touched and the schema stays at schemaRekeyStarted. Once the conflict is
// gone, the re-key runs again to the end.
func TestRekeyReposStopsOnATakenDestination(t *testing.T) {
	ctx := context.Background()
	s, sc := rekeyConflictStore(t)
	dst := "tx/" + string(sc) + "/1"
	var b kv.Batch
	b.Put([]byte(dst), []byte("squatter"))
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)

	v, item := readSchemaInternal(t, s)
	err = s.rekeyRepos(ctx, item, v)
	require.ErrorContains(t, err, "already exists")
	v, item = readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaRekeyStarted), v)
	got, ok := rawValue(t, s, "tx/proj/1")
	assert.True(t, ok)
	assert.Equal(t, "src", got)
	got, _ = rawValue(t, s, dst)
	assert.Equal(t, "squatter", got)

	b.Reset()
	b.Delete([]byte(dst))
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)
	require.NoError(t, s.rekeyRepos(ctx, item, v))
	v, _ = readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaRekeyed), v)
	_, ok = rawValue(t, s, "tx/proj/1")
	assert.False(t, ok)
	got, _ = rawValue(t, s, dst)
	assert.Equal(t, "src", got)
}

// A source written after the snapshot fails its chunk with kv.ErrConflict:
// the new value stays at the source, nothing reaches the destination and the
// schema stays at schemaRekeyStarted. The next run moves the new value.
func TestRekeyReposStopsOnAStaleSource(t *testing.T) {
	ctx := context.Background()
	s, sc := rekeyConflictStore(t)
	dst := "tx/" + string(sc) + "/1"
	// The family rewrites its source once, after rekeyRepos took its snapshot
	// and before it yields the first record from it.
	plain := rekeyFamilies[0]
	writes := 0
	race := plain
	race.keys = func(ctx context.Context, snap *kv.Snapshot, name domain.RepoName) iter.Seq2[[]byte, kv.Item] {
		if writes == 0 {
			writes++
			var b kv.Batch
			b.Put([]byte("tx/proj/1"), []byte("newer"))
			_, err := s.db.Apply(ctx, &b)
			require.NoError(t, err)
		}
		return plain.keys(ctx, snap, name)
	}
	rekeyFamilies = []rekeyFamily{race}

	v, item := readSchemaInternal(t, s)
	err := s.rekeyRepos(ctx, item, v)
	require.ErrorIs(t, err, kv.ErrConflict)
	v, item = readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaRekeyStarted), v)
	got, _ := rawValue(t, s, "tx/proj/1")
	assert.Equal(t, "newer", got)
	_, ok := rawValue(t, s, dst)
	assert.False(t, ok)

	require.NoError(t, s.rekeyRepos(ctx, item, v))
	v, _ = readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaRekeyed), v)
	got, _ = rawValue(t, s, dst)
	assert.Equal(t, "newer", got)
}

func TestRekeyReposRefusesAnEmptyRegistry(t *testing.T) {
	restore := rekeyFamilies
	t.Cleanup(func() { rekeyFamilies = restore })
	rekeyFamilies = nil
	s := openInternal(t)
	v, item := readSchemaInternal(t, s)
	require.Error(t, s.rekeyRepos(context.Background(), item, v))
	v, _ = readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaTokenRepoIDs), v, "nothing is written")
}
