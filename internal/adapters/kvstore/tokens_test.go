// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
)

func newToken(t *testing.T, id, secret string) domain.Token {
	t.Helper()
	return domain.Token{
		ID:        id,
		Label:     "label " + id,
		Hash:      domain.HashTokenSecret(secret),
		Scopes:    []domain.Scope{domain.ScopeRepoRead, domain.ScopeRepoWrite},
		ExpiresAt: created.Add(24 * time.Hour),
		CreatedAt: created,
	}
}

func TestTokensRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	ts := s.Tokens()

	tok := newToken(t, "t1", "secret-1")
	require.NoError(t, ts.Create(ctx, tok))

	got, err := ts.FindByHash(ctx, tok.Hash)
	require.NoError(t, err)
	assert.Equal(t, tok, got)

	_, err = ts.FindByHash(ctx, domain.HashTokenSecret("other"))
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// Minimal token: no repos, no expiry.
	min := domain.Token{ID: "t2", Hash: domain.HashTokenSecret("secret-2"), Scopes: []domain.Scope{domain.ScopeRepoRead}, CreatedAt: created.Add(time.Minute)}
	require.NoError(t, ts.Create(ctx, min))
	got, err = ts.FindByHash(ctx, min.Hash)
	require.NoError(t, err)
	assert.Empty(t, got.Repos)
	assert.True(t, got.ExpiresAt.IsZero())
	assert.True(t, got.LastUsedAt.IsZero())

	list, err := ts.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "t1", list[0].ID)
	assert.Equal(t, "t2", list[1].ID)
}

func TestTokensCreateRejects(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	ts := s.Tokens()
	require.NoError(t, ts.Create(ctx, newToken(t, "t1", "s1")))

	assert.ErrorIs(t, ts.Create(ctx, newToken(t, "t1", "other")), domain.ErrAlreadyExists, "same id")
	assert.ErrorIs(t, ts.Create(ctx, newToken(t, "t9", "s1")), domain.ErrAlreadyExists, "same hash")

	// A failed create leaves no half-written index.
	_, err := ts.FindByHash(ctx, domain.HashTokenSecret("other"))
	assert.ErrorIs(t, err, domain.ErrNotFound)
	list, err := ts.List(ctx)
	require.NoError(t, err)
	assert.Len(t, list, 1)

	bad := newToken(t, "t3", "s3")
	bad.Scopes = nil
	assert.ErrorIs(t, ts.Create(ctx, bad), domain.ErrInvalidToken)
	bad = newToken(t, "t3", "s3")
	bad.Scopes = []domain.Scope{"nope"}
	assert.ErrorIs(t, ts.Create(ctx, bad), domain.ErrInvalidScope)
	bad = newToken(t, "a/b", "s3")
	assert.ErrorIs(t, ts.Create(ctx, bad), domain.ErrInvalidToken)
	bad = newToken(t, "", "s3")
	assert.ErrorIs(t, ts.Create(ctx, bad), domain.ErrInvalidToken)
}

func TestTokensRevokeKeepsIndexConsistent(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openStore(t, dir)
	ts := s.Tokens()
	a, b := newToken(t, "a", "sa"), newToken(t, "b", "sb")
	require.NoError(t, ts.Create(ctx, a))
	require.NoError(t, ts.Create(ctx, b))

	require.NoError(t, ts.Revoke(ctx, "a"))
	_, err := ts.FindByHash(ctx, a.Hash)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	got, err := ts.FindByHash(ctx, b.Hash)
	require.NoError(t, err)
	assert.Equal(t, "b", got.ID)
	assert.ErrorIs(t, ts.Revoke(ctx, "a"), domain.ErrNotFound)
	assert.ErrorIs(t, ts.Revoke(ctx, "../x"), domain.ErrNotFound)

	// The hash of a revoked token can be used again, and the index survives a restart.
	require.NoError(t, ts.Create(ctx, newToken(t, "c", "sa")))
	require.NoError(t, s.Close(ctx))
	s2 := openStore(t, dir)
	got, err = s2.Tokens().FindByHash(ctx, a.Hash)
	require.NoError(t, err)
	assert.Equal(t, "c", got.ID)
	list, err := s2.Tokens().List(ctx)
	require.NoError(t, err)
	assert.Len(t, list, 2)
}

