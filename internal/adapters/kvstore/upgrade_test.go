// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
)

// putRawMany writes the values with ermite-kv directly, in one batch.
func putRawMany(t *testing.T, dir string, vals map[string][]byte) {
	t.Helper()
	ctx := context.Background()
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	var b kv.Batch
	for k, v := range vals {
		b.Put([]byte(k), v)
	}
	_, err = db.Apply(ctx, &b)
	require.NoError(t, err)
	require.NoError(t, db.Close(ctx))
}

// rawPrefix reads every value under prefix with ermite-kv directly.
func rawPrefix(t *testing.T, dir, prefix string) map[string][]byte {
	t.Helper()
	ctx := context.Background()
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	defer func() { _ = db.Close(ctx) }()
	out := map[string][]byte{}
	for key, item := range db.Snapshot(ctx).Prefix(ctx, []byte(prefix)) {
		out[string(key)] = append([]byte(nil), item.Value...)
	}
	return out
}

func rawRepoID(t *testing.T, dir, repo string) string {
	t.Helper()
	val, ok := rawGet(t, dir, "repo/"+repo)
	require.True(t, ok, repo)
	var pb storagepb.Repo
	require.NoError(t, proto.Unmarshal(val, &pb))
	require.NotEmpty(t, pb.GetId(), repo)
	return pb.GetId()
}

func TestUpgradeEndsAtCurrentSchema(t *testing.T) {
	ctx := t.Context()

	t.Run("from version 3", func(t *testing.T) {
		dir := t.TempDir()
		putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 3}))
		putRaw(t, dir, "repo/old", mustProto(t, &storagepb.Repo{Name: "old"}))
		h := domain.HashTokenSecret("lim")
		putRaw(t, dir, "token/lim", mustProto(t, &storagepb.Token{Id: "lim", Hash: h[:], Scopes: []string{"repo:read"}, Repos: []string{"old"}}))
		s := openStore(t, dir)
		require.NoError(t, s.Close(ctx))
		assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
		val, ok := rawGet(t, dir, "token/lim")
		require.True(t, ok)
		var pb storagepb.Token
		require.NoError(t, proto.Unmarshal(val, &pb))
		assert.Equal(t, []string{rawRepoID(t, dir, "old")}, pb.GetRepoIds())
		assert.Equal(t, []string{"old"}, pb.GetRepos(), "names kept for a schema 15 build")
	})

	t.Run("fresh install", func(t *testing.T) {
		dir := t.TempDir()
		s := openStore(t, dir)
		require.NoError(t, s.Close(ctx))
		assert.Equal(t, uint32(kvstore.SchemaVersion), readSchema(t, dir))
	})

	t.Run("store without a schema key", func(t *testing.T) {
		dir := t.TempDir()
		putRaw(t, dir, "repo/old", mustProto(t, &storagepb.Repo{Name: "old"}))
		s := openStore(t, dir)
		require.NoError(t, s.Close(ctx))
		assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
		rawRepoID(t, dir, "old")
	})
}

