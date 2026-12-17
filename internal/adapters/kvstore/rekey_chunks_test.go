// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"strings"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
)

// rekeySizedStore opens a store at schemaTokenRepoIDs, with ermite-kv's batch
// limit lowered to maxBatch and the upgrade chunk budget to chunk, one test
// family tx/ and the repository proj holding values under it.
func rekeySizedStore(t *testing.T, maxBatch, chunk int, values map[string]int) (*Store, repoScope) {
	t.Helper()
	ctx := context.Background()
	restore := rekeyFamilies
	t.Cleanup(func() { rekeyFamilies = restore })
	rekeyFamilies = []rekeyFamily{prefixFamily("test", "tx/")}
	oldOpts, oldChunk := kvOptions, upgradeChunkBytes
	t.Cleanup(func() { kvOptions, upgradeChunkBytes = oldOpts, oldChunk })
	if maxBatch > 0 {
		kvOptions = kv.Options{MaxBatchBytes: maxBatch}
	}
	upgradeChunkBytes = chunk

	s := openAtTokenRepoIDs(t)
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: mustRepoName(t, "proj"), Visibility: domain.VisibilityPrivate}))
	for k, n := range values {
		var b kv.Batch
		b.Put([]byte(k), []byte(strings.Repeat("v", n)))
		_, err := s.db.Apply(ctx, &b)
		require.NoError(t, err)
	}
	return s, scopeOf(id)
}

// A move that would take a partly filled chunk over the budget goes to the
// next chunk: no chunk crosses the budget with more than one move, so a move
// that fits a batch alone always commits, whatever the chunk held before. The
// chunk here holds small moves, then a move close to the batch limit, which
// would not have fitted in the same batch.
func TestRekeyFlushesAChunkBeforeALargeMove(t *testing.T) {
	ctx := context.Background()
	const maxBatch = 4 << 10
	s, sc := rekeySizedStore(t, maxBatch, 2<<10, map[string]int{
		"tx/proj/1": 1500, "tx/proj/2": 3500, // 1 then 2: the large one second
	})
	v, item := readSchemaInternal(t, s)
	require.NoError(t, s.rekeyRepos(ctx, item, v))
	v, _ = readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaRekeyed), v)
	for _, rest := range []string{"/1", "/2"} {
		_, ok := rawValue(t, s, "tx/"+string(sc)+rest)
		assert.True(t, ok, "tx/proj%s moved", rest)
		_, ok = rawValue(t, s, "tx/proj"+rest)
		assert.False(t, ok, "tx/proj%s left", rest)
	}
}

// A move that cannot fit one batch is refused before the re-key starts: Open
// fails, the schema stays at schemaTokenRepoIDs, readable by the build the
// store came from, and nothing moves. The error names the key and the sizes.
// The value was written under a larger batch limit than the one of this Open.
func TestRekeyPreflightRefusesAMoveOverTheBatchLimit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	require.NoError(t, err)
	repo := mustRepoName(t, "proj")
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: repo, Visibility: domain.VisibilityPrivate}))
	var b kv.Batch
	b.Put([]byte(schemaKey), mustMarshal(&storagepb.SchemaVersion{Version: schemaTokenRepoIDs}))
	b.Put([]byte(mrPrefix+"proj/1"), []byte("small"))
	b.Put([]byte(languagesPrefix+"proj"), []byte(strings.Repeat("v", 5000)))
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)
	require.NoError(t, s.Close(ctx))

	oldOpts := kvOptions
	t.Cleanup(func() { kvOptions = oldOpts })
	kvOptions = kv.Options{MaxBatchBytes: 4 << 10}
	_, err = Open(ctx, dir)
	require.Error(t, err)
	assert.ErrorContains(t, err, languagesPrefix+"proj")
	assert.ErrorContains(t, err, "value 5000 bytes")
	assert.ErrorContains(t, err, "4096 bytes")

	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close(ctx) })
	item, ok := db.Get(ctx, []byte(schemaKey))
	require.True(t, ok)
	var sv storagepb.SchemaVersion
	require.NoError(t, proto.Unmarshal(item.Value, &sv))
	assert.Equal(t, uint32(schemaTokenRepoIDs), sv.GetVersion(), "the schema does not move")
	for _, k := range []string{mrPrefix + "proj/1", languagesPrefix + "proj"} {
		_, ok := db.Get(ctx, []byte(k))
		assert.True(t, ok, "%s stays under the name", k)
	}
	_, ok = db.Get(ctx, []byte(mrPrefix+string(scopeOf(id))+"/1"))
	assert.False(t, ok, "nothing moves")
}

// A destination key over ermite-kv's key limit is refused the same way, from
// a name short enough as a source (the scope is longer than the name).
func TestRekeyPreflightRefusesADestinationOverTheKeyLimit(t *testing.T) {
	ctx := context.Background()
	s, _ := rekeySizedStore(t, 0, upgradeChunkBytes, nil)
	rest := strings.Repeat("k", rekeyMaxKey-len("tx/proj/"))
	var b kv.Batch
	b.Put([]byte("tx/proj/"+rest), []byte("v"))
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)

	v, item := readSchemaInternal(t, s)
	err = s.rekeyRepos(ctx, item, v)
	require.Error(t, err)
	assert.ErrorContains(t, err, "destination key is")
	v, _ = readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaTokenRepoIDs), v, "the schema does not move")
}

// A chunk budget above ermite-kv's batch limit is cut to that limit: two
// moves that each fit a batch, but not together, go to two chunks, so the
// re-key completes instead of failing on an oversized batch.
func TestRekeyChunkBudgetStaysUnderTheBatchLimit(t *testing.T) {
	ctx := context.Background()
	const maxBatch = 4 << 10
	s, sc := rekeySizedStore(t, maxBatch, 64<<10, map[string]int{
		"tx/proj/1": 2500, "tx/proj/2": 2500,
	})
	v, item := readSchemaInternal(t, s)
	require.NoError(t, s.rekeyRepos(ctx, item, v))
	v, _ = readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaRekeyed), v)
	for _, rest := range []string{"/1", "/2"} {
		_, ok := rawValue(t, s, "tx/"+string(sc)+rest)
		assert.True(t, ok, "tx/proj%s moved", rest)
	}
}