func TestTokensGet(t *testing.T) {
	ctx := context.Background()
	ts := openStore(t, t.TempDir()).Tokens()
	tok := newToken(t, "t1", "s1")
	require.NoError(t, ts.Create(ctx, tok))

	got, err := ts.Get(ctx, "t1")
	require.NoError(t, err)
	assert.Equal(t, tok, got)

	for _, id := range []string{"gone", "", "../t1"} {
		_, err = ts.Get(ctx, id)
		assert.ErrorIs(t, err, domain.ErrNotFound, id)
	}
	require.NoError(t, ts.Revoke(ctx, "t1"))
	_, err = ts.Get(ctx, "t1")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestTokensTouch(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	ts := s.Tokens()
	tok := newToken(t, "t1", "s1")
	require.NoError(t, ts.Create(ctx, tok))

	at := created.Add(time.Hour)
	require.NoError(t, ts.Touch(ctx, "t1", at))
	got, err := ts.FindByHash(ctx, tok.Hash)
	require.NoError(t, err)
	assert.True(t, at.Equal(got.LastUsedAt))

	// An older time does not move it back.
	require.NoError(t, ts.Touch(ctx, "t1", created))
	got, err = ts.FindByHash(ctx, tok.Hash)
	require.NoError(t, err)
	assert.True(t, at.Equal(got.LastUsedAt))

	assert.ErrorIs(t, ts.Touch(ctx, "gone", at), domain.ErrNotFound)

	// Everything else is untouched.
	got.LastUsedAt = time.Time{}
	assert.Equal(t, tok, got)
}

func TestTokensConcurrentTouchAndRevoke(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	ts := s.Tokens()
	tok := newToken(t, "t1", "s1")
	require.NoError(t, ts.Create(ctx, tok))

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = ts.Touch(ctx, "t1", created.Add(time.Duration(i+1)*time.Second))
		}()
	}
	wg.Add(1)
	go func() { defer wg.Done(); _ = ts.Revoke(ctx, "t1") }()
	wg.Wait()

	// Whatever the interleaving, token and index are both there or both gone.
	_, errTok := ts.FindByHash(ctx, tok.Hash)
	list, err := ts.List(ctx)
	require.NoError(t, err)
	if errTok != nil {
		assert.ErrorIs(t, errTok, domain.ErrNotFound, fmt.Sprint(errTok))
		assert.Empty(t, list)
	} else {
		assert.Len(t, list, 1)
	}
}

func TestTokensBranchPrefixes(t *testing.T) {
	ctx := context.Background()

	t.Run("round trip, order kept", func(t *testing.T) {
		s := openStore(t, t.TempDir())
		tok := newToken(t, "t1", "s1")
		tok.BranchPrefixes = []string{"b/", "agent/claude/"}
		require.NoError(t, s.Tokens().Create(ctx, tok))
		got, err := s.Tokens().Get(ctx, "t1")
		require.NoError(t, err)
		assert.Equal(t, tok, got)
		byHash, err := s.Tokens().FindByHash(ctx, tok.Hash)
		require.NoError(t, err)
		assert.Equal(t, []string{"b/", "agent/claude/"}, byHash.BranchPrefixes)
	})

	t.Run("a token stored before the field existed decodes with no prefixes", func(t *testing.T) {
		dir := t.TempDir()
		old := newToken(t, "old", "s-old")
		putRaw(t, dir, "token/old", mustProto(t, &storagepb.Token{
			Id: "old", Label: "old", Hash: old.Hash[:], Scopes: []string{"repo:write"},
		}))
		s := openStore(t, dir)
		got, err := s.Tokens().Get(ctx, "old")
		require.NoError(t, err)
		assert.Empty(t, got.BranchPrefixes)
		assert.Equal(t, []domain.Scope{domain.ScopeRepoWrite}, got.Scopes)
	})

	t.Run("an invalid prefix is not stored", func(t *testing.T) {
		s := openStore(t, t.TempDir())
		for _, bad := range []string{"", "agent", "/", "a b/"} {
			tok := newToken(t, "t1", "s1")
			tok.BranchPrefixes = []string{bad}
			assert.ErrorIs(t, s.Tokens().Create(ctx, tok), domain.ErrInvalidToken, "%q", bad)
		}
		_, err := s.Tokens().Get(ctx, "t1")
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})

	t.Run("a stored prefix survives touch and stays limiting", func(t *testing.T) {
		s := openStore(t, t.TempDir())
		tok := newToken(t, "t1", "s1")
		tok.BranchPrefixes = []string{"agent/"}
		require.NoError(t, s.Tokens().Create(ctx, tok))
		require.NoError(t, s.Tokens().Touch(ctx, "t1", created.Add(time.Hour)))
		got, err := s.Tokens().Get(ctx, "t1")
		require.NoError(t, err)
		assert.Equal(t, []string{"agent/"}, got.BranchPrefixes)
	})
}