// A v14 store with name-limited tokens and job repository tokens upgrades to
// 16, then to the current schema: the tokens bind to the IDs that schema 15 backfilled, missing names are
// dropped, and the job token of a repository created again since is deleted.
func TestUpgradeFrom14BindsTokensToBackfilledIDs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	recreated := time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)
	vals := map[string][]byte{
		"meta/schema": mustProto(t, &storagepb.SchemaVersion{Version: 14}),
		"repo/alpha":  mustProto(t, &storagepb.Repo{Name: "alpha", CreatedAt: timestamppb.New(recreated.Add(-48 * time.Hour))}),
		"repo/beta":   mustProto(t, &storagepb.Repo{Name: "beta", CreatedAt: timestamppb.New(recreated)}),
	}
	limits := map[string][]string{"both": {"alpha", "beta"}, "partial": {"alpha", "gone"}, "dead": {"gone"}}
	for id, names := range limits {
		h := domain.HashTokenSecret(id)
		vals["token/"+id] = mustProto(t, &storagepb.Token{Id: id, Hash: h[:], Scopes: []string{"repo:read"}, Repos: names})
	}
	ciTokens := map[string]struct {
		repo string
		at   time.Time
	}{
		"live":  {"alpha", recreated},                // after alpha's creation: bound
		"gone":  {"gone", recreated},                 // repository deleted
		"stale": {"beta", recreated.Add(-time.Hour)}, // beta created again since
	}
	for id, ct := range ciTokens {
		h := domain.HashTokenSecret("ermitegh_" + id)
		vals["ghtoken/"+id] = mustProto(t, &storagepb.CIRepoToken{Id: id, Repo: ct.repo, Hash: h[:], RunId: 1, RunAttempt: 1, JobId: "1-0-0", CreatedAt: timestamppb.New(ct.at)})
		vals["ghtokenhash/"+h.String()] = []byte(id)
		vals[fmt.Sprintf("ghtokenjob/%020d/%010d/1-0-0/%s", 1, 1, id)] = []byte(id)
		vals["ghtokenrepo/"+ct.repo+"/"+id] = []byte(id)
	}
	putRawMany(t, dir, vals)

	s := openStore(t, dir)
	require.NoError(t, s.Close(ctx))
	assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
	alpha, beta := rawRepoID(t, dir, "alpha"), rawRepoID(t, dir, "beta")
	assert.NotEqual(t, alpha, beta)

	for id, want := range map[string][]string{"both": {alpha, beta}, "partial": {alpha}, "dead": nil} {
		val, ok := rawGet(t, dir, "token/"+id)
		require.True(t, ok, id)
		var pb storagepb.Token
		require.NoError(t, proto.Unmarshal(val, &pb))
		assert.Equal(t, want, pb.GetRepoIds(), id)
		assert.Equal(t, limits[id], pb.GetRepos(), id)
		assert.True(t, pb.GetReposRestricted(), id)
	}

	val, ok := rawGet(t, dir, "ghtoken/live")
	require.True(t, ok)
	var live storagepb.CIRepoToken
	require.NoError(t, proto.Unmarshal(val, &live))
	assert.Equal(t, alpha, live.GetRepoId())
	for _, id := range []string{"gone", "stale"} {
		h := domain.HashTokenSecret("ermitegh_" + id)
		for _, key := range []string{
			"ghtoken/" + id, "ghtokenhash/" + h.String(),
			fmt.Sprintf("ghtokenjob/%020d/%010d/1-0-0/%s", 1, 1, id),
			"ghtokenrepo/" + ciTokens[id].repo + "/" + id,
		} {
			_, ok := rawGet(t, dir, key)
			assert.False(t, ok, key)
		}
	}

	reopened := openStore(t, dir)
	tok, err := reopened.Tokens().Get(ctx, "partial")
	require.NoError(t, err)
	assert.Equal(t, []domain.RepoID{domain.RepoID(alpha)}, tok.RepoIDs)
	ci, err := reopened.CI().GetRepoToken(ctx, "live")
	require.NoError(t, err)
	assert.Equal(t, domain.RepoID(alpha), ci.RepoID)
}

// seedLargeV14 writes n repositories, n name-limited tokens and n job
// repository tokens (every tenth of a deleted repository) at schema 14.
func seedLargeV14(t *testing.T, dir string, n int) (size int) {
	t.Helper()
	at := time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)
	vals := map[string][]byte{"meta/schema": mustProto(t, &storagepb.SchemaVersion{Version: 14})}
	for i := range n {
		repo := fmt.Sprintf("repo-%05d", i)
		vals["repo/"+repo] = mustProto(t, &storagepb.Repo{Name: repo, Description: "a repository of the large upgrade test", CreatedAt: timestamppb.New(at)})
		id := fmt.Sprintf("tok-%05d", i)
		h := domain.HashTokenSecret(id)
		vals["token/"+id] = mustProto(t, &storagepb.Token{Id: id, Label: "large upgrade", Hash: h[:], Scopes: []string{"repo:read", "repo:write"}, Repos: []string{repo}})
		ciRepo := repo
		if i%10 == 0 {
			ciRepo = "deleted-" + repo
		}
		ci := fmt.Sprintf("ci-%05d", i)
		ch := domain.HashTokenSecret("ermitegh_" + ci)
		vals["ghtoken/"+ci] = mustProto(t, &storagepb.CIRepoToken{Id: ci, Repo: ciRepo, Hash: ch[:], RunId: int64(i + 1), RunAttempt: 1, JobId: "1-0-0", CreatedAt: timestamppb.New(at.Add(time.Hour))})
		vals["ghtokenhash/"+ch.String()] = []byte(ci)
		vals[fmt.Sprintf("ghtokenjob/%020d/%010d/1-0-0/%s", i+1, 1, ci)] = []byte(ci)
		vals["ghtokenrepo/"+ciRepo+"/"+ci] = []byte(ci)
	}
	for k, v := range vals {
		size += len(k) + len(v)
	}
	putRawMany(t, dir, vals)
	return size
}

