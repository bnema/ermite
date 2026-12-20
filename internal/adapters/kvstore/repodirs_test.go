// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
)

// setSchema writes version to the schema key of s.
func setSchema(t *testing.T, s *Store, version uint32) {
	t.Helper()
	var b kv.Batch
	b.Put([]byte(schemaKey), mustMarshal(&storagepb.SchemaVersion{Version: version}))
	_, err := s.db.Apply(context.Background(), &b)
	require.NoError(t, err)
}

// A store re-keyed by the previous build goes to schemaDirsPending in Open,
// which that build refuses, stays there across restarts until FinishRepoDirs,
// then is at SchemaVersion.
func TestRepoDirsHandshake(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	require.NoError(t, err)
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: mustRepoName(t, "proj"), Visibility: domain.VisibilityPrivate}))
	setSchema(t, s, schemaRekeyed)
	require.NoError(t, s.Close(ctx))

	for range 2 { // a crash before FinishRepoDirs: the next start moves again
		s, err = Open(ctx, dir)
		require.NoError(t, err)
		v, _ := readSchemaInternal(t, s)
		assert.Equal(t, uint32(schemaDirsPending), v)
		pending, err := s.RepoDirsPending(ctx)
		require.NoError(t, err)
		assert.True(t, pending)
		require.NoError(t, s.Close(ctx))
	}
	// The previous build supports up to schemaRekeyed: it refuses the store.
	require.NoError(t, refuseNewer(schemaRekeyed, schemaRekeyed))
	assert.ErrorIs(t, refuseNewer(schemaDirsPending, schemaRekeyed), ErrSchemaTooNew)
	assert.ErrorIs(t, refuseNewer(schemaDirsMoved, schemaRekeyed), ErrSchemaTooNew)

	s, err = Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close(ctx) })
	require.NoError(t, s.FinishRepoDirs(ctx))
	v, _ := readSchemaInternal(t, s)
	assert.Equal(t, uint32(SchemaVersion), v)
	pending, err := s.RepoDirsPending(ctx)
	require.NoError(t, err)
	assert.False(t, pending)
	require.NoError(t, s.FinishRepoDirs(ctx), "already finished: nothing to do")
	v, _ = readSchemaInternal(t, s)
	assert.Equal(t, uint32(SchemaVersion), v)
}

// FinishRepoDirs only finishes a pending move: a store at another schema is
// left as it is.
func TestFinishRepoDirsNeedsThePendingSchema(t *testing.T) {
	s := openInternal(t)
	pending, err := s.RepoDirsPending(context.Background())
	require.NoError(t, err)
	assert.False(t, pending, "a fresh store has nothing to move")
	setSchema(t, s, schemaRekeyed)
	require.Error(t, s.FinishRepoDirs(context.Background()))
	v, _ := readSchemaInternal(t, s)
	assert.Equal(t, uint32(schemaRekeyed), v)
}