func TestSchema16BindsTokenRepoLimits(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	id := domain.NewRepoID()
	putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 15}))
	putRaw(t, dir, "repo/live", mustProto(t, &storagepb.Repo{Name: "live", Id: string(id)}))
	for key, names := range map[string][]string{"mixed": {"live", "gone"}, "dead": {"gone"}, "all": nil} {
		h := domain.HashTokenSecret(key)
		putRaw(t, dir, "token/"+key, mustProto(t, &storagepb.Token{Id: key, Hash: h[:], Scopes: []string{"repo:read"}, Repos: names}))
	}
	h := domain.HashTokenSecret("ci")
	putRaw(t, dir, "ghtoken/ci", mustProto(t, &storagepb.CIRepoToken{Id: "ci", Repo: "live", Hash: h[:], Archive: true}))
	s := openStore(t, dir)
	mixed, err := s.Tokens().Get(ctx, "mixed")
	require.NoError(t, err)
	assert.Equal(t, []domain.RepoID{id}, mixed.RepoIDs)
	assert.Empty(t, mixed.Repos, "Get returns IDs only")
	assert.True(t, mixed.ReposRestricted)
	listed, err := s.Tokens().List(ctx)
	require.NoError(t, err)
	for _, tok := range listed {
		if tok.ID == "mixed" {
			assert.Equal(t, []domain.RepoName{name(t, "live")}, tok.Repos, "List resolves current names")
		}
	}
	dead, err := s.Tokens().Get(ctx, "dead")
	require.NoError(t, err)
	assert.True(t, dead.ReposRestricted)
	assert.Empty(t, dead.RepoIDs)
	assert.False(t, domain.TokenPrincipal(dead).Allows(domain.ScopeRepoRead, name(t, "live"), id))
	all, err := s.Tokens().Get(ctx, "all")
	require.NoError(t, err)
	assert.False(t, all.ReposRestricted)
	ci, err := s.CI().GetRepoToken(ctx, "ci")
	require.NoError(t, err)
	assert.Equal(t, id, ci.RepoID)
	require.NoError(t, s.Close(ctx))
	assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
	first, ok := rawGet(t, dir, "token/mixed")
	require.True(t, ok)
	var pb storagepb.Token
	require.NoError(t, proto.Unmarshal(first, &pb))
	assert.ElementsMatch(t, []string{"live", "gone"}, pb.GetRepos(), "names kept for a schema 15 build")
	reopened := openStore(t, dir)
	after, err := reopened.Tokens().Get(ctx, "mixed")
	require.NoError(t, err)
	assert.Equal(t, mixed, after)
	require.NoError(t, reopened.DeleteNamedForTest(ctx, name(t, "live")))
	require.NoError(t, reopened.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: name(t, "live"), Visibility: domain.VisibilityPrivate}))
	after, err = reopened.Tokens().Get(ctx, "mixed")
	require.NoError(t, err)
	assert.Equal(t, mixed.RepoIDs, after.RepoIDs, "dead ID stays stored")
	listed, err = reopened.Tokens().List(ctx)
	require.NoError(t, err)
	for _, tok := range listed {
		if tok.ID == "mixed" {
			assert.Empty(t, tok.Repos, "a dead ID shows no name")
		}
	}
	_, err = reopened.CI().GetRepoToken(ctx, "ci")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// Running the schema 16 upgrade again over upgraded data changes nothing, and
