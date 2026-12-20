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
	got := map[string]string{}
	f := prefixFamily("test", "x/")
	for m := range f.moves(ctx, s.db.Snapshot(ctx), mustRepoName(t, "proj"), scopeOf("id1")) {
		got[string(m.src)] = string(m.dst)
	}
	assert.Equal(t, map[string]string{"x/proj": "x/@id1", "x/proj/1": "x/@id1/1", "x/proj/a/b": "x/@id1/a/b"}, got)
}

// A family declared in repoDataFamilies is looked up by its shape only: a
// key alone under a nested prefix, or nested under an alone one, is not a
// key of the family and does not move.
func TestRekeyMovesFollowTheDeclaredShape(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	var b kv.Batch
	for _, k := range []string{seqPrefix + "proj", seqPrefix + "proj/x", mrPrefix + "proj", mrPrefix + "proj/1"} {
		b.Put([]byte(k), []byte(k))
	}
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)
	got := map[string]string{}
	f := prefixFamily("test", seqPrefix, mrPrefix)
	for m := range f.moves(ctx, s.db.Snapshot(ctx), mustRepoName(t, "proj"), scopeOf("id1")) {
		got[string(m.src)] = string(m.dst)
	}
	assert.Equal(t, map[string]string{seqPrefix + "proj": seqPrefix + "@id1", mrPrefix + "proj/1": mrPrefix + "@id1/1"}, got)
}

// The re-key is registered, and the move of the Git directories follows it:
// SchemaVersion is the schema written once they moved.
func TestRekeyRegistryMatchesSchema(t *testing.T) {
	assert.NotEmpty(t, rekeyFamilies)
	assert.Equal(t, schemaRekeyed+1, schemaDirsPending)
	assert.Equal(t, schemaDirsMoved, SchemaVersion)
}

func readSchemaInternal(t *testing.T, s *Store) (uint32, kv.Item) {
	t.Helper()
	item, ok := s.db.Get(context.Background(), []byte(schemaKey))
	require.True(t, ok)
	var sv storagepb.SchemaVersion
	require.NoError(t, proto.Unmarshal(item.Value, &sv))
	return sv.GetVersion(), item
}

// openAtTokenRepoIDs opens a fresh store and sets its schema back to
// schemaTokenRepoIDs, where the re-key starts.
func openAtTokenRepoIDs(t *testing.T) *Store {
	t.Helper()
	s := openInternal(t)
	var b kv.Batch
	b.Put([]byte(schemaKey), mustMarshal(&storagepb.SchemaVersion{Version: schemaTokenRepoIDs}))
	_, err := s.db.Apply(context.Background(), &b)
	require.NoError(t, err)
	return s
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

	s := openAtTokenRepoIDs(t)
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

// A brand-new store has nothing to move: it is initialized at schemaDirsMoved
// directly, and its keys and directories are by ID from the start.
func TestFreshStoreStartsRekeyed(t *testing.T) {
	s := openInternal(t)
	v, _ := readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaDirsMoved), v)
}

// A store without a schema key but with repositories is initialized at
// schemaTokenRepoIDs, its keys by name, and the re-key takes it from there to
// schemaRekeyed, then schemaDirsPending, in the same Open.
func TestStoreWithoutSchemaKeyIsRekeyed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	var b kv.Batch
	b.Put(repoKey(mustRepoName(t, "old")), mustMarshal(&storagepb.Repo{Name: "old"}))
	b.Put([]byte("mrseq/old"), mustMarshal(&storagepb.Sequence{Last: 3}))
	_, err = db.Apply(ctx, &b)
	require.NoError(t, err)
	require.NoError(t, db.Close(ctx))

	s, err := Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close(ctx) })
	v, _ := readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaDirsPending), v)
	sc, _, err := repoScopeOf(ctx, s.db.Snapshot(ctx), mustRepoName(t, "old"))
	require.NoError(t, err)
	_, ok := s.db.Get(ctx, []byte("mrseq/old"))
	assert.False(t, ok)
	_, ok = s.db.Get(ctx, seqKey(sc))
	assert.True(t, ok)
}

// rekeyConflictStore opens a store with one registered test family and the
// repository proj holding tx/proj/1, at schemaTokenRepoIDs.
func rekeyConflictStore(t *testing.T) (*Store, repoScope) {
	t.Helper()
	ctx := context.Background()
	restore := rekeyFamilies
	t.Cleanup(func() { rekeyFamilies = restore })
	rekeyFamilies = []rekeyFamily{prefixFamily("test", "tx/")}
	s := openAtTokenRepoIDs(t)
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
	// The family rewrites its source once, after rekeyRepos took the
	// snapshot it moves from and before it yields the first record from it:
	// on its second listing, the first being the preflight's.
	plain := rekeyFamilies[0]
	listings := 0
	race := plain
	race.moves = func(ctx context.Context, snap *kv.Snapshot, name domain.RepoName, sc repoScope) iter.Seq2[rekeyMove, kv.Item] {
		if listings++; listings == 2 {
			var b kv.Batch
			b.Put([]byte("tx/proj/1"), []byte("newer"))
			_, err := s.db.Apply(ctx, &b)
			require.NoError(t, err)
		}
		return plain.moves(ctx, snap, name, sc)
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
	s := openAtTokenRepoIDs(t)
	v, item := readSchemaInternal(t, s)
	require.Error(t, s.rekeyRepos(context.Background(), item, v))
	v, _ = readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaTokenRepoIDs), v, "nothing is written")
}
