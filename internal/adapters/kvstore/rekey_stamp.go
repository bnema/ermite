// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"fmt"
	"iter"
	"strconv"
	"strings"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
)

// The backfill is the last step of the re-key, after every key has moved: the
// records named by a global ID that reached their repository through its name
// get the ID of their repository instead (issue #137):
//
//	runsrc/<run>, job/<run>/...   repo_id, from run/<scope>/<run>
//	ciopen/<run>                  <scope>, from run/<scope>/<run>
//	artifactid/<id>               <scope>/<run>, from artifact/<scope>/<run>/<id>
//	relasset/<id>                 repo_id, from relassets/<scope>/<release>/<name>
//
// The ID comes from the scope of the record's parent key, never from the name
// the record stores: a name looked up could bind the leftovers of a deleted
// repository to the one created again under its name. A record whose parent
// is missing (no run, artifact or asset name index under a scope) is left as
// it is, an orphan, and counted in the orphan warning (rekeyUnbound). The
// relid/ index, which no build reads, is deleted.
//
// A record that names its repository by ID already is skipped, so the
// backfill resumes after a crash; each rewrite requires the record at the
// version read, and fits a batch alone (rekeyPreflight).

// rekeyStamp is one rewrite of the backfill: key, read as item, gets value; a
// nil value deletes it.
type rekeyStamp struct {
	key   []byte
	item  kv.Item
	value []byte
}

// segScope maps the repository segment of a parent key to its scope.
type segScope func(seg string) (repoScope, bool)

// indexedSegs is the segScope of the store before the keys move: a scope, or
// the name of a repository of the repo/ index of snap, which the re-key moves
// to its scope. It serves the preflight, which runs before the moves.
func indexedSegs(ctx context.Context, snap *kv.Snapshot) segScope {
	names := map[string]repoScope{}
	for _, item := range snap.Prefix(ctx, []byte(repoPrefix)) {
		if name, id, err := decodeRepoNameID(item.Value); err == nil && id != "" {
			names[name.String()] = scopeOf(id)
		}
	}
	return func(seg string) (repoScope, bool) {
		if sc, ok := parseScope(seg); ok {
			return sc, true
		}
		sc, ok := names[seg]
		return sc, ok
	}
}

// rekeyStamps yields every rewrite of the backfill in snap, the parents of
// the records named through seg.
func rekeyStamps(ctx context.Context, snap *kv.Snapshot, seg segScope) iter.Seq[rekeyStamp] {
	return func(yield func(rekeyStamp) bool) {
		_ = stampRuns(ctx, snap, seg, yield) &&
			stampArtifacts(ctx, snap, seg, yield) &&
			stampAssets(ctx, snap, seg, yield) &&
			dropReleaseIDs(ctx, snap, yield)
	}
}

// stampRuns stamps the source, the open index and the jobs of every run of
// snap under a scope. It reports false when yield stopped it.
func stampRuns(ctx context.Context, snap *kv.Snapshot, seg segScope, yield func(rekeyStamp) bool) bool {
	for key := range snap.Prefix(ctx, []byte(runPrefix)) {
		parts := strings.Split(strings.TrimPrefix(string(key), runPrefix), "/")
		if len(parts) != 2 {
			continue
		}
		sc, ok := seg(parts[0])
		if !ok {
			continue // a run left under a name: its records stay orphans
		}
		runID, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			continue
		}
		if !stampRun(ctx, snap, sc, runID, yield) {
			return false
		}
	}
	return true
}

// stampRun stamps the records of the run runID of the repository of scope sc.
func stampRun(ctx context.Context, snap *kv.Snapshot, sc repoScope, runID int64, yield func(rekeyStamp) bool) bool {
	id := string(sc.id())
	if item, ok := snap.Get(ctx, runSrcKey(runID)); ok {
		var pb storagepb.CIRunSource
		if proto.Unmarshal(item.Value, &pb) == nil && pb.GetRepoId() == "" {
			pb.RepoId = id
			if !yield(rekeyStamp{key: runSrcKey(runID), item: item, value: mustMarshal(&pb)}) {
				return false
			}
		}
	}
	if item, ok := snap.Get(ctx, openKey(runID)); ok {
		if _, scoped := parseScope(string(item.Value)); !scoped && !yield(rekeyStamp{key: openKey(runID), item: item, value: []byte(sc)}) {
			return false
		}
	}
	for key, item := range snap.Prefix(ctx, []byte(jobsPrefix(runID))) {
		var pb storagepb.CIJob
		if proto.Unmarshal(item.Value, &pb) != nil || pb.GetRepoId() != "" {
			continue
		}
		pb.RepoId = id
		if !yield(rekeyStamp{key: key, item: item, value: mustMarshal(&pb)}) {
			return false
		}
	}
	return true
}

