// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"fmt"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
)

// An ID that does not match domain.ParseRepoID (32 lowercase hex characters)
// is refused before anything is written, by Create, encodeRepo, decodeRepo and
// decodeRepoNameID.
func TestCreateRefusesAnInvalidRepoID(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	bad := []domain.RepoID{
		"",
		"a/b",
		"@x",
		"a b",
		"é",
		"readable-id",
		"0123456789abcdef",                  // too short
		"0123456789abcdef0123456789abcdef0", // too long
		"0123456789ABCDEF0123456789abcdef",  // uppercase
	}
	for _, id := range bad {
		repo := domain.Repo{ID: id, Name: mustRepoName(t, "proj"), Visibility: domain.VisibilityPrivate}
		require.ErrorIs(t, s.Create(ctx, repo), domain.ErrInvalid, "Create ID %q", id)
		_, err := encodeRepo(repo)
		require.ErrorIs(t, err, domain.ErrInvalid, "encodeRepo ID %q", id)
		raw := mustMarshal(&storagepb.Repo{Name: "proj", Id: string(id)})
		_, err = decodeRepo(raw)
		require.ErrorIs(t, err, domain.ErrInvalid, "decodeRepo ID %q", id)
		_, _, err = decodeRepoNameID(raw)
		require.ErrorIs(t, err, domain.ErrInvalid, "decodeRepoNameID ID %q", id)
	}
	_, err := s.Get(ctx, mustRepoName(t, "proj"))
	require.ErrorIs(t, err, domain.ErrNotFound)
	for k := range s.db.Snapshot(ctx).Prefix(ctx, []byte(repoIDPrefix)) {
		t.Errorf("reservation %q written for a refused repository", k)
	}
}

// Create reserves the ID: a second repository with the same ID is
// domain.ErrConflict, whose text leaves the ID out, and writes nothing; once
// the first one is deleted, its ID is free again.
func TestCreateRefusesAnIDInUse(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: mustRepoName(t, "one"), Visibility: domain.VisibilityPrivate}))
	err := s.Create(ctx, domain.Repo{ID: id, Name: mustRepoName(t, "two"), Visibility: domain.VisibilityPrivate})
	require.ErrorIs(t, err, domain.ErrConflict)
	assert.NotContains(t, err.Error(), string(id), "the conflict reaches the client: no ID")
	_, err = s.Get(ctx, mustRepoName(t, "two"))
	require.ErrorIs(t, err, domain.ErrNotFound)

	err = s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: mustRepoName(t, "one"), Visibility: domain.VisibilityPrivate})
	require.ErrorIs(t, err, domain.ErrAlreadyExists, "a name taken is still ErrAlreadyExists")

	require.NoError(t, s.DeleteNamedForTest(ctx, mustRepoName(t, "one")))
	_, ok := s.db.Get(ctx, repoIDKey(scopeOf(id)))
	require.False(t, ok, "Delete frees the ID")
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: mustRepoName(t, "two"), Visibility: domain.VisibilityPrivate}))
}

// The re-key reserves the ID of every repository it moves, so that Create
// refuses it afterwards; a reservation there already is kept.
func TestRekeyReservesRepoIDs(t *testing.T) {
	ctx := context.Background()
	s := openAtTokenRepoIDs(t)
	ids := []domain.RepoID{domain.NewRepoID(), domain.NewRepoID()}
	var b kv.Batch
	for i, n := range []string{"old", "older"} {
		b.Put(repoKey(mustRepoName(t, n)), mustMarshal(&storagepb.Repo{Name: n, Id: string(ids[i])}))
	}
	b.Put(repoIDKey(scopeOf(ids[1])), nil) // reserved empty, by an earlier build
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)

	v, item := readSchemaInternal(t, s)
	require.NoError(t, s.rekeyRepos(ctx, item, v))
	for i, id := range ids {
		_, ok := s.db.Get(ctx, repoIDKey(scopeOf(id)))
		assert.True(t, ok, "ID %s is reserved", id)
		name, err := nameOfScope(ctx, s.db, scopeOf(id))
		require.NoError(t, err)
		assert.Equal(t, []string{"old", "older"}[i], name.String(), "the reservation names the repository")
	}
	err = s.Create(ctx, domain.Repo{ID: ids[0], Name: mustRepoName(t, "new"), Visibility: domain.VisibilityPrivate})
	assert.ErrorIs(t, err, domain.ErrConflict)
}

