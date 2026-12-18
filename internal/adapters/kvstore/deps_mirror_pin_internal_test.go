// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// replacedOnFirstStage wraps stage: its first call replaces the repository n
// after staging, so that the batch conflicts and the retry finds the name on
// another repository. It records the scopes staged.
func replacedOnFirstStage(t *testing.T, s *Store, n domain.RepoName, staged *[]repoScope, stage func(*kv.Batch, repoScope) error) func(*kv.Batch, repoScope) error {
	return func(b *kv.Batch, sc repoScope) error {
		*staged = append(*staged, sc)
		err := stage(b, sc)
		if len(*staged) == 1 {
			replaceRepo(t, s, n)
		}
		return err
	}
}

// The writes of IgnoreForRepo and of the mirror records, retried after their
// repository was replaced under its name, are domain.ErrNotFound: the retry
// is not staged for the replacement and nothing lands under either scope.
func TestDepsAndMirrorStagesRefuseAReplacementBetweenRetries(t *testing.T) {
	ref := domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "a/b", Version: "v1.0.0"}
	for _, tc := range []struct {
		name  string
		stage func(*kv.Batch, repoScope) error
		key   func(repoScope) []byte
	}{
		{"IgnoreForRepo", stageIgnores([]domain.DepRef{ref}), func(sc repoScope) []byte { return depsIgnoreKey(sc, ref) }},
		{"PutRepoConfig", stageMirrorPut(mirrorRepoPrefix, []byte("cfg")), func(sc repoScope) []byte { return sc.key(mirrorRepoPrefix) }},
		{"PutStatus", stageMirrorPut(mirrorStatePrefix, []byte("st")), func(sc repoScope) []byte { return sc.key(mirrorStatePrefix) }},
		{"PutSnapshot", stageMirrorPut(mirrorSnapshotPrefix, []byte("snap")), func(sc repoScope) []byte { return sc.key(mirrorSnapshotPrefix) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, n := pinRepo(t)
			first := scopeOfRepo(t, s, n)
			var staged []repoScope
			err := writePinnedRepoID(ctx, s.db, n, first.id(), repoMutationTries, "test write", replacedOnFirstStage(t, s, n, &staged, tc.stage))
			require.ErrorIs(t, err, domain.ErrNotFound)
			assert.Equal(t, []repoScope{first}, staged, "staged once, for the authorized repository only")
			for _, sc := range []repoScope{first, scopeOfRepo(t, s, n)} {
				_, ok := s.db.Get(ctx, tc.key(sc))
				assert.False(t, ok, "%s written", tc.key(sc))
			}
		})
	}
}

// DeleteRepoConfig retried after its repository was replaced is
// domain.ErrNotFound and leaves the config of the replacement.
func TestDeleteRepoConfigRefusesAReplacementBetweenRetries(t *testing.T) {
	ctx := context.Background()
	s, n := pinRepo(t)
	first := scopeOfRepo(t, s, n)
	var staged []repoScope
	var kept repoScope
	err := writePinnedRepoID(ctx, s.db, n, first.id(), updateAttempts, "test delete", func(b *kv.Batch, sc repoScope) error {
		staged = append(staged, sc)
		err := stageMirrorDelete(b, sc)
		if len(staged) == 1 {
			replaceRepo(t, s, n)
			kept = scopeOfRepo(t, s, n)
			require.NoError(t, s.PutRepoConfig(ctx, n, kept.id(), domain.MirrorRepoConfig{Repo: n, URL: "git@example.org:new"}))
		}
		return err
	})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, []repoScope{first}, staged)
	_, ok := s.db.Get(ctx, kept.key(mirrorRepoPrefix))
	assert.True(t, ok, "the replacement's config stays")
}