// assertLargeUpgraded checks that every record of seedLargeV14 is converted.
func assertLargeUpgraded(t *testing.T, dir string, n int) {
	t.Helper()
	ids := map[string]string{}
	for key, val := range rawPrefix(t, dir, "repo/") {
		var pb storagepb.Repo
		require.NoError(t, proto.Unmarshal(val, &pb))
		require.NotEmpty(t, pb.GetId(), key)
		ids[pb.GetName()] = pb.GetId()
	}
	require.Len(t, ids, n)
	tokens := rawPrefix(t, dir, "token/tok-")
	require.Len(t, tokens, n)
	for key, val := range tokens {
		var pb storagepb.Token
		require.NoError(t, proto.Unmarshal(val, &pb))
		repo := "repo-" + key[len("token/tok-"):]
		require.Equal(t, []string{ids[repo]}, pb.GetRepoIds(), key)
		require.Equal(t, []string{repo}, pb.GetRepos(), key)
		require.True(t, pb.GetReposRestricted(), key)
	}
	ci := rawPrefix(t, dir, "ghtoken/")
	require.Len(t, ci, n-n/10, "the tokens of deleted repositories are gone")
	for key, val := range ci {
		var pb storagepb.CIRepoToken
		require.NoError(t, proto.Unmarshal(val, &pb))
		require.Equal(t, ids[pb.GetRepo()], pb.GetRepoId(), key)
	}
	assert.Len(t, rawPrefix(t, dir, "ghtokenhash/"), n-n/10)
	assert.Len(t, rawPrefix(t, dir, "ghtokenjob/"), n-n/10)
	assert.Len(t, rawPrefix(t, dir, "ghtokenrepo/"), n-n/10)
}

// The per-record rewrites of schemas 15 and 16 commit in chunks: a store
// larger than one batch upgrades.
func TestLargeStoreUpgradesInChunks(t *testing.T) {
	const n = 10000
	dir := t.TempDir()
	size := seedLargeV14(t, dir, n)
	const maxBatch = 512 << 10
	require.Greater(t, size, 4*maxBatch, "the rewrites do not fit one batch")
	t.Cleanup(kvstore.SetUpgradeLimitsForTest(maxBatch, 64<<10))

	s := openStore(t, dir)
	require.NoError(t, s.Close(t.Context()))
	assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
	assertLargeUpgraded(t, dir, n)
}

// A failure after some chunks were committed leaves the old schema; the next
// start skips the converted records and finishes the upgrade.
func TestChunkedUpgradeResumesAfterFailure(t *testing.T) {
	const n = 2000
	dir := t.TempDir()
	seedLargeV14(t, dir, n)
	putRaw(t, dir, "token/zz-corrupt", []byte{0xff})
	t.Cleanup(kvstore.SetUpgradeLimitsForTest(256<<10, 16<<10))

	_, err := kvstore.Open(t.Context(), dir)
	require.ErrorContains(t, err, "token/zz-corrupt")
	assert.Equal(t, uint32(15), readSchema(t, dir), "schema 15 is done, 16 is not")
	converted := 0
	for _, val := range rawPrefix(t, dir, "token/tok-") {
		var pb storagepb.Token
		require.NoError(t, proto.Unmarshal(val, &pb))
		require.NotEmpty(t, pb.GetRepos(), "a schema 15 build still limits every token")
		if pb.GetReposRestricted() {
			converted++
		}
	}
	assert.Positive(t, converted, "earlier chunks were committed")
	assert.Less(t, converted, n)

	h := domain.HashTokenSecret("zz-corrupt")
	putRaw(t, dir, "token/zz-corrupt", mustProto(t, &storagepb.Token{Id: "zz-corrupt", Hash: h[:], Scopes: []string{"repo:read"}}))
	s := openStore(t, dir)
	require.NoError(t, s.Close(t.Context()))
	assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
	assertLargeUpgraded(t, dir, n)
}