// stampArtifacts points the id index of every artifact of snap under a scope
// to that scope.
func stampArtifacts(ctx context.Context, snap *kv.Snapshot, seg segScope, yield func(rekeyStamp) bool) bool {
	for key := range snap.Prefix(ctx, []byte(artifactPrefix)) {
		parts := strings.Split(strings.TrimPrefix(string(key), artifactPrefix), "/")
		if len(parts) != 3 {
			continue
		}
		sc, ok := seg(parts[0])
		if !ok {
			continue
		}
		runID, err1 := strconv.ParseInt(parts[1], 10, 64)
		id, err2 := strconv.ParseInt(parts[2], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		item, ok := snap.Get(ctx, artifactIDKey(id))
		if !ok || indexScoped(item.Value) {
			continue
		}
		if !yield(rekeyStamp{key: artifactIDKey(id), item: item, value: encodeArtifactIndex(sc, runID)}) {
			return false
		}
	}
	return true
}

// indexScoped tells whether an artifact id index names a scope.
func indexScoped(val []byte) bool {
	seg, _, _ := strings.Cut(string(val), "/")
	_, ok := parseScope(seg)
	return ok
}

// stampAssets stamps every release asset that a name index of snap under a
// scope lists.
func stampAssets(ctx context.Context, snap *kv.Snapshot, seg segScope, yield func(rekeyStamp) bool) bool {
	for key, idx := range snap.Prefix(ctx, []byte(relAssetsPrefix)) {
		s, _, ok := strings.Cut(strings.TrimPrefix(string(key), relAssetsPrefix), "/")
		if !ok {
			continue
		}
		sc, ok := seg(s)
		if !ok {
			continue
		}
		id, err := strconv.ParseInt(string(idx.Value), 10, 64)
		if err != nil {
			continue
		}
		item, ok := snap.Get(ctx, relAssetKey(id))
		if !ok {
			continue
		}
		var pb storagepb.ReleaseAsset
		if proto.Unmarshal(item.Value, &pb) != nil || pb.GetRepoId() != "" {
			continue
		}
		pb.RepoId = string(sc.id())
		if !yield(rekeyStamp{key: relAssetKey(id), item: item, value: mustMarshal(&pb)}) {
			return false
		}
	}
	return true
}

// dropReleaseIDs deletes every key of the relid/ index, which no build reads.
func dropReleaseIDs(ctx context.Context, snap *kv.Snapshot, yield func(rekeyStamp) bool) bool {
	for key, item := range snap.Prefix(ctx, []byte(relIDPrefix)) {
		if !yield(rekeyStamp{key: key, item: item}) {
			return false
		}
	}
	return true
}

// stampSize is the encoded size of the op of a stamp: a put of its value, or
// a delete.
func stampSize(st rekeyStamp) int {
	if st.value == nil {
		return 1 + uvarintSize(len(st.key)) + len(st.key)
	}
	return putSize(len(st.key), len(st.value))
}

// stamp rewrites or deletes the key of st, which must still be at the version
// read, in the pending chunk or, when it would not fit, in the next one.
func (c *upgradeChunks) stamp(ctx context.Context, st rekeyStamp) error {
	if st.value != nil {
		return c.rewrite(ctx, st.key, st.item.Version, st.value)
	}
	n := stampSize(st)
	if err := c.fit(ctx, n); err != nil {
		return err
	}
	c.b.RequireVersion(st.key, st.item.Version)
	c.b.Delete(st.key)
	c.size += n
	return nil
}

// rekeyBackfill runs the backfill over the store as the moves left it: the
// parents are read by scope only (parseScope). It returns the number of keys
// rewritten or deleted.
func (s *Store) rekeyBackfill(ctx context.Context) (int, error) {
	snap := s.db.Snapshot(ctx)
	c := upgradeChunks{db: s.db}
	n := 0
	for st := range rekeyStamps(ctx, snap, parseScope) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := c.stamp(ctx, st); err != nil {
			return 0, err
		}
		n++
	}
	return n, c.flush(ctx)
}

// stampPreflight checks that every stamp of the backfill fits a batch alone,
// from the store before the keys move (indexedSegs); see rekeyPreflight.
func stampPreflight(ctx context.Context, snap *kv.Snapshot, maxBatch int) error {
	for st := range rekeyStamps(ctx, snap, indexedSegs(ctx, snap)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if n := rekeyBatchHeader + stampSize(st); n > maxBatch {
			return fmt.Errorf("re-key %s: rewriting it takes %d bytes (value %d bytes), over the %d bytes of an ermite-kv batch", st.key, n, len(st.value), maxBatch)
		}
	}
	return nil
}

// rekeyUnbound counts, per global prefix the backfill stamps, the records of
// snap that still name no repository by ID: orphans, whose parent key is
// missing. No reader finds them.
func rekeyUnbound(ctx context.Context, snap *kv.Snapshot) []rekeyOrphan {
	bound := []struct {
		prefix string
		ok     func(val []byte) bool
	}{
		{runSrcPrefix, func(v []byte) bool {
			var pb storagepb.CIRunSource
			return proto.Unmarshal(v, &pb) == nil && pb.GetRepoId() != ""
		}},
		{openPrefix, func(v []byte) bool { _, ok := parseScope(string(v)); return ok }},
		{jobPrefix, func(v []byte) bool {
			var pb storagepb.CIJob
			return proto.Unmarshal(v, &pb) == nil && pb.GetRepoId() != ""
		}},
		{artifactIDPrefix, indexScoped},
		{relAssetPrefix, func(v []byte) bool {
			var pb storagepb.ReleaseAsset
			return proto.Unmarshal(v, &pb) == nil && pb.GetRepoId() != ""
		}},
	}
	var out []rekeyOrphan
	for _, b := range bound {
		n := 0
		for _, item := range snap.Prefix(ctx, []byte(b.prefix)) {
			if !b.ok(item.Value) {
				n++
			}
		}
		if n > 0 {
			out = append(out, rekeyOrphan{prefix: b.prefix, keys: n})
		}
	}
	return out
}