// a job token of a missing repository goes with its indexes.
func TestSchema16IsIdempotent(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	id := domain.NewRepoID()
	putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 15}))
	putRaw(t, dir, "repo/live", mustProto(t, &storagepb.Repo{Name: "live", Id: string(id)}))
	h := domain.HashTokenSecret("mixed")
	putRaw(t, dir, "token/mixed", mustProto(t, &storagepb.Token{Id: "mixed", Hash: h[:], Scopes: []string{"repo:read"}, Repos: []string{"live", "gone", "live"}}))
	gh := domain.HashTokenSecret("ermitegh_gone")
	putRaw(t, dir, "ghtoken/gone", mustProto(t, &storagepb.CIRepoToken{Id: "gone", Repo: "gone", Hash: gh[:], RunId: 1, RunAttempt: 1, JobId: "1-0-0"}))
	putRaw(t, dir, "ghtokenhash/"+gh.String(), []byte("gone"))
	putRaw(t, dir, "ghtokenrepo/gone/gone", nil)

	s := openStore(t, dir)
	require.NoError(t, s.Close(ctx))
	first, ok := rawGet(t, dir, "token/mixed")
	require.True(t, ok)
	var pb storagepb.Token
	require.NoError(t, proto.Unmarshal(first, &pb))
	assert.Equal(t, []string{string(id)}, pb.GetRepoIds(), "deduplicated, missing name dropped")
	assert.True(t, pb.GetReposRestricted())
	assert.Equal(t, []string{"live", "gone", "live"}, pb.GetRepos(), "names kept as stored")
	for _, key := range []string{"ghtoken/gone", "ghtokenhash/" + gh.String(), "ghtokenrepo/gone/gone"} {
		_, ok := rawGet(t, dir, key)
		assert.False(t, ok, key)
	}

	// Force the upgrade to run again over its own output.
	putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 15}))
	s = openStore(t, dir)
	require.NoError(t, s.Close(ctx))
	second, ok := rawGet(t, dir, "token/mixed")
	require.True(t, ok)
	assert.Equal(t, first, second)
	assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
}

// A job token older than the repository now under its name belonged to a
// repository deleted since: the upgrade deletes it instead of binding it.
func TestSchema16DropsCITokensOlderThanTheirRepository(t *testing.T) {
	dir := t.TempDir()
	id := domain.NewRepoID()
	repoCreated := time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)
	putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 15}))
	putRaw(t, dir, "repo/live", mustProto(t, &storagepb.Repo{Name: "live", Id: string(id), CreatedAt: timestamppb.New(repoCreated)}))
	for key, at := range map[string]time.Time{"old": repoCreated.Add(-time.Hour), "new": repoCreated.Add(time.Hour)} {
		h := domain.HashTokenSecret("ermitegh_" + key)
		putRaw(t, dir, "ghtoken/"+key, mustProto(t, &storagepb.CIRepoToken{Id: key, Repo: "live", Hash: h[:], CreatedAt: timestamppb.New(at)}))
		putRaw(t, dir, "ghtokenhash/"+h.String(), []byte(key))
		putRaw(t, dir, "ghtokenrepo/live/"+key, []byte(key))
	}
	s := openStore(t, dir)
	got, err := s.CI().GetRepoToken(t.Context(), "new")
	require.NoError(t, err)
	assert.Equal(t, id, got.RepoID)
	_, err = s.CI().GetRepoToken(t.Context(), "old")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	require.NoError(t, s.Close(t.Context()))
	oh := domain.HashTokenSecret("ermitegh_old")
	for _, key := range []string{"ghtoken/old", "ghtokenhash/" + oh.String(), "ghtokenrepo/live/old"} {
		_, ok := rawGet(t, dir, key)
		assert.False(t, ok, key)
	}
}