// Two records with the same ID name no scope: the scans skip the keys of that
// scope and report both records, whatever their order.
func TestRepoNamesByScopeFailsClosedOnADuplicateID(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	dup, ok := domain.NewRepoID(), domain.NewRepoID()
	var b kv.Batch
	for n, id := range map[string]domain.RepoID{"a": dup, "b": ok, "c": dup} {
		b.Put(repoKey(mustRepoName(t, n)), mustMarshal(&storagepb.Repo{Name: n, Id: string(id)}))
	}
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)

	b.Reset()
	b.Put([]byte(mrPrefix+string(scopeOf(ok))+"/1"), nil) // a key to name
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)

	names, bad, err := repoNamesByScope(ctx, s.db.Snapshot(ctx), mrPrefix)
	require.NoError(t, err)
	assert.Equal(t, map[repoScope]domain.RepoName{scopeOf(ok): mustRepoName(t, "b")}, names)
	var keys []string
	for _, r := range bad {
		keys = append(keys, r.key)
		assert.ErrorIs(t, r.err, domain.ErrInvalid)
	}
	assert.ElementsMatch(t, []string{"repo/a", "repo/c"}, keys)
}

// repoNamesByScope reads the repo/ index only when the store holds a key
// under one of the prefixes the caller lists, decodes only the name and the
// ID of a record, and stops on a cancelled context.
func TestRepoNamesByScopeReadsOnlyWhatItNeeds(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	id := domain.NewRepoID()
	repo := domain.Repo{ID: id, Name: mustRepoName(t, "proj"), Visibility: domain.VisibilityPublic, Topics: []string{"go"}, Description: "d", Settings: domain.DefaultRepoSettings()}
	require.NoError(t, s.Create(ctx, repo))
	var b kv.Batch
	b.Put(repoKey(mustRepoName(t, "broken")), []byte{0xff, 0xff})
	_, err := s.db.Apply(ctx, &b)
	require.NoError(t, err)

	names, bad, err := repoNamesByScope(ctx, s.db.Snapshot(ctx), mrOpenPrefix)
	require.NoError(t, err)
	assert.Empty(t, names, "no key listed: the index is not read")
	assert.Empty(t, bad, "nor reported")

	b.Reset()
	b.Put([]byte(mrOpenPrefix+string(scopeOf(id))+"/x/1"), []byte{1})
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)
	names, bad, err = repoNamesByScope(ctx, s.db.Snapshot(ctx), mrOpenPrefix)
	require.NoError(t, err)
	assert.Equal(t, map[repoScope]domain.RepoName{scopeOf(id): repo.Name}, names)
	require.Len(t, bad, 1)
	assert.Equal(t, "repo/broken", bad[0].key)

	val, err := encodeRepo(repo)
	require.NoError(t, err)
	n, got, err := decodeRepoNameID(val)
	require.NoError(t, err)
	assert.Equal(t, repo.Name, n)
	assert.Equal(t, id, got)

	b.Reset()
	for i := range repoScanCheck {
		name := mustRepoName(t, fmt.Sprintf("r%04d", i))
		val, err := encodeRepo(domain.Repo{ID: domain.NewRepoID(), Name: name, Visibility: domain.VisibilityPrivate})
		require.NoError(t, err)
		b.Put(repoKey(name), val)
	}
	_, err = s.db.Apply(ctx, &b)
	require.NoError(t, err)
	done, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err = repoNamesByScope(done, s.db.Snapshot(ctx), mrOpenPrefix)
	assert.ErrorIs(t, err, context.Canceled)
}

// Create names the repository in its ID reservation: the reverse index reads
// the name back from the ID, and an ID that no repository has is
// domain.ErrNotFound.
func TestCreateNamesTheIDReservation(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	id := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: id, Name: mustRepoName(t, "proj"), Visibility: domain.VisibilityPrivate}))
	name, err := nameOfScope(ctx, s.db, scopeOf(id))
	require.NoError(t, err)
	assert.Equal(t, "proj", name.String())
	_, err = nameOfScope(ctx, s.db, scopeOf(domain.NewRepoID()))
	require.ErrorIs(t, err, domain.ErrNotFound)

	names := newScopeNames(s.db)
	got, err := names.of(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "proj", got.String())
	_, err = names.of(ctx, "")
	require.ErrorIs(t, err, domain.ErrNotFound, "a record bound to no ID has no repository")

	require.NoError(t, s.DeleteNamedForTest(ctx, mustRepoName(t, "proj")))
	_, err = nameOfScope(ctx, s.db, scopeOf(id))
	require.ErrorIs(t, err, domain.ErrNotFound, "Delete removes the reverse index")
}
