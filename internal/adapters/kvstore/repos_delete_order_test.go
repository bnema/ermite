// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"strings"
	"testing"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// existingDataKeys is the Delete inventory of the probe repository, without the
// keys it lists that the store does not hold.
func existingDataKeys(t *testing.T, s *Store) []string {
	t.Helper()
	ctx := context.Background()
	snap := s.db.Snapshot(ctx)
	var keys []string
	seen := map[string]bool{}
	for _, k := range repoDataKeys(ctx, snap, mustRepoName(t, rekeyProbe)) {
		if _, ok := snap.Get(ctx, k); ok && !seen[string(k)] {
			seen[string(k)] = true
			keys = append(keys, string(k))
		}
	}
	return keys
}

func deleteRaw(t *testing.T, s *Store, keys []string) {
	t.Helper()
	var b kv.Batch
	for _, k := range keys {
		b.Delete([]byte(k))
	}
	_, err := s.db.Apply(context.Background(), &b)
	require.NoError(t, err)
}

// A chunked Delete can stop after any key of its inventory. Whatever the cut,
// the inventory read again lists every key still in the store: none is
// orphaned for the retry.
func TestDeleteInventoryResumesAtEveryCut(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	fillEveryFamily(t, s, mustRepoName(t, rekeyProbe))
	order := existingDataKeys(t, s)
	require.NotEmpty(t, order)
	for i, k := range order {
		deleteRaw(t, s, []string{k})
		listed := map[string]bool{}
		for _, l := range repoDataKeys(ctx, s.db.Snapshot(ctx), mustRepoName(t, rekeyProbe)) {
			listed[string(l)] = true
		}
		for _, rest := range order[i+1:] {
			if !listed[rest] {
				t.Errorf("after deleting up to %q, %q is still stored but no longer listed", k, rest)
			}
		}
	}
}

// The cases of GO-004: Delete stopped right after a job record or a token
// record, then run again, leaves nothing of the repository behind.
func TestDeleteAfterAnInterruptedChunkLeavesNoOrphan(t *testing.T) {
	ctx := context.Background()
	probe := openInternal(t)
	fillEveryFamily(t, probe, mustRepoName(t, rekeyProbe))
	var cuts []int
	for i, k := range existingDataKeys(t, probe) {
		if strings.HasPrefix(k, jobPrefix) || strings.HasPrefix(k, repoTokenPrefix) {
			cuts = append(cuts, i+1)
		}
	}
	require.NotEmpty(t, cuts, "the fixture holds jobs and tokens")

	for _, cut := range cuts {
		s := openInternal(t)
		repo := mustRepoName(t, rekeyProbe)
		fillEveryFamily(t, s, repo)
		before := map[string]bool{}
		for k := range s.db.Snapshot(ctx).Prefix(ctx, nil) {
			before[string(k)] = true
		}
		order := existingDataKeys(t, s)
		deleteRaw(t, s, order[:cut]) // the chunks committed before the stop
		require.NoError(t, s.Delete(ctx, repo))
		for _, k := range order {
			_, ok := s.db.Get(ctx, []byte(k))
			assert.False(t, ok, "cut after %q: %q is left behind", order[cut-1], k)
		}
		for k := range s.db.Snapshot(ctx).Prefix(ctx, nil) {
			if before[string(k)] && !strings.HasPrefix(string(k), journalPrefix) && strings.Contains(string(k), rekeyProbe) {
				t.Errorf("cut after %q: %q survives the delete", order[cut-1], k)
			}
		}
	}
}