// schema15Allows is the repository check of a schema 15 build, which reads
// only the legacy names.
func schema15Allows(pb *storagepb.Token, repo string) bool {
	return len(pb.GetRepos()) == 0 || slices.Contains(pb.GetRepos(), repo)
}

// A schema 15 build that opens the store mid-upgrade still limits a converted
// token to its names, even when none of them resolved to an ID.
func TestSchema16KeepsNamesForSchema15Builds(t *testing.T) {
	dir := t.TempDir()
	putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 15}))
	putRaw(t, dir, "repo/live", mustProto(t, &storagepb.Repo{Name: "live", Id: string(domain.NewRepoID())}))
	h := domain.HashTokenSecret("dead")
	putRaw(t, dir, "token/dead", mustProto(t, &storagepb.Token{Id: "dead", Hash: h[:], Scopes: []string{"repo:read"}, Repos: []string{"gone"}}))
	s := openStore(t, dir)
	require.NoError(t, s.Close(t.Context()))

	val, ok := rawGet(t, dir, "token/dead")
	require.True(t, ok)
	var pb storagepb.Token
	require.NoError(t, proto.Unmarshal(val, &pb))
	assert.True(t, pb.GetReposRestricted())
	assert.Empty(t, pb.GetRepoIds())
	assert.True(t, schema15Allows(&pb, "gone"))
	assert.False(t, schema15Allows(&pb, "live"), "an empty ID list stays restricted for schema 15")
}

// A token converted by an interrupted run is skipped: its IDs are not
// recomputed from the names, which may now belong to other repositories.
func TestSchema16SkipsConvertedTokens(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	oldID, newID := domain.NewRepoID(), domain.NewRepoID()
	putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 15}))
	putRaw(t, dir, "repo/live", mustProto(t, &storagepb.Repo{Name: "live", Id: string(newID)}))
	h := domain.HashTokenSecret("done")
	done := mustProto(t, &storagepb.Token{Id: "done", Hash: h[:], Scopes: []string{"repo:read"}, Repos: []string{"live"}, RepoIds: []string{string(oldID)}, ReposRestricted: true})
	putRaw(t, dir, "token/done", done)
	s := openStore(t, dir)
	require.NoError(t, s.Close(ctx))
	val, ok := rawGet(t, dir, "token/done")
	require.True(t, ok)
	assert.Equal(t, done, val, "left as the earlier run wrote it")
}

// Once repos_restricted is set the names never grant: a repository created
// again under a listed name has a new ID and stays out of reach. The next
// write of the token drops the names.
func TestTokenNamesNeverGrant(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	oldID, newID := domain.NewRepoID(), domain.NewRepoID()
	putRaw(t, dir, "repo/live", mustProto(t, &storagepb.Repo{Name: "live", Id: string(newID)}))
	h := domain.HashTokenSecret("tok")
	putRaw(t, dir, "token/tok", mustProto(t, &storagepb.Token{
		Id: "tok", Hash: h[:], Scopes: []string{"repo:read"}, CreatedAt: timestamppb.New(created),
		Repos: []string{"live"}, RepoIds: []string{string(oldID)}, ReposRestricted: true,
	}))
	s := openStore(t, dir)
	tok, err := s.Tokens().Get(ctx, "tok")
	require.NoError(t, err)
	assert.Equal(t, []domain.RepoID{oldID}, tok.RepoIDs)
	assert.Empty(t, tok.Repos)
	p := domain.TokenPrincipal(tok)
	assert.False(t, p.Allows(domain.ScopeRepoRead, name(t, "live"), newID), "same name, new ID")
	assert.True(t, p.Allows(domain.ScopeRepoRead, name(t, "live"), oldID))

	require.NoError(t, s.Tokens().Touch(ctx, "tok", created.Add(time.Hour)))
	require.NoError(t, s.Close(ctx))
	val, ok := rawGet(t, dir, "token/tok")
	require.True(t, ok)
	var pb storagepb.Token
	require.NoError(t, proto.Unmarshal(val, &pb))
	assert.Empty(t, pb.GetRepos(), "new writes store IDs only")
	assert.Equal(t, []string{string(oldID)}, pb.GetRepoIds())
	assert.True(t, pb.GetReposRestricted())
}
