// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

func TestReplaceSecretCiphertextRejectsStaleVersion(t *testing.T) {
	ctx := t.Context()
	s, _, repo := ciRepo(t)
	st := s.Settings()
	scope := domain.RepoScope(repo)
	id := settingsRepoID(t, s, scope)
	_, err := st.PutSecret(ctx, scope, id, "TOKEN", []byte("old"), created)
	require.NoError(t, err)
	var snapshot ports.SecretRebindRecord
	for record, err := range st.RepoSecretsForRebind(ctx) {
		require.NoError(t, err)
		snapshot = record
	}
	require.NotZero(t, snapshot.Version)

	now := created.Add(time.Second)
	_, err = st.PutSecret(ctx, scope, id, "TOKEN", []byte("new"), now)
	require.NoError(t, err)
	assert.ErrorIs(t, st.ReplaceSecretCiphertext(ctx, snapshot, []byte("stale re-seal")), domain.ErrConflict)
	got, err := st.GetSealedSecret(ctx, scope, "TOKEN")
	require.NoError(t, err)
	assert.Equal(t, []byte("new"), got.Sealed)
	assert.Equal(t, now, got.UpdatedAt)
}
